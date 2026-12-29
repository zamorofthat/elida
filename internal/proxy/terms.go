package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
	"elida/internal/storage"
)

type termsKey struct{}

const sensitiveDestinationDenied = "sensitive_destination_denied"

// A guard travels with the request, including retries. It cannot be
// overwritten by a simultaneous turn or a change to the session pin.
type termsGuard struct {
	offer, limit session.Terms
	client       string
	dlp          *config.AgentRunner
	enforce      bool
	skipped      string
}

// Health paths normally skip authentication. A dedicated runner key must
// still be recognized there, before a probe can reach a provider.
func (p *Proxy) catalogDLP(r *http.Request, client string) *config.AgentRunner {
	if len(p.config.AgentControls.Runners) == 0 {
		return nil
	}
	if client == "" && isHealthEndpoint(r.URL.Path) {
		client, _ = p.authenticateClient(r)
	}
	for i := range p.config.AgentControls.Runners {
		runner := &p.config.AgentControls.Runners[i]
		if client != "" && runner.Client == client && runner.BackendsAfterCatalogRead != nil {
			return runner
		}
	}
	return nil
}

func (p *Proxy) agreementMode() string {
	mode := p.config.Session.Agreement.EffectiveMode()
	if mode == "enforce" && (p.config.Policy.Mode == "audit" || p.policy != nil && p.policy.IsAuditMode()) {
		return "audit"
	}
	return mode
}

func (p *Proxy) clearIdentity(r *http.Request, client, id string) bool {
	if client == "" || !session.SafeID(id) || p.config.Session.Store == "redis" {
		return false
	}
	explicit := false
	for _, key := range []string{p.config.Session.Header, session.ClaudeCodeSessionHeader} {
		if values := r.Header.Values(key); len(values) > 0 {
			if len(values) != 1 || values[0] != id {
				return false
			}
			explicit = true
		}
	}
	if len(r.Header.Values("X-Elida-API-Key")) > 1 || len(r.Header.Values("Authorization")) > 1 {
		return false
	}
	for _, key := range p.config.Proxy.Auth.Keys {
		if key.Name != client && (secureCompare(key.Key, r.Header.Get("X-Elida-API-Key")) || secureCompare("Bearer "+key.Key, r.Header.Get("Authorization"))) {
			return false
		}
	}
	return explicit
}

func termsError(w http.ResponseWriter, reason string) (int, int64) {
	field := "tools"
	switch reason {
	case "model_changed", "destination_model":
		field = "model"
	case "output_limit_exceeded", "destination_limit":
		field = "max_tokens"
	case "streaming_added", "destination_stream":
		field = "stream"
	case "session_unavailable", "ambiguous_identity", "unsupported_agreement":
		field = "session"
	case "backend_changed", "destination_not_approved", sensitiveDestinationDenied:
		field = "backend"
	case "invalid_offer":
		field = "request"
	}
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "out_of_terms_call", "field": field, "message": reason}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	n, _ := w.Write(b)
	return http.StatusForbidden, int64(n)
}

func (p *Proxy) auditTerms(ctx context.Context, s *session.Session, ev session.LiveEvent) {
	if p.storage == nil {
		return
	}
	ev.Timestamp = time.Now().UTC()
	severity := "info"
	if ev.Type == "out_of_terms_call" {
		severity = "warning"
	}
	if err := p.storage.RecordEvent(ctx, storage.EventType(ev.Type), s.ID, severity, ev); err != nil {
		slog.Warn("agreement audit write failed", "error", err)
	}
}

func (p *Proxy) termsFinding(ctx context.Context, s *session.Session, reason, action string) {
	ev := session.LiveEvent{Type: "out_of_terms_call", Finding: reason, Action: action, AgreementHash: s.AgreementHash()}
	p.manager.PublishTerms(s, ev)
	p.auditTerms(ctx, s, ev)
}

// Reject ambiguous JSON instead of relying on providers to resolve duplicate
// keys the same way. Bound nesting independently of prompt size.
func uniqueJSON(d *json.Decoder, depth int) bool {
	if depth > 128 {
		return false
	}
	t, err := d.Token()
	if err != nil {
		return false
	}
	if t != json.Delim('{') && t != json.Delim('[') {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		if t == json.Delim('{') {
			key, keyErr := d.Token()
			name, ok := key.(string)
			if !ok || keyErr != nil || seen[name] {
				return false
			}
			switch strings.ToLower(name) {
			case "function", "name", "type", "parameters", "input_schema":
				if depth <= 4 && strings.ToLower(name) != name {
					return false
				}
			}
			seen[name] = true
		}
		if !uniqueJSON(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

func validOffer(body []byte, format string) bool {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if !uniqueJSON(d, 0) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return false
	}
	for k, v := range fields {
		switch strings.ToLower(k) {
		case "functions", "function_call":
			return false
		case "model", "messages", "tools", "stream", "max_tokens", "max_completion_tokens":
			if k != strings.ToLower(k) || string(v) == "null" {
				return false
			}
		}
	}
	if format == formatAnthropic && fields["max_tokens"] == nil {
		return false
	}
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if v, ok := fields[k]; ok {
			var limit int
			if json.Unmarshal(v, &limit) != nil || limit <= 0 {
				return false
			}
		}
	}
	if fields["max_tokens"] != nil && fields["max_completion_tokens"] != nil {
		return false
	}
	var req struct {
		Messages []struct{ Role string }
		Tools    []offeredTool
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	for _, m := range req.Messages {
		if m.Role == "" {
			return false
		}
	}
	for _, tool := range req.Tools {
		if format == formatAnthropic {
			if tool.Function != nil || tool.Name == "" || len(tool.InputSchema) == 0 {
				return false
			}
		} else if tool.Function == nil || tool.Name != "" || len(tool.InputSchema) != 0 || tool.Type != "function" {
			return false
		}
	}
	return true
}

func (p *Proxy) prepareTerms(w http.ResponseWriter, r *http.Request, s *session.Session, b *router.Backend, raw []byte, client, mode string, stream bool) (*termsGuard, bool) {
	enforce := mode == "enforce"
	offer, ok := chatOffer(raw)
	if !ok || !validOffer(raw, apiFormat(b.Type)) {
		if enforce {
			p.termsFinding(r.Context(), s, "invalid_offer", "deny")
			termsError(w, "invalid_offer")
			return nil, false
		}
		p.termsFinding(r.Context(), s, "invalid_offer", "audit")
		return nil, true
	}
	offer.Stream, offer.Backend = stream, b.Name
	limit := permittedTerms(offer, p.config.Session.Agreement, b, p.config.Backends[b.Name])
	return &termsGuard{offer: offer, limit: limit, client: client, enforce: enforce}, true
}

func (p *Proxy) applyTerms(w http.ResponseWriter, r *http.Request, s *session.Session, g *termsGuard, commit bool) bool {
	var events []session.LiveEvent
	if commit {
		events = p.manager.CheckTerms(s, g.offer, g.limit, g.enforce)
	} else if g.enforce {
		events = p.manager.PreflightTerms(s, g.offer, g.limit)
	}
	reason := ""
	for _, ev := range events {
		p.auditTerms(r.Context(), s, ev)
		if ev.Action == "deny" {
			reason = ev.Finding
		}
	}
	if reason != "" {
		termsError(w, reason)
		return false
	}
	return true
}

func (g *termsGuard) destination(p *Proxy, s *session.Session, b *router.Backend, raw []byte) string {
	if g.dlp != nil {
		exposed, valid := p.manager.CatalogExposure(s, g.client, g.dlp.Name)
		if !valid {
			return "session_unavailable"
		}
		if exposed && !slices.Contains(g.dlp.BackendsAfterCatalogRead, b.Name) {
			return sensitiveDestinationDenied
		}
	}
	return g.destinationTerms(p, s, b, raw)
}

// Check the exact outgoing body against the admitted client offer. Only an
// explicit per-client/backend mapping can change the model on a new leg.
func (g *termsGuard) destinationTerms(p *Proxy, s *session.Session, b *router.Backend, raw []byte) string {
	caps := p.config.Backends[b.Name]
	expected := g.offer.Model
	if b.Name != g.offer.Backend {
		expected = p.config.Session.Agreement.FallbackModels[g.client][b.Name]
		if expected == "" || b.APIKey == "" {
			return "destination_not_approved"
		}
	}
	out, ok := chatOffer(raw)
	if !ok || !validOffer(raw, apiFormat(b.Type)) {
		return "invalid_offer"
	}
	if out.Model != expected || len(b.Models) > 0 && !router.ModelMatches(b.Models, out.Model) {
		return "destination_model"
	}
	if out.Stream && !g.offer.Stream || g.offer.Stream && caps.NoStreaming {
		return "destination_stream"
	}
	if !maps.Equal(out.Tools, g.offer.Tools) {
		return "destination_schema"
	}
	for name := range out.Tools {
		if caps.SupportedTools != nil && !slices.Contains(caps.SupportedTools, name) {
			return "destination_tool"
		}
	}
	if g.offer.MaxOutput > 0 && out.MaxOutput != g.offer.MaxOutput || b.MaxOutputTokens > 0 && (out.MaxOutput == 0 || out.MaxOutput > b.MaxOutputTokens) {
		return "destination_limit"
	}
	if b.ContextWindow > 0 {
		budget := b.ContextWindow - out.MaxOutput
		if budget <= 0 || s.EstimatePromptTokens(int64(len(raw))) > int64(budget) {
			return "destination_limit"
		}
	}
	return ""
}

func (p *Proxy) termsDestination(ctx context.Context, s *session.Session, b *router.Backend, req *http.Request) string {
	g, _ := ctx.Value(termsKey{}).(*termsGuard)
	if g == nil {
		return ""
	}
	raw, err := clientBody(req)
	reason := "invalid_offer"
	if err == nil {
		reason = g.destination(p, s, b, raw)
	}
	if reason == "" {
		return ""
	}
	if !g.enforce {
		p.termsFinding(ctx, s, reason, "audit")
		return ""
	}
	g.skipped = reason
	p.termsFinding(ctx, s, reason, "deny")
	return reason
}

func termsSkip(ctx context.Context) string {
	g, _ := ctx.Value(termsKey{}).(*termsGuard)
	if g != nil {
		return g.skipped
	}
	return ""
}

// A same-format leg only needs the caller's original fields and an approved
// model substitution. The legacy rehydrator defaults an omitted stream to
// true and decodes numeric schema values as floats.
func agreementRetry(src *http.Request, raw []byte, model string) (*http.Request, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("invalid chat object")
	}
	name, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	fields["model"] = name
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(src.Context(), src.Method, src.URL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = src.Header.Clone()
	req.Header.Del("Content-Length")
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	return req, nil
}
