package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"elida/internal/approval"
	"elida/internal/fleet"
	"elida/internal/pdp"
	"elida/internal/router"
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
		p.governedModels(w, r)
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

func (p *Proxy) governedModels(w http.ResponseWriter, r *http.Request) {
	if p.agent != nil && !p.agent.Active() {
		writeModelList(w, nil)
		return
	}
	models := p.router.AggregatedModels()
	// Only the legacy backend: shorthand lacks a local catalog. Never
	// probe a named or cache-isolated backend to expand its declared list.
	if !p.config.HasMultiBackend() && !p.config.Isolation.Enabled && len(models) == 0 {
		var err error
		models, err = discoverModels(r, p.router.GetDefaultBackend())
		if err != nil {
			http.Error(w, "model discovery unavailable", http.StatusBadGateway)
			return
		}
	}
	visible := models[:0]
	for _, entry := range models {
		if governedModel.MatchString(entry.ID) && !p.router.IsModelBlocked(entry.ID) && (p.agent == nil || p.agent.Allow(entry.ID)) {
			visible = append(visible, entry)
		}
	}
	writeModelList(w, visible)
}

// Fetch only the validated GET /v1/models route. A fresh request carries
// no client headers, body or credentials. RoundTrip never follows redirects.
func discoverModels(r *http.Request, backend *router.Backend) ([]router.ModelInfo, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, router.ForwardURL(backend.URL, r.URL).String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := backend.Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("backend refused model discovery")
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || len(body) > limit || json.Unmarshal(body, &list) != nil || list.Data == nil {
		return nil, errors.New("invalid model catalog")
	}
	seen := make(map[string]bool)
	var models []router.ModelInfo
	for _, m := range list.Data {
		if !seen[m.ID] {
			seen[m.ID] = true
			models = append(models, router.ModelInfo{ID: m.ID, OwnedBy: backend.Name})
		}
	}
	return models, nil
}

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

func (p *Proxy) inferencePolicy(w http.ResponseWriter, r *http.Request, s *session.Session, client, model string) (review, ok bool) {
	subject := "client:" + client
	review = p.config.Approvals.Requires("inference")
	if p.external != nil {
		decision, err := p.external.Decide(r.Context(), pdp.Input{Action: "inference", Subject: subject, SessionID: s.ID, Model: model, Method: r.Method, Path: r.URL.Path})
		if err != nil {
			http.Error(w, "external policy unavailable", http.StatusServiceUnavailable)
			return false, false
		}
		switch decision {
		case pdp.Allow:
		case pdp.RequireApproval:
			review = true
		default:
			http.Error(w, "external policy denied", http.StatusForbidden)
			return false, false
		}
	}
	return review, true
}

// Bind and consume a grant only after replica selection has finished.
func (p *Proxy) admitInference(w http.ResponseWriter, r *http.Request, s *session.Session, client, model, target string, body []byte, review bool) bool {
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
		req := approval.Request{Action: "inference", Subject: "client:" + client, SessionID: s.ID, Model: model, Target: target}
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
