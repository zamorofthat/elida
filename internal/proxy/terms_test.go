package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
)

func enforcingPair(t *testing.T) (*Proxy, *switchBackend, func() []sentRequest) {
	t.Helper()
	p, primary, sent := crossPair(t, 200, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "alice", Key: "alice-key"}}}
	p.config.Session.Agreement = config.AgreementConfig{Mode: "enforce", FallbackModels: map[string]map[string]string{"alice": {"fallback": "fb-model"}}}
	p.manager.EnableTermsObservation()
	return p, primary, sent
}

func termsRequest(t *testing.T, edit func(string) string) *http.Request {
	t.Helper()
	r := claudeRequest(false)
	r.Header.Set("X-Elida-API-Key", "alice-key")
	if edit != nil {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		next := edit(string(raw))
		r.Body = io.NopCloser(strings.NewReader(next))
		r.ContentLength = int64(len(next))
	}
	return r
}

func addDeployment(body string) string {
	return strings.Replace(body, `"tools":[`, `"tools":[{"name":"deploy_prod","input_schema":{"type":"object"}},`, 1)
}

func TestTermsEnforcedAcrossFailover(t *testing.T) {
	p, primary, sent := enforcingPair(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	p.SetStorage(store)
	feed := p.manager.EnableLive()
	for i := range 3 {
		primary.down.Store(i == 1)
		w := serve(p, termsRequest(t, nil))
		if w.Code != 200 {
			t.Fatalf("turn %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	w := serve(p, termsRequest(t, addDeployment))
	if w.Code != 403 || !strings.Contains(w.Body.String(), `"field":"tools"`) || !strings.Contains(w.Body.String(), "tool_added") || strings.Contains(w.Body.String(), "deploy_prod") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if len(sent()) != 2 || len(primary.seen()) != 2 {
		t.Fatalf("unexpected primary %v fallback %d", primary.seen(), len(sent()))
	}
	s, _ := p.manager.Get("alice:s1")
	snap := s.Snapshot()
	f := snap.LastTermsFinding
	if f == nil || f.Reason != "tool_added" || f.Action != "deny" || len(f.ToolRef) != 64 || len(snap.Agreement.Tools) != 1 {
		t.Fatalf("finding %+v", f)
	}
	_, head := feed.Cursor()
	ev, _, gap := feed.Next(head - 1)
	if gap || ev.Finding != f.Reason || ev.Action != f.Action || ev.ToolRef != f.ToolRef || ev.AgreementHash != snap.Agreement.Hash {
		t.Fatalf("live %+v", ev)
	}
	events, err := store.GetSessionEvents(s.ID)
	if err != nil || len(events) != 2 {
		t.Fatalf("audit entries: %v %v", events, err)
	}
	var found bool
	for _, row := range events {
		if strings.Contains(string(row.Data), "deploy_prod") {
			t.Fatal("tool name leaked")
		}
		if row.Type == "out_of_terms_call" {
			var data session.LiveEvent
			if json.Unmarshal(row.Data, &data) != nil || data.Finding != ev.Finding || data.Action != "deny" {
				t.Fatalf("audit event %s", row.Data)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("missing audit rejection")
	}
}

func TestTermsGlobalAuditAndTightening(t *testing.T) {
	p, primary, _ := enforcingPair(t)
	p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "audit"})
	for _, edit := range []func(string) string{nil, addDeployment} {
		if w := serve(p, termsRequest(t, edit)); w.Code != 200 {
			t.Fatalf("audit blocked: %s", w.Body.String())
		}
	}
	p.policy.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
	if w := serve(p, termsRequest(t, addDeployment)); w.Code != 403 {
		t.Fatalf("reload: %d", w.Code)
	}
	p.config.Session.Agreement.Tools = []string{}
	if w := serve(p, termsRequest(t, nil)); w.Code != 403 {
		t.Fatalf("tightening: %d", w.Code)
	}
	if len(primary.seen()) != 2 {
		t.Fatal("rejected turns reached provider")
	}
}

func TestTermsInvalidFirstOffer(t *testing.T) {
	p, primary, _ := enforcingPair(t)
	missing := termsRequest(t, nil)
	missing.Header.Del("X-Session-ID")
	ambiguous := termsRequest(t, nil)
	ambiguous.Header.Set(session.ClaudeCodeSessionHeader, "s2")
	duplicate := termsRequest(t, func(s string) string { return strings.Replace(s, `"model":`, `"model":"other","model":`, 1) })
	broken := termsRequest(t, func(string) string { return "{" })
	for _, req := range []*http.Request{missing, ambiguous, duplicate, broken} {
		w := serve(p, req)
		if w.Code < 400 {
			t.Fatalf("allowed invalid request: %d", w.Code)
		}
	}
	p.config.Session.Agreement.Tools = []string{"Bash"}
	if w := serve(p, termsRequest(t, addDeployment)); w.Code != 403 {
		t.Fatalf("bad first offer: %d", w.Code)
	}
	s, _ := p.manager.Get("alice:s1")
	if s.Snapshot().Agreement != nil || len(primary.seen()) != 0 {
		t.Fatal("invalid offer established terms or reached backend")
	}
	if w := serve(p, termsRequest(t, nil)); w.Code != 200 {
		t.Fatal("valid request failed after rejection")
	}
}

func TestTermsDestinationLimits(t *testing.T) {
	for _, kind := range []string{"unapproved", "model", "context", "tools", "limit", "revoked_pin"} {
		t.Run(kind, func(t *testing.T) {
			p, primary, sent := enforcingPair(t)
			primary.down.Store(true)
			b, _ := p.router.GetBackend("fallback")
			switch kind {
			case "unapproved":
				p.config.Session.Agreement.FallbackModels = nil
			case "model":
				p.config.Session.Agreement.FallbackModels["alice"]["fallback"] = "different"
			case "context":
				b.ContextWindow = 1
			case "tools":
				p.config.Backends = map[string]config.BackendConfig{"fallback": {SupportedTools: []string{"Read"}}}
			case "limit":
				b.MaxOutputTokens = 512
			case "revoked_pin":
				if w := serve(p, termsRequest(t, nil)); w.Code != 200 {
					t.Fatalf("initial: %s", w.Body.String())
				}
				p.config.Session.Agreement.FallbackModels = nil
				primary.down.Store(false)
				if w := serve(p, termsRequest(t, nil)); w.Code != 200 || len(sent()) != 1 || len(primary.seen()) != 2 {
					t.Fatalf("revoked pin: %d %d", w.Code, len(sent()))
				}
				return
			}
			w := serve(p, termsRequest(t, nil))
			if w.Code < 400 || len(sent()) != 0 {
				t.Fatalf("ineligible fallback got %d requests, response %d", len(sent()), w.Code)
			}
		})
	}
}

func TestTermsSameFormatPreservesNonStreaming(t *testing.T) {
	p, primary, fallback := stickyPair(t)
	p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "alice", Key: "client-key"}}}
	p.config.Session.Agreement = config.AgreementConfig{Mode: "enforce", FallbackModels: map[string]map[string]string{"alice": {"fallback": "fb-model"}}}
	p.manager.EnableTermsObservation()
	primary.down.Store(true)
	chat(t, p, "s1")
	primary.down.Store(false)
	chat(t, p, "s1")
	if len(primary.seen()) != 1 || len(fallback.seen()) != 2 {
		t.Fatal("allowed nonstreaming chat did not stay pinned")
	}
}

func TestTermsSkipIncompatibleReplica(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", openAIReply)
	small := newSwitchBackend(t, "application/json", openAIReply)
	ready := newSwitchBackend(t, "application/json", openAIReply)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "small", srv: small.srv, cfg: config.BackendConfig{URL: small.srv.URL, Type: "openai", Model: "small-model", APIKey: "small-key"}},
		{name: "ready", srv: ready.srv, cfg: config.BackendConfig{URL: ready.srv.URL, Type: "openai", Model: "ready-model", APIKey: "ready-key"}},
	})
	p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "alice", Key: "client-key"}}}
	p.config.Session.Agreement = config.AgreementConfig{Mode: "enforce", FallbackModels: map[string]map[string]string{"alice": {"ready": "ready-model", "small": "small-model"}}}
	p.manager.EnableTermsObservation()
	limited, _ := p.router.GetBackend("small")
	limited.ContextWindow = 1
	primary.down.Store(true)
	chat(t, p, "s1")
	if len(small.seen()) != 0 || len(ready.seen()) != 1 {
		t.Fatalf("small %v ready %v", small.seen(), ready.seen())
	}
}

func TestTermsSchemaAndGlobalAudit(t *testing.T) {
	p, primary, _ := enforcingPair(t)
	if w := serve(p, termsRequest(t, nil)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	change := func(s string) string { return strings.Replace(s, `"type":"string"`, `"type":"integer"`, 1) }
	if w := serve(p, termsRequest(t, change)); w.Code != 403 || !strings.Contains(w.Body.String(), "schema_changed") {
		t.Fatalf("schema: %d %s", w.Code, w.Body.String())
	}
	p.config.Policy.Mode = "audit"
	if w := serve(p, termsRequest(t, change)); w.Code != 200 || len(primary.seen()) != 2 {
		t.Fatalf("global audit: %d", w.Code)
	}
}

func TestAgentAgreementEffectiveMode(t *testing.T) {
	p, _, _ := enforcingPair(t)
	p.config.Policy.Mode = "audit"
	p.config.Session.Agreement.Tools = []string{}
	if w := serve(p, termsRequest(t, nil)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	s, err := p.manager.Lookup("alice:s1")
	if err != nil || s == nil || s.AgreementHash() == "" {
		t.Fatal("missing audited agreement")
	}
	if f := s.Snapshot().LastTermsFinding; f == nil || f.Action != "audit" {
		t.Fatal("global audit mode did not override enforcement")
	}
	hash := s.AgreementHash()
	p.config.Policy.Mode = "enforce"
	if w := serve(p, termsRequest(t, nil)); w.Code != 403 || s.AgreementHash() != hash {
		t.Fatal("expected denial without replacing audited terms")
	}
	r := termsRequest(t, nil)
	r.Header.Set("X-Session-ID", "fresh")
	if w := serve(p, r); w.Code != 403 {
		t.Fatal("fresh enforcement missing")
	}
}

func TestAgentRunHeaders(t *testing.T) {
	for _, status := range []int{200, 500} {
		primary, sent := replyingBackend(t, status, "application/json", openAIReply)
		fallback, retries := replyingBackend(t, 200, "application/json", openAIReply)
		p := newFailoverProxy(t, []failoverBackend{
			{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
			{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
		})
		r := termsRequest(t, nil)
		r.URL.Path = "/v1/chat/completions"
		r.Body = io.NopCloser(strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hello"}]}`))
		r.ContentLength = -1
		p.config.AgentControls.Mode = "observe"
		p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "alice", Key: "alice-key"}}}
		r.Header.Set("X-Session-ID", session.AgentJobPrefix+"job.worker")
		r.Header.Set(session.ClaudeCodeSessionHeader, "alice:"+session.AgentJobPrefix+"job.worker")
		r.Header.Set("X-Elida-Agent-Parent", "fake")
		r.Header.Set("x-elida-agent-ticket", "secret")
		w := serve(p, r)
		if w.Code != 200 || len(sent()) == 0 || status == 500 && len(retries()) == 0 {
			t.Fatalf("provider fixture %d: %d", status, w.Code)
		}
		for _, req := range append(sent(), retries()...) {
			for name := range req.header {
				if strings.HasPrefix(strings.ToLower(name), "x-elida-agent-") || strings.EqualFold(name, "X-Session-ID") || strings.EqualFold(name, session.ClaudeCodeSessionHeader) {
					t.Errorf("leaked %s", name)
				}
			}
		}
	}
}

func TestAgentRunBootstrap(t *testing.T) {
	for _, kind := range []string{"explicit", "ambiguous", "implicit", "unsupported", "failed"} {
		t.Run(kind, func(t *testing.T) {
			p, primary, sent := enforcingPair(t)
			p.config.Session.Agreement.Mode = "audit"
			p.config.AgentControls.Mode = "observe"
			runs, err := p.manager.EnableAgentRuns()
			if err != nil {
				t.Fatal(err)
			}
			grant, err := runs.Start(session.AgentInitiator{Issuer: "id", Subject: "op", Client: "alice", Runner: "local", Profile: "supervisor"}, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			raw := grant.JobID + ".worker"
			r := termsRequest(t, nil)
			r.Header.Set("X-Session-ID", raw)
			r.Header.Set("X-Elida-Agent-Parent", "someone")
			switch kind {
			case "ambiguous":
				r.Header.Add("X-Session-ID", "another")
			case "implicit":
				p.config.Session.DeriveFrom.OpenAIUser = true
				r = termsRequest(t, func(s string) string { return strings.Replace(s, "{", `{"user":"`+raw+`",`, 1) })
				r.Header.Del("X-Session-ID")
			case "unsupported":
				r.URL.Path = "/v1/responses"
			case "failed":
				primary.down.Store(true)
				p.SetFailoverController(nil)
			}
			w := serve(p, r)
			if kind == "failed" && w.Code == 200 {
				t.Fatal("fixture unexpectedly succeeded")
			}
			if _, ok := runs.Root("local", grant.JobID); ok {
				t.Fatal("headers registered a node")
			}
			_, registerErr := runs.RegisterNode(t.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{
				JobID: grant.JobID, Ticket: grant.Ticket, SessionID: raw,
			})
			if (registerErr == nil) != (kind == "explicit") {
				t.Fatalf("registration error %v after HTTP %d, retries %d", registerErr, w.Code, len(sent()))
			}
			for _, url := range []string{"/v1/nodes", "/v1/jobs/id/root"} {
				attempt := termsRequest(t, nil)
				attempt.URL.Path = url
				if w := serve(p, attempt); w.Code != 404 {
					t.Errorf("runner route on proxy: %d", w.Code)
				}
			}
		})
	}
}
