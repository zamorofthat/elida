package proxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"elida/internal/router"
	"elida/internal/session"
)

type cacheDomain struct{ mode, salt, fingerprint string }
type cacheDomainKey struct{}

func (p *Proxy) domain(client string, s *session.Session) (cacheDomain, error) {
	cfg := p.config.Isolation
	mode := cfg.Mode
	if mode == "" {
		mode = "tenant"
	}
	if cfg.SessionRisk > 0 {
		score, _, _ := p.policy.GetSessionRiskScore(s.ID)
		tight, err := p.manager.RequireSessionCache(s, score >= cfg.SessionRisk)
		if err != nil {
			return cacheDomain{}, err
		}
		if tight {
			mode = "session"
		}
	}
	id := cfg.Clients[client]
	parts := []string{cfg.Deployment, mode}
	switch mode {
	case "tenant":
		parts = append(parts, id.Tenant)
	case "zone":
		parts = append(parts, id.Tenant, id.Zone)
	case "session":
		parts = append(parts, id.Tenant, id.Zone, client, s.ID, s.StartTime.UTC().Format("20060102T150405.000000000Z"))
	}
	payload, _ := json.Marshal(parts)
	mac := hmac.New(sha256.New, p.cacheSecret)
	mac.Write(payload)
	raw := mac.Sum(nil)
	digest := sha256.Sum256(raw)
	return cacheDomain{mode, hex.EncodeToString(raw), hex.EncodeToString(digest[:16])}, nil
}

// Re-encode just the outer object. The final transport body is separate
// from client replay, policy, capture and failover state.
func cacheBody(body []byte, salt string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return nil, errors.New("expected JSON object")
	}
	for key := range fields {
		if strings.EqualFold(key, "cache_salt") {
			delete(fields, key)
		}
	}
	if salt != "" {
		fields["cache_salt"], _ = json.Marshal(salt)
	}
	return json.Marshal(fields)
}

func (p *Proxy) sendAttempt(b *router.Backend, req *http.Request) (*http.Response, error) {
	if !p.config.Isolation.Enabled {
		return p.replicaRoundTrip(b, req)
	}
	domain, ok := req.Context().Value(cacheDomainKey{}).(cacheDomain)
	if !ok || domain.salt == "" || !p.config.Backends[b.Name].CacheSaltVerified || b.Type != "openai" || req.Body == nil {
		return nil, errors.New("cache isolation unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBodySize+1))
	_ = req.Body.Close()
	if err != nil || len(raw) > maxRequestBodySize {
		return nil, errors.New("invalid isolated request size")
	}
	raw, err = cacheBody(raw, domain.salt)
	if err != nil {
		return nil, err
	}
	out := req.Clone(context.WithValue(req.Context(), cacheDomainKey{}, cacheDomain{}))
	out.Body = io.NopCloser(bytes.NewReader(raw))
	out.ContentLength = int64(len(raw))
	out.GetBody = nil
	out.Header.Del("Content-Length")
	out.Header.Del("X-Api-Key")
	if b.APIKey == "" {
		out.Header.Del("Authorization")
	}
	out.Header.Set("Content-Type", "application/json")
	if err := kvLabDispatch(req); err != nil {
		_ = out.Body.Close()
		return nil, err
	}
	resp, err := p.replicaRoundTrip(b, out)
	if resp != nil {
		// Validation errors may echo the full input including the server salt.
		if resp.StatusCode >= 300 {
			closeResponse(resp)
			resp.Body = io.NopCloser(strings.NewReader(`{"error":"isolated upstream request failed"}`))
			resp.ContentLength = -1
			resp.Header.Del("Content-Length")
			resp.Header.Del("Content-Encoding")
			resp.Header.Set("Content-Type", "application/json")
		}
	}
	return resp, err
}
