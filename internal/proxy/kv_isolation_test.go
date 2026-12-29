package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

func isolated(t *testing.T, mode string) func(*config.Config) {
	t.Helper()
	t.Setenv("TEST_KV_SECRET", strings.Repeat("x", 32))
	return func(c *config.Config) {
		c.Proxy.Auth.Enabled = true
		c.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "alice", Key: "a-key"}, {Name: "bob", Key: "b-key"}}
		c.Isolation = config.IsolationConfig{Enabled: true, Mode: mode, SaltSecretRef: "env:TEST_KV_SECRET", Deployment: "test", Clients: map[string]config.CacheIdentity{"alice": {Tenant: "team", Zone: "one"}, "bob": {Tenant: "team", Zone: "two"}}}
		for name, b := range c.Backends {
			b.CacheSaltVerified = true
			c.Backends[name] = b
		}
	}
}
func saltedRequest(client, id string) *http.Request {
	req := kvRequest(id)
	req.Header.Set("X-Elida-API-Key", client+"-key")
	return req
}
func saltOf(t *testing.T, req sentRequest) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(req.body), &obj); err != nil {
		t.Fatal(err)
	}
	salt, _ := obj["cache_salt"].(string)
	if len(salt) != 64 {
		t.Fatalf("invalid salt length %d", len(salt))
	}
	return salt
}
func TestKVIsolationModes(t *testing.T) {
	for _, mode := range []string{"shared", "tenant", "zone", "session"} {
		t.Run(mode, func(t *testing.T) {
			p, a, _ := kvFixture(t, isolated(t, mode))
			for _, req := range []*http.Request{saltedRequest("a", "s"), saltedRequest("a", "s"), saltedRequest("a", "z"), saltedRequest("b", "s")} {
				if w := serve(p, req); w.Code != 200 {
					t.Fatal(w.Code, w.Body.String())
				}
			}
			got := a()
			if len(got) != 4 {
				t.Fatal(len(got))
			}
			first := saltOf(t, got[0])
			if first != saltOf(t, got[1]) || (first == saltOf(t, got[2])) != (mode != "session") || (first == saltOf(t, got[3])) != (mode == "tenant" || mode == "shared") {
				t.Fatal("incorrect sharing boundary")
			}
		})
	}
}

func TestKVIsolationRetry(t *testing.T) {
	primary, seen := replyingBackend(t, 500, "application/json", `{"error":"unavailable"}`)
	var cfg *config.Config
	edit := isolated(t, "tenant")
	p, _, backup := kvFixture(t, func(c *config.Config) {
		edit(c)
		cfg = c
		c.KV.Enabled = false
		id := c.Isolation.Clients["bob"]
		id.Tenant = "other"
		c.Isolation.Clients["bob"] = id
	})
	a, _ := p.router.GetBackend("a")
	a.URL, _ = url.Parse(primary.URL)
	fc := NewFailoverController(FailoverConfig{Enabled: true, MaxRetries: 3, FallbackOrder: []string{"a", "b"}})
	for i, name := range []string{"a", "b"} {
		fc.RegisterBackend(name, cfg.Backends[name].URL, "openai", i)
	}
	p.SetFailoverController(fc)
	for _, client := range []string{"a", "b"} {
		req := saltedRequest(client, "s")
		req.Header.Set("X-Backend", "a")
		raw := `{"model":"x","cache_salt":"spoof","Cache_Salt":"spoof","messages":[{"role":"user","content":"hello"}]}`
		req.Body = io.NopCloser(strings.NewReader(raw))
		req.ContentLength = int64(len(raw))
		w := serve(p, req)
		if w.Header().Get("X-Elida-Serving-Backend") != "" {
			t.Fatal("fallback confirmed the wrong replica")
		}
		if w.Code != 200 {
			t.Fatalf("failed retry: %d %s", w.Code, w.Body.String())
		}
	}
	if len(seen()) != 2 || len(backup()) != 2 {
		t.Fatalf("attempt counts %d %d", len(seen()), len(backup()))
	}
	for i, attempt := range seen() {
		if strings.Contains(attempt.body, "spoof") || strings.Contains(backup()[i].body, "spoof") || saltOf(t, attempt) != saltOf(t, backup()[i]) {
			t.Fatal("salt changed on retry or client override leaked")
		}
	}
	if saltOf(t, seen()[0]) == saltOf(t, seen()[1]) {
		t.Fatal("tenants shared a salt")
	}
}

func TestKVIsolationFailsClosed(t *testing.T) {
	p, a, b := kvFixture(t, isolated(t, "zone"))
	p.config.Proxy.Auth.APIKey = "shared"
	req := saltedRequest("a", "s")
	req.Header.Set("X-Elida-API-Key", "shared")
	if serve(p, req).Code != 403 {
		t.Fatal("unnamed identity allowed")
	}
	req = saltedRequest("a", "s")
	req.URL.Path = "/v1/responses"
	if serve(p, req).Code != 403 || len(a())+len(b()) != 0 {
		t.Fatal("unsupported endpoint reached backend")
	}
	cfg := p.config
	backend := cfg.Backends["b"]
	backend.CacheSaltVerified = false
	cfg.Backends["b"] = backend
	if cfg.ValidateKV() == nil {
		t.Fatal("unsupported backend allowed")
	}
	backend.CacheSaltVerified = true
	cfg.Backends["b"] = backend
	t.Setenv("TEST_KV_SECRET", "")
	if cfg.ValidateKV() == nil {
		t.Fatal("missing secret accepted")
	}
}

func TestKVRiskOnlyTightens(t *testing.T) {
	p, _, _ := kvFixture(t, isolated(t, "tenant"))
	p.config.Isolation.SessionRisk = 5
	p.policy = policy.NewEngine(policy.Config{})
	s := session.NewSession("alice:conversation", "a", "")
	current := func() cacheDomain {
		d, err := p.domain("alice", s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	original := current()
	p.policy.AddExternalRiskPoints(s.ID, 10, "test", nil)
	after := current()
	p.policy = policy.NewEngine(policy.Config{})
	if original.mode != "tenant" || after.mode != "session" || after.salt == original.salt || current() != after {
		t.Fatal("risk escalation failed to persist")
	}
}

func TestKVRejectsUnresolvedIdentity(t *testing.T) {
	p, _, _ := kvFixture(t, isolated(t, "tenant"))
	p.config.Proxy.Auth.Keys[0].Key = "${UNRESOLVED_CLIENT_KEY}"
	if p.config.ValidateKV() == nil {
		t.Fatal("unresolved credential accepted")
	}
}
