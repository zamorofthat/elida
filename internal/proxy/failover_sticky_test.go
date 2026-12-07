package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"elida/internal/config"
)

// switchBackend is a backend whose health the test flips between requests.
type switchBackend struct {
	srv    *httptest.Server
	down   atomic.Bool
	mu     sync.Mutex
	models []string // the model of each request received
	keys   []string // the Authorization header of each request received
}

func newSwitchBackend(t *testing.T, contentType, body string) *switchBackend {
	t.Helper()
	b := &switchBackend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)
		b.mu.Lock()
		b.models = append(b.models, req.Model)
		b.keys = append(b.keys, r.Header.Get("Authorization"))
		b.mu.Unlock()
		if b.down.Load() {
			http.Error(w, `{"error":"down"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *switchBackend) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.models...)
}

// stickyPair is a primary that serves "gemma" and a fallback that serves its
// own "fb-model" with its own key.
func stickyPair(t *testing.T) (p *Proxy, primary, fallback *switchBackend) {
	t.Helper()
	primary = newSwitchBackend(t, "application/json", `{"choices":[{"message":{"content":"from primary"}}]}`)
	fallback = newSwitchBackend(t, "application/json", `{"choices":[{"message":{"content":"from fallback"}}]}`)
	p = newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback.srv, cfg: config.BackendConfig{URL: fallback.srv.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
	})
	return p, primary, fallback
}

func chat(t *testing.T, p *Proxy, session string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("X-Session-ID", session)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// After a failover the session's later requests go straight to the fallback.
// Sending each one to the failed primary first costs every request a failed
// attempt and a retry.
func TestSessionStaysOnItsFallbackAfterFailover(t *testing.T) {
	p, primary, fallback := stickyPair(t)
	primary.down.Store(true)

	chat(t, p, "s1")
	body := chat(t, p, "s1")

	if got := len(primary.seen()); got != 1 {
		t.Errorf("primary received %d requests, want 1: the second request must not try it again", got)
	}
	if got := fallback.seen(); len(got) != 2 || got[1] != "fb-model" {
		t.Errorf("fallback received models %v, want two requests for its own model", got)
	}
	if fallback.keys[1] != "Bearer fallback-key" {
		t.Errorf("pinned request reached the fallback with Authorization %q, want the fallback's own key", fallback.keys[1])
	}
	if !strings.Contains(body, "from fallback") {
		t.Errorf("second reply = %s, want the fallback's", body)
	}
	sess, _ := p.manager.Get("s1")
	if got := sess.GetPinnedBackend(); got != "fallback" {
		t.Errorf("pinned backend = %q, want fallback", got)
	}
}

// The pin belongs to one session: another session is routed normally.
func TestAPinDoesNotAffectOtherSessions(t *testing.T) {
	p, primary, _ := stickyPair(t)
	primary.down.Store(true)
	chat(t, p, "s1")
	primary.down.Store(false)

	if body := chat(t, p, "s2"); !strings.Contains(body, "from primary") {
		t.Errorf("a new session's reply = %s, want the primary's", body)
	}
}

// If the pinned backend fails later, failover runs again from there and the
// pin moves. The primary failed once, earlier in the session; that blip must
// not exclude it for the rest of the session.
func TestPinMovesWhenThePinnedBackendFails(t *testing.T) {
	p, primary, fallback := stickyPair(t)
	primary.down.Store(true)
	chat(t, p, "s1") // primary fails, session pinned to fallback

	primary.down.Store(false)
	fallback.down.Store(true)
	if body := chat(t, p, "s1"); !strings.Contains(body, "from primary") {
		t.Fatalf("reply after the pinned backend failed = %s, want the primary's", body)
	}
	if got := primary.seen(); len(got) != 2 || got[1] != "gemma" {
		t.Errorf("primary received models %v, want the client's own model on the way back", got)
	}

	before := len(fallback.seen())
	chat(t, p, "s1")
	if got := len(fallback.seen()); got != before {
		t.Errorf("fallback received %d more requests after the pin moved, want 0", got-before)
	}
	sess, _ := p.manager.Get("s1")
	if got := sess.GetPinnedBackend(); got != "" {
		t.Errorf("pinned backend = %q, want none once the session is back on its routed backend", got)
	}
}

// An operator can send a pinned session back through normal routing.
func TestUnpinSendsTheNextRequestThroughNormalRouting(t *testing.T) {
	p, primary, _ := stickyPair(t)
	primary.down.Store(true)
	chat(t, p, "s1")
	primary.down.Store(false)

	if !p.manager.Unpin("s1") {
		t.Fatal("Unpin reported no pinned session")
	}
	if body := chat(t, p, "s1"); !strings.Contains(body, "from primary") {
		t.Errorf("reply after unpin = %s, want the primary's", body)
	}
	if p.manager.Unpin("s1") {
		t.Error("Unpin on a session that is not pinned reported true")
	}
}

// Agents stream: a pinned streaming request goes straight to the fallback too.
func TestPinnedStreamingRequestGoesToTheFallback(t *testing.T) {
	primary := newSwitchBackend(t, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"from primary\"}}]}\n\ndata: [DONE]\n\n")
	fallback := newSwitchBackend(t, "text/event-stream", fallbackStream)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback.srv, cfg: config.BackendConfig{URL: fallback.srv.URL, Type: "openai", Model: "fb-model"}},
	})
	primary.down.Store(true)
	for i := 0; i < 2; i++ {
		req := streamingChatRequest()
		req.Header.Set("X-Session-ID", "s1")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hi from fallback") {
			t.Fatalf("request %d: status %d body %s", i+1, w.Code, w.Body.String())
		}
	}
	if got := len(primary.seen()); got != 1 {
		t.Errorf("primary received %d requests, want 1", got)
	}
}

// A pin to a backend that can no longer serve the request (removed from the
// configuration, or with no compatible model) is ignored.
func TestAPinToAnUnusableBackendIsIgnored(t *testing.T) {
	p, _, _ := stickyPair(t)
	chat(t, p, "s1")
	sess, _ := p.manager.Get("s1")
	sess.SetPinnedBackend("gone")
	if body := chat(t, p, "s1"); !strings.Contains(body, "from primary") {
		t.Errorf("reply = %s, want the primary's", body)
	}
}
