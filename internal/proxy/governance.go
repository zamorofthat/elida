package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"elida/internal/approval"
	"elida/internal/fleet"
	"elida/internal/pdp"
	"elida/internal/session"
)

type governance struct {
	approvals *approval.Queue
	external  *pdp.Client
	agent     *fleet.Fleet
}

func WithApprovals(q *approval.Queue) ProxyOption { return func(p *Proxy) { p.approvals = q } }

func (p *Proxy) initGovernance() error {
	c := p.config
	if !c.GovernsInference() {
		return nil
	}
	if err := c.ValidateEnterprise(); err != nil {
		return err
	}
	if c.Approvals.Enabled && p.approvals == nil {
		return errors.New("missing approval queue")
	}
	var err error
	if p.external, err = pdp.New(c.ExternalPolicy); err != nil {
		return err
	}
	if c.Fleet.IsAgent() {
		p.agent, err = fleet.New(c.Fleet)
	}
	return err
}

func (p *Proxy) RunFleet(ctx context.Context) {
	if p.agent != nil {
		p.agent.Run(ctx)
	}
}

// Govern only well-defined inference routes. This runs before the WebSocket,
// probe and passthrough shortcuts, so no unknown operation can escape policy.
func (p *Proxy) governedEndpoint(w http.ResponseWriter, r *http.Request, client string) bool {
	if client == "" || r.URL.RawQuery != "" || r.URL.RawPath != "" || len(r.Header.Values("Upgrade")) != 0 || len(r.Header.Values("Content-Encoding")) != 0 ||
		len(r.Header.Values("Authorization")) > 1 || len(r.Header.Values("X-Elida-API-Key")) > 1 || len(r.Header.Values(p.config.Session.Header)) > 1 {
		http.Error(w, "invalid governed request", http.StatusForbidden)
		return false
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		models := p.router.AggregatedModels()
		visible := models[:0]
		for _, entry := range models {
			if p.agent == nil || p.agent.Allow(entry.ID) {
				visible = append(visible, entry)
			}
		}
		writeModelList(w, visible)
		return false
	}
	if r.Method != http.MethodPost || (r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/responses") {
		http.Error(w, "unsupported governed endpoint", http.StatusForbidden)
		return false
	}
	// A named proxy key presented as a Bearer token belongs only to ELIDA.
	for _, k := range p.config.Proxy.Auth.Keys {
		if secureCompare("Bearer "+k.Key, r.Header.Get("Authorization")) {
			if k.Name != client || r.Header.Get("X-Elida-API-Key") != "" {
				http.Error(w, "ambiguous client credentials", http.StatusForbidden)
				return false
			}
			r.Header.Del("Authorization")
		}
	}
	return true
}

var governedModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)

// Check the original JSON before cache isolation can rewrite its outer object.
// JSON v2 rejects duplicate names and invalid UTF-8. The router also accepts
// case-insensitive aliases, which a provider may interpret differently.
func validGovernedBody(body []byte) bool {
	var fields map[string]jsontext.Value
	if len(body) >= maxRequestBodySize || json.Unmarshal(body, &fields) != nil {
		return false
	}
	for k := range fields {
		if k != "model" && strings.EqualFold(k, "model") {
			return false
		}
	}
	var model string
	return json.Unmarshal(fields["model"], &model) == nil && governedModel.MatchString(model)
}

func (p *Proxy) govern(w http.ResponseWriter, r *http.Request, s *session.Session, client, model, target string, body []byte) bool {
	subject := "client:" + client
	review := p.config.Approvals.Requires("inference")
	if p.external != nil {
		decision, err := p.external.Decide(r.Context(), pdp.Input{Action: "inference", Subject: subject, SessionID: s.ID, Model: model, Method: r.Method, Path: r.URL.Path})
		if err != nil {
			http.Error(w, "external policy unavailable", http.StatusServiceUnavailable)
			return false
		}
		switch decision {
		case pdp.Allow:
		case pdp.RequireApproval:
			review = true
		default:
			http.Error(w, "external policy denied", http.StatusForbidden)
			return false
		}
	}
	// A slow decision must not extend a fleet grant or outlive a session kill.
	if p.agent != nil && !p.agent.Allow(model) {
		http.Error(w, "fleet policy unavailable or denied", http.StatusForbidden)
		return false
	}
	select {
	case <-s.KillChan():
		writeKilledSession(w)
		return false
	default:
	}
	if review || r.Header.Get(approval.Header) != "" {
		req := approval.Request{Action: "inference", Subject: subject, SessionID: s.ID, Model: model, Target: target}
		// Include backend-specific headers in the binding without storing them.
		headers := r.Header.Clone()
		headers.Del(approval.Header)
		data, err := json.Marshal(headers, json.Deterministic(true))
		if err != nil {
			http.Error(w, "invalid request headers", http.StatusBadRequest)
			return false
		}
		hash := sha256.Sum256(data)
		if !p.approvals.Require(w, r, req, body, s.StartTime.UTC().Format(time.RFC3339Nano)+hex.EncodeToString(hash[:])) {
			return false
		}
	}
	r.Header.Del(approval.Header)
	return true
}
