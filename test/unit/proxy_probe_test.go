package unit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/proxy"
	"elida/internal/session"
)

func newProbeProxy(t *testing.T, authKey string) (http.Handler, *session.Manager, *[]string) {
	t.Helper()
	var seen []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("upstream body"))
		}
	}))
	t.Cleanup(backend.Close)
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 5*time.Minute)
	cfg := &config.Config{
		Backend: backend.URL,
		Session: config.SessionConfig{Header: "X-Session-ID", GenerateIfMissing: true, Timeout: 5 * time.Minute},
	}
	if authKey != "" {
		cfg.Proxy.Auth.Enabled = true
		cfg.Proxy.Auth.APIKey = authKey
	}
	p, err := proxy.New(cfg, store, manager)
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	return p, manager, &seen
}

// Claude Code sends HEAD /api/hello as a connectivity check before each run.
// Each one created a zero-byte session that crowded the dashboard. A HEAD
// request carries and returns no content: it is forwarded without a session.
func TestHeadProbesAreForwardedWithoutASession(t *testing.T) {
	h, manager, seen := newProbeProxy(t, "")
	for _, sid := range []string{"", "probe-sid"} {
		req := httptest.NewRequest(http.MethodHead, "/api/hello", nil)
		if sid != "" {
			req.Header.Set("X-Session-ID", sid)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("X-Upstream") != "yes" {
			t.Errorf("HEAD (session %q): status %d, upstream header %q; want the backend's 200", sid, w.Code, w.Header().Get("X-Upstream"))
		}
	}
	if len(*seen) != 2 || (*seen)[0] != "HEAD /api/hello" {
		t.Errorf("backend saw %v, want two HEAD /api/hello", *seen)
	}
	if n := len(manager.ListAll()); n != 0 {
		t.Errorf("%d sessions after two HEAD probes, want 0", n)
	}
}

// Proxy authentication still applies to a HEAD request.
func TestHeadProbesStillRequireProxyAuth(t *testing.T) {
	h, _, seen := newProbeProxy(t, "proxy-key")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/api/hello", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated HEAD: status %d, want 401", w.Code)
	}
	if len(*seen) != 0 {
		t.Errorf("backend saw %v, want nothing", *seen)
	}
}

// Clients list models before a run (OpenCode's LM Studio provider asks
// GET /api/v1/models every time). A model listing carries no conversation,
// so it is forwarded, body and all, without a session.
func TestModelListRequestsAreForwardedWithoutASession(t *testing.T) {
	h, manager, seen := newProbeProxy(t, "")
	for _, path := range []string{"/api/v1/models", "/v1/models", "/v1/models/gpt-x"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || w.Header().Get("X-Upstream") != "yes" || w.Body.String() != "upstream body" {
			t.Errorf("GET %s: status %d, body %q; want the backend's reply", path, w.Code, w.Body.String())
		}
	}
	if len(*seen) != 3 {
		t.Errorf("backend saw %v, want three model requests", *seen)
	}
	if n := len(manager.ListAll()); n != 0 {
		t.Errorf("%d sessions after model listings, want 0", n)
	}
}

// Only listings are sessionless: other GETs, and POSTs to a models path,
// still belong to a session.
func TestOtherRequestsStillCreateSessions(t *testing.T) {
	h, manager, _ := newProbeProxy(t, "")
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/files", nil),
		httptest.NewRequest(http.MethodPost, "/v1/models", strings.NewReader(`{}`)),
		httptest.NewRequest(http.MethodGet, "/v1/models/a/b", nil),
	} {
		r.Header.Set("X-Session-ID", "s-"+r.Method+strings.ReplaceAll(r.URL.Path, "/", "-"))
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if n := len(manager.ListAll()); n != 3 {
		t.Errorf("%d sessions, want 3", n)
	}
}
