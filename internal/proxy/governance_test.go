package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/config"
	"elida/internal/identity"
	"elida/internal/pdp"
	"elida/internal/session"
)

func TestGovernedAdmission(t *testing.T) {
	target, sent := replyingBackend(t, 200, "application/json", openAIReply)
	var mode atomic.Value
	mode.Store("require_approval")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "private") || strings.Contains(string(body), "secret") || !strings.Contains(string(body), `"subject":"client:dev"`) || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected metadata %s", body)
		}
		result, _ := mode.Load().(string)
		_, _ = io.WriteString(w, `{"result":"`+result+`"}`)
	}))
	defer server.Close()
	cfg := &config.Config{Backend: target.URL, Session: config.SessionConfig{Header: "X-Session-ID", GenerateIfMissing: true}}
	configureReview(cfg)
	cfg.ExternalPolicy = pdp.Config{Enabled: true, Endpoint: server.URL}
	q := approval.New(cfg.Approvals)
	store := session.NewMemoryStore()
	p, err := New(cfg, store, session.NewManager(store, time.Minute), WithApprovals(q))
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"model":"x","messages":[{"role":"user","content":"private"}]}`
	request := func(path, raw, id string) *http.Request {
		r := httptest.NewRequest("POST", path, strings.NewReader(raw))
		r.Header.Set("Authorization", "Bearer secret")
		r.Header.Set("X-Session-ID", "s")
		r.Header.Set("User-Agent", "test")
		r.Header.Set("X-Provider-Project", "original")
		r.Header.Set("Content-Type", "application/json")
		if id != "" {
			r.Header.Set(approval.Header, id)
		}
		return r
	}
	const route = "/v1/chat/completions"
	for _, r := range []*http.Request{request("/v1/unmanaged", body, ""), request(route+"?model=other", body, ""), request(route, `{"model":"y","model":"x"}`, ""), request(route, `{"model":"x","Model":"y"}`, ""), request("/health", body, "")} {
		if serve(p, r).Code < 400 {
			t.Fatal("unguarded request")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected policy requests")
	}
	if w := serve(p, request(route, body, "")); w.Code != 403 || len(q.List()) != 1 {
		t.Fatalf("expected review, got %d %s", w.Code, w.Body.String())
	}
	id := q.List()[0].ID
	if !q.ReviewAs(id, "", "oidc:pat", true) {
		t.Fatal("review")
	}
	if serve(p, request(route, body+" ", id)).Code != 403 {
		t.Fatal("changed body accepted")
	}
	changed := request(route, body, id)
	changed.Header.Set("X-Provider-Project", "different")
	if serve(p, changed).Code != 403 {
		t.Fatal("changed project accepted")
	}
	mode.Store("deny")
	if serve(p, request(route, body, id)).Code != 403 {
		t.Fatal("approval bypassed denial")
	}
	mode.Store("invalid")
	if serve(p, request(route, body, id)).Code != 503 {
		t.Fatal("invalid PDP response accepted")
	}
	if len(sent()) != 0 {
		t.Fatal("unapproved request reached backend")
	}
	mode.Store("require_approval")
	if w := serve(p, request(route, body, id)); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if serve(p, request(route, body, id)).Code != 403 {
		t.Fatal("replayed approval")
	}
	got := sent()
	if len(got) != 1 || got[0].header.Get(approval.Header) != "" || got[0].header.Get("Authorization") != "" {
		t.Fatal("credential or approval leaked")
	}
	mode.Store("allow")
	if w := serve(p, request("/v1/messages", body, "")); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func configureReview(cfg *config.Config) {
	cfg.Control.Enabled = true
	cfg.Control.Auth.Enabled = true
	cfg.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://login.example", ClientID: "ctrl", GroupRoles: map[string]string{"reviews": "approver"}}
	cfg.Proxy.Auth.Enabled = true
	cfg.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "dev", Key: "secret"}}
	cfg.Approvals = approval.Config{Enabled: true}
}

func TestGovernedApprovalBindsSelectedReplica(t *testing.T) {
	cfg := approval.Config{Enabled: true, Actions: []string{"inference"}}
	q := approval.New(cfg)
	p, a, b := kvFixture(t, func(c *config.Config) {
		configureReview(c)
		c.Approvals = cfg
	}, WithApprovals(q))
	call := func(id string) *httptest.ResponseRecorder {
		r := kvRequest("turn")
		r.Header.Set("Authorization", "Bearer secret")
		if id != "" {
			r.Header.Set(approval.Header, id)
		}
		return serve(p, r)
	}
	p.kv.active["a"] = 2
	w := call("")
	items := q.List()
	if w.Code != 403 || len(items) != 1 || items[0].Target != "b" || p.kv.active["b"] != 0 {
		t.Fatalf("pending spill should name b and release it: %d %+v, active %v", w.Code, items, p.kv.active)
	}
	id := items[0].ID
	if !q.ReviewAs(id, "", "oidc:pat", true) {
		t.Fatal("could not approve replica b")
	}
	p.kv.active["a"], p.kv.active["b"] = 0, 2
	if w = call(id); w.Code != 403 || len(a())+len(b()) != 0 || p.kv.active["a"] != 0 {
		t.Fatalf("wrong replica accepted or reservation leaked: %d, active %v", w.Code, p.kv.active)
	}
	p.kv.active["a"], p.kv.active["b"] = 2, 0
	if w = call(id); w.Code != 200 || len(a()) != 0 || len(b()) != 1 || len(q.List()) != 0 {
		t.Fatalf("valid retry should reach b once: %d %s", w.Code, w.Body.String())
	}
	if b()[0].header.Get(approval.Header) != "" {
		t.Fatal("approval leaked to replica")
	}
}

func TestGovernedAgreementStartsOnAdmission(t *testing.T) {
	for _, decision := range []string{"deny", "require_approval", "unavailable"} {
		t.Run(decision, func(t *testing.T) {
			target, sent := replyingBackend(t, 200, "application/json", openAIReply)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					_, _ = io.WriteString(w, `{"result":"`+decision+`"}`)
					return
				}
				_, _ = io.WriteString(w, `{"result":"allow"}`)
			}))
			defer server.Close()
			cfg := &config.Config{Backend: target.URL, Session: config.SessionConfig{Header: "X-Session-ID"}}
			configureReview(cfg)
			cfg.Session.Agreement.Mode = "enforce"
			cfg.ExternalPolicy = pdp.Config{Enabled: true, Endpoint: server.URL}
			q := approval.New(cfg.Approvals)
			store := session.NewMemoryStore()
			p, err := New(cfg, store, session.NewManager(store, time.Minute), WithApprovals(q))
			if err != nil {
				t.Fatal(err)
			}
			call := func(model string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hello"}]}`))
				r.Header.Set("Authorization", "Bearer secret")
				r.Header.Set("X-Session-ID", "turn")
				r.Header.Set("Content-Type", "application/json")
				return serve(p, r)
			}
			want := 403
			if decision == "unavailable" {
				want = 503
			}
			w := call("first")
			s, ok := p.manager.Get("dev:turn")
			if w.Code != want || calls.Load() != 1 || !ok || len(sent()) != 0 || (decision == "require_approval" && len(q.List()) != 1) {
				t.Fatalf("expected blocked first offer, got %d %s", w.Code, w.Body.String())
			}
			if s.AgreementHash() != "" {
				t.Error("blocked offer committed terms")
			}
			if w = call("second"); w.Code != 200 || s.AgreementHash() == "" || s.Snapshot().Agreement.Model != "second" {
				t.Fatalf("admitted offer did not establish terms: %d %s", w.Code, w.Body.String())
			}
			if w = call("first"); w.Code != 403 || !strings.Contains(w.Body.String(), "model_changed") || len(sent()) != 1 || calls.Load() != 2 {
				t.Fatalf("terms should reject a changed model before another decision: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestGovernedModelDiscovery(t *testing.T) {
	t.Setenv("EAST_FLEET_TOKEN", strings.Repeat("f", 40))
	t.Setenv("EAST_POLICY_TOKEN", "test-policy")
	t.Setenv("DEV_PROXY_KEY", "test-proxy")
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"east","revision":1,"suspended":false,"allowed_models":["local","blocked","missing"]}`)
	}))
	defer manager.Close()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.URL.RequestURI() != "/base/v1/models" || r.ContentLength != 0 {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		for _, h := range []string{"Authorization", "X-Elida-API-Key", approval.Header, "X-Session-ID", "Cookie"} {
			if r.Header.Get(h) != "" {
				t.Errorf("discovery forwarded %s", h)
			}
		}
		w.Header().Set("Set-Cookie", "private")
		_, _ = io.WriteString(w, `{"data":[{"id":"local","owned_by":"private"},{"id":"blocked"},{"id":"no-fleet"},{"id":"local"}]}`)
	}))
	defer upstream.Close()

	for _, source := range []string{"single", "configured"} {
		t.Run(source, func(t *testing.T) {
			cfg, err := config.Load("../../configs/enterprise-proxy.yaml")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Fleet.ManagerURL = manager.URL
			cfg.Routing.BlockedModels = []string{"block*"}
			cfg.Backend = upstream.URL + "/base"
			if source == "configured" {
				cfg.Backends = map[string]config.BackendConfig{
					"site": {URL: cfg.Backend, Default: true, Models: []string{"local", "blocked", "no-fleet", "wild*"}},
				}
			}
			store := session.NewMemoryStore()
			p, err := New(cfg, store, session.NewManager(store, time.Minute), WithApprovals(approval.New(cfg.Approvals)))
			if err != nil {
				t.Fatal(err)
			}
			list := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("GET", "/v1/models", strings.NewReader("private"))
				r.Header.Set("Authorization", "Bearer test-proxy")
				r.Header.Set("X-Session-ID", "private")
				r.Header.Set(approval.Header, "private")
				r.Header.Set("Cookie", "private")
				return serve(p, r)
			}
			before := calls.Load()
			if w := list(); w.Code != 200 || !strings.Contains(w.Body.String(), `"data":[]`) || calls.Load() != before {
				t.Fatalf("closed fleet should list nothing locally: %d %s", w.Code, w.Body.String())
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); p.RunFleet(ctx) }()
			defer func() { cancel(); <-done }()
			for until := time.Now().Add(3 * time.Second); !p.agent.Allow("local"); {
				if time.Now().After(until) {
					t.Fatal("fleet did not sync")
				}
				time.Sleep(time.Millisecond)
			}
			w := list()
			var got modelListResponse
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Data) != 1 || got.Data[0].ID != "local" ||
				strings.Contains(w.Body.String(), "private") || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("unexpected discovery response %d %s", w.Code, w.Body.String())
			}
			want := before
			if source == "single" {
				want++
			}
			if calls.Load() != want || len(p.manager.ListAll()) != 0 {
				t.Fatal("unexpected backend traffic or session creation")
			}
		})
	}
}

func TestGovernedModelDiscoveryRejectsInvalidUpstream(t *testing.T) {
	for _, response := range []string{"redirect", `{"data":[{"id":"x","id":"y"}]}`, `{"data":[]}` + strings.Repeat(" ", 1<<20)} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				t.Error("followed redirect")
			}
			if response == "redirect" {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
				return
			}
			_, _ = io.WriteString(w, response)
		}))
		cfg := &config.Config{Backend: upstream.URL}
		configureReview(cfg)
		cfg.Approvals.Actions = []string{"inference"}
		store := session.NewMemoryStore()
		p, err := New(cfg, store, session.NewManager(store, time.Minute), WithApprovals(approval.New(cfg.Approvals)))
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/v1/models", nil)
		r.Header.Set("X-Elida-API-Key", "secret")
		w := serve(p, r)
		upstream.Close()
		if w.Code != 502 || w.Header().Get("Location") != "" {
			t.Errorf("accepted invalid discovery response: %d", w.Code)
		}
	}
}
