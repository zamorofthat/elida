package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/router"
)

func TestAgreementObserve(t *testing.T) {
	srv, sent := replyingBackend(t, 200, "application/json", openAIReply)
	p := newFailoverProxyWith(t, []failoverBackend{{name: "primary", srv: srv, cfg: config.BackendConfig{URL: srv.URL, Type: "openai", Default: true}}}, nil)
	feed := p.manager.EnableLive()
	post := func(id, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", id)
		w := serve(p, req)
		if w.Code != want {
			t.Fatalf("want %d got %d %s", want, w.Code, w.Body.String())
		}
	}
	const original = `{ "model":"demo","messages":[{"role":"user","content":"secret prompt"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}}],"max_completion_tokens":10 }`
	post("off", original, 200)
	off, _ := p.manager.Get("off")
	if off.Snapshot().Agreement != nil {
		t.Fatal("enabled by default")
	}
	p.config.Session.Agreement.Observe = true
	p.manager.EnableTermsObservation()
	cfg := continuityRule("forbidden_marker")
	cfg.Rules[0].Target = "request"
	p.policy = policy.NewEngine(cfg)
	post("s", strings.Replace(original, "secret prompt", "forbidden_marker", 1), 403)
	s, _ := p.manager.Get("s")
	if s.Snapshot().Agreement != nil {
		t.Fatal("rejected request established terms")
	}
	reordered := strings.Replace(original, `"type":"object","properties":{"a":{"type":"string"}}`, `"properties":{"a":{"type":"string"}},"type":"object"`, 1)
	changed := strings.Replace(original, "string", "integer", 1)
	added := strings.Replace(original, `],"max_completion`, `,{"type":"function","function":{"name":"deploy_prod","parameters":{}}}],"max_completion`, 1)
	for _, body := range []string{original, reordered, changed, added} {
		post("s", body, 200)
		got := sent()
		if got[len(got)-1].body != body {
			t.Fatal("observation changed the forwarded bytes")
		}
	}
	post("other", reordered, 200)
	other, _ := p.manager.Get("other")
	a, b := s.Snapshot().Agreement, other.Snapshot().Agreement
	if a == nil || b == nil || a.Version != 1 || len(a.Hash) != 64 || a.Hash != b.Hash || len(a.Tools) != 1 || a.MaxOutput != 10 {
		t.Fatalf("unstable agreement: %+v %+v", a, b)
	}
	_, head := feed.Cursor()
	var reasons []string
	agreed := 0
	for i := uint64(0); i < head; i++ {
		ev, _, _ := feed.Next(i)
		if ev.Type == "terms_agreed" {
			agreed++
		}
		if ev.Type == "out_of_terms_call" {
			if len(ev.ToolRef) != 64 || ev.AgreementHash != a.Hash {
				t.Fatalf("finding %+v", ev)
			}
			reasons = append(reasons, ev.Finding)
		}
		raw, _ := json.Marshal(ev)
		for _, private := range []string{"secret prompt", "deploy_prod", "forbidden_marker", "properties"} {
			if strings.Contains(string(raw), private) {
				t.Fatalf("sensitive data in %s", raw)
			}
		}
	}
	if agreed != 2 || strings.Join(reasons, ",") != "schema_changed,tool_added" || len(sent()) != 6 {
		t.Fatalf("agreed=%d findings=%v calls=%d", agreed, reasons, len(sent()))
	}
}

func TestAgreementAnthropicLimits(t *testing.T) {
	req := claudeRequest(true)
	var raw json.RawMessage
	if err := json.NewDecoder(req.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	offer, ok := chatOffer(raw)
	if !ok || !offer.Stream || offer.Tools["Bash"] == "" || offer.MaxOutput != 64000 {
		t.Fatalf("offer %+v", offer)
	}
	b := &router.Backend{Models: []string{"claude-*"}, MaxOutputTokens: 2048}
	cfg := config.AgreementConfig{Models: []string{"claude-*"}, Tools: []string{}, DisableStreaming: true, MaxOutput: 4096}
	a := permittedTerms(offer, cfg, b, config.BackendConfig{})
	backendOnly := permittedTerms(offer, config.AgreementConfig{}, b, config.BackendConfig{SupportedTools: []string{"read"}, NoStreaming: true})
	if backendOnly.Stream || len(backendOnly.Tools) != 0 {
		t.Fatalf("backend limits %+v", backendOnly)
	}
	if a.Model != "claude-test" || a.Stream || len(a.Tools) != 0 || a.MaxOutput != 2048 {
		t.Fatalf("limits %+v", a)
	}
}
