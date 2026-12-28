package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
)

func TestFallbackChecksEachDestinationOnce(t *testing.T) {
	fc := NewFailoverController(FailoverConfig{FallbackOrder: []string{"restricted", "restricted"}})
	fc.RegisterBackend("restricted", "", "openai", 1)
	fc.RegisterBackend("private", "", "openai", 2)
	calls := make(map[string]int)
	b, err := fc.pickFallback(nil, func(candidate *Backend) bool {
		calls[candidate.Name]++
		return candidate.Name == "private"
	})
	if err != nil || b.Name != "private" || calls["restricted"] != 1 || calls["private"] != 1 {
		t.Fatalf("fallback=%v err=%v checks=%v", b, err, calls)
	}
}

// seenRequest records what a fake backend received.
type seenRequest struct {
	path   string
	header http.Header
}

// recordingBackend answers every request with status/body and remembers what
// it was sent.
func recordingBackend(t *testing.T, status int, body string) (*httptest.Server, func() []seenRequest) {
	t.Helper()
	return recordingBackendWithType(t, status, "application/json", body)
}

// recordingBackendWithType is recordingBackend with a chosen Content-Type.
func recordingBackendWithType(t *testing.T, status int, contentType, body string) (*httptest.Server, func() []seenRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenRequest{path: r.URL.Path, header: r.Header.Clone()})
		mu.Unlock()
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenRequest(nil), seen...)
	}
}

type failoverBackend struct {
	name     string
	cfg      config.BackendConfig
	srv      *httptest.Server
	basePath string // appended to the httptest URL, e.g. "/inference/openai"
}

// newFailoverProxy wires a proxy whose router and failover controller know
// the given backends, tried in the order given.
func newFailoverProxy(t *testing.T, backends []failoverBackend) *Proxy {
	t.Helper()
	return newFailoverProxyWith(t, backends, nil)
}

// newFailoverProxyWith is newFailoverProxy with the failover settings
// adjusted by tune.
func newFailoverProxyWith(t *testing.T, backends []failoverBackend, tune func(*FailoverConfig)) *Proxy {
	t.Helper()
	cfgs := map[string]config.BackendConfig{}
	servers := map[string]*httptest.Server{}
	order := []string{}
	for _, b := range backends {
		cfgs[b.name] = b.cfg
		servers[b.name] = b.srv
		order = append(order, b.name)
	}
	rt := newE2EFailoverRouter(t, cfgs, servers)
	for _, b := range backends {
		if b.basePath == "" {
			continue
		}
		rb, _ := rt.GetBackend(b.name)
		u, err := url.Parse(b.srv.URL + b.basePath)
		if err != nil {
			t.Fatal(err)
		}
		rb.URL = u
	}

	store := session.NewMemoryStore()
	cfg := &config.Config{
		Backend: backends[0].srv.URL,
		Session: config.SessionConfig{Timeout: 5 * time.Minute, Header: "X-Session-ID", GenerateIfMissing: true},
	}
	p, err := New(cfg, store, session.NewManager(store, 5*time.Minute), WithRouter(rt))
	if err != nil {
		t.Fatalf("failed to create proxy: %v", err)
	}
	fcCfg := FailoverConfig{Enabled: true, MaxRetries: 3, FallbackOrder: order}
	if tune != nil {
		tune(&fcCfg)
	}
	fc := NewFailoverController(fcCfg)
	for i, b := range backends {
		fc.RegisterBackend(b.name, b.srv.URL, b.cfg.Type, i)
	}
	p.SetFailoverController(fc)
	return p
}

// An Anthropic-format request must never be retried against a backend that
// speaks another API: the path, body and the client's Anthropic credential
// would all reach a provider that cannot use them.
func TestFailoverSkipsBackendsOfAnotherType(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	openai, openaiSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)
	backup, backupSeen := recordingBackend(t, http.StatusOK, `{"type":"message","content":[]}`)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "openai", srv: openai, cfg: config.BackendConfig{URL: openai.URL, Type: "openai", Model: "gpt-x"}},
		{name: "backup", srv: backup, cfg: config.BackendConfig{URL: backup.URL, Type: "anthropic", Model: "claude-backup"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-test","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "client-anthropic-key")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	if got := openaiSeen(); len(got) != 0 {
		t.Errorf("openai-type backend received %d request(s) for an Anthropic request; first: path=%s x-api-key=%q",
			len(got), got[0].path, got[0].header.Get("x-api-key"))
	}
	if got := backupSeen(); len(got) != 1 {
		t.Fatalf("anthropic backup received %d requests, want 1", len(got))
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 from the anthropic backup (body=%s)", w.Code, w.Body.String())
	}
}

// When every remaining fallback speaks another API, failover is exhausted
// rather than sending the request somewhere it cannot work.
func TestFailoverExhaustsWhenOnlyOtherTypesRemain(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	openai, openaiSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "openai", srv: openai, cfg: config.BackendConfig{URL: openai.URL, Type: "openai", Model: "gpt-x"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-test","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", "client-anthropic-key")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	if got := openaiSeen(); len(got) != 0 {
		t.Errorf("openai-type backend received %d request(s); want none", len(got))
	}
	if w.Code == http.StatusOK {
		t.Errorf("status = 200, want a failover error (body=%s)", w.Body.String())
	}
}

// A fallback configured with a base path (e.g. https://opencode.ai/inference/openai)
// must receive the request under that path, as normal forwarding does.
func TestFailoverKeepsTheFallbacksBasePath(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	fallback, fallbackSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, basePath: "/inference/openai", cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	got := fallbackSeen()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d)", len(got), w.Code)
	}
	if want := "/inference/openai/v1/chat/completions"; got[0].path != want {
		t.Errorf("fallback path = %q, want %q", got[0].path, want)
	}
}

// A fallback with its own api_key must be called with that key, exactly as
// it would be when it is the first backend tried.
func TestFailoverUsesTheFallbacksOwnAPIKey(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	fallback, fallbackSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	got := fallbackSeen()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d)", len(got), w.Code)
	}
	if auth := got[0].header.Get("Authorization"); auth != "Bearer fallback-key" {
		t.Errorf("fallback Authorization = %q, want %q", auth, "Bearer fallback-key")
	}
}

// The primary's own base path must not leak into the fallback's URL.
func TestFailoverDropsThePrimarysBasePath(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	fallback, fallbackSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, basePath: "/primary-base", cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, basePath: "/fallback-base", cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	got := fallbackSeen()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d)", len(got), w.Code)
	}
	if want := "/fallback-base/v1/chat/completions"; got[0].path != want {
		t.Errorf("fallback path = %q, want %q", got[0].path, want)
	}
}

// The API key ELIDA injected for the primary belongs to the primary. A
// fallback without its own key gets the client's credential, as it would if
// it were the first backend tried, never the primary's.
func TestFailoverDoesNotSendThePrimarysAPIKeyToTheFallback(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	fallback, fallbackSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}, APIKey: "primary-key"}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	got := fallbackSeen()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d)", len(got), w.Code)
	}
	if auth := got[0].header.Get("Authorization"); auth != "Bearer client-key" {
		t.Errorf("fallback Authorization = %q, want the client's %q", auth, "Bearer client-key")
	}
}

// Backends that are skipped were never tried, so they must not use up the
// retry budget: a compatible backup listed after several incompatible
// backends is still reached.
func TestSkippedBackendsDoNotUseUpTheRetryBudget(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	backup, backupSeen := recordingBackend(t, http.StatusOK, `{"type":"message","content":[]}`)

	backends := []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
	}
	var otherSeen []func() []seenRequest
	for _, name := range []string{"openai-1", "openai-2", "openai-3", "openai-4"} {
		srv, seen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)
		otherSeen = append(otherSeen, seen)
		backends = append(backends, failoverBackend{name: name, srv: srv, cfg: config.BackendConfig{URL: srv.URL, Type: "openai", Model: "gpt-x"}})
	}
	backends = append(backends, failoverBackend{name: "backup", srv: backup, cfg: config.BackendConfig{URL: backup.URL, Type: "anthropic", Model: "claude-backup"}})
	p := newFailoverProxy(t, backends)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-test","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	for i, seen := range otherSeen {
		if n := len(seen()); n != 0 {
			t.Errorf("openai-%d received %d request(s); want none", i+1, n)
		}
	}
	if n := len(backupSeen()); n != 1 {
		t.Fatalf("anthropic backup received %d requests, want 1 (status=%d body=%s)", n, w.Code, w.Body.String())
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}
