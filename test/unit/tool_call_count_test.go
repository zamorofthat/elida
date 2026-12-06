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

// toolCountProxy is a proxy in front of a backend that answers every request
// with respBody, and the manager that holds its sessions.
func toolCountProxy(t *testing.T, respBody string) (http.Handler, *session.Manager) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(backend.Close)
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 5*time.Minute)
	cfg := &config.Config{
		Backend: backend.URL,
		Session: config.SessionConfig{Header: "X-Session-ID", GenerateIfMissing: true, Timeout: 5 * time.Minute},
	}
	p, err := proxy.New(cfg, store, manager)
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	return p, manager
}

func postAs(t *testing.T, h http.Handler, sid, path, body string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", sid)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func toolCallsOf(t *testing.T, m *session.Manager, sid string) int {
	t.Helper()
	sess, ok := m.Get(sid)
	if !ok {
		t.Fatalf("session %s not found", sid)
	}
	return sess.GetToolCalls()
}

// The tools a client offers the model are not calls. OpenCode offers twelve on
// every request, and each was counted as a call that never happened.
func TestToolDefinitionsAreNotCountedAsToolCalls(t *testing.T) {
	h, m := toolCountProxy(t, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
	postAs(t, h, "defs", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"edit"}},{"type":"function","function":{"name":"bash"}}]}`)
	if got := toolCallsOf(t, m, "defs"); got != 0 {
		t.Errorf("tool calls = %d after a request that only offered tools, want 0", got)
	}
}

// Every request re-sends the conversation, including earlier tool calls. A call
// is counted once, however many requests carry it.
func TestResentToolCallsAreCountedOnce(t *testing.T) {
	h, m := toolCountProxy(t, `{"content":[{"type":"text","text":"ok"}]}`)
	body := `{"model":"claude-x","messages":[{"role":"user","content":"list"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"}]}]}`
	postAs(t, h, "resent", "/v1/messages", body)
	postAs(t, h, "resent", "/v1/messages", body)
	if got := toolCallsOf(t, m, "resent"); got != 1 {
		t.Errorf("tool calls = %d after two requests carrying one call, want 1", got)
	}
}

// A call the model makes in a response is carried in the next request's
// history; it is still one call.
func TestToolCallFromResponseIsNotRecountedInTheNextRequest(t *testing.T) {
	h, m := toolCountProxy(t, `{"content":[{"type":"tool_use","id":"toolu_9","name":"Read","input":{"file_path":"a"}}]}`)
	postAs(t, h, "follow", "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"read a"}]}`)
	postAs(t, h, "follow", "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"read a"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Read","input":{"file_path":"a"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"x"}]}]}`)
	// The second response repeats toolu_9 too, which is also the same call.
	if got := toolCallsOf(t, m, "follow"); got != 1 {
		t.Errorf("tool calls = %d for one call seen in a response and the next request, want 1", got)
	}
}
