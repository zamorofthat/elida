package proxy

import (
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
	cfg.Control.Enabled = true
	cfg.Control.Auth.Enabled = true
	cfg.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://login.example", ClientID: "ctrl", GroupRoles: map[string]string{"reviews": "approver"}}
	cfg.Proxy.Auth.Enabled = true
	cfg.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "dev", Key: "secret"}}
	cfg.Approvals = approval.Config{Enabled: true}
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
	if !q.Review(id, "oidc:pat", true) {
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
