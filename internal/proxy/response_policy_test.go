package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

func policyProxy(t *testing.T, fail bool, contentType, body string) *Proxy {
	t.Helper()
	status := 200
	if fail {
		status = 500
	}
	primary, _ := recordingBackendWithType(t, status, contentType, body)
	backup, _ := recordingBackendWithType(t, 200, contentType, body)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "backup", srv: backup, cfg: config.BackendConfig{URL: backup.URL, Type: "openai", Model: "backup-model"}},
	})
	p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{
		{Name: "marker", Type: "content_match", Target: "response", Action: "block", Severity: "critical", Patterns: []string{"private_marker"}},
		{Name: "tool", Type: "tool_blocked", Action: "block", Severity: "critical", Patterns: []string{"restricted_tool"}},
	}})
	return p
}

func TestResponsePolicyParity(t *testing.T) {
	for _, fail := range []bool{false, true} {
		p := policyProxy(t, fail, "application/json", `{"message":"private_marker"}`)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemma","messages":[]}`))
		req.Header.Set("Content-Type", "application/json")
		p.ServeHTTP(w, req)
		if w.Code != 403 || w.Header().Get("Content-Length") != "" || !strings.Contains(w.Body.String(), "response_blocked") {
			t.Errorf("failover=%v: %d %v %s", fail, w.Code, w.Header(), w.Body)
		}
	}
}

func TestResponsePolicyStreamTools(t *testing.T) {
	for _, body := range []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"restricted_"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"tool","arguments":"{}"}}]}}]}

data: [DONE]

`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"restricted_tool","input":{}}}

`,
	} {
		p := policyProxy(t, true, "text/event-stream", body)
		p.config.Policy.Streaming.Mode = "chunked"
		w := httptest.NewRecorder()
		p.ServeHTTP(w, streamingChatRequest())
		if w.Code != 403 || strings.Contains(w.Body.String(), "restricted_") {
			t.Errorf("got %d %s", w.Code, w.Body)
		}
	}
}

func TestResponsePolicyBufferLimit(t *testing.T) {
	p := policyProxy(t, false, "text/event-stream", fallbackStream)
	p.config.Policy.Streaming.Mode = "buffered"
	p.config.Policy.Streaming.MaxBufferSize = 8
	w := httptest.NewRecorder()
	p.ServeHTTP(w, streamingChatRequest())
	if w.Code != 502 || strings.Contains(w.Body.String(), "fallback") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

func TestResponsePolicyStalledBody(t *testing.T) {
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: partial\n\n"))
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(done)
	p := newFailoverProxy(t, []failoverBackend{{name: "primary", srv: server, cfg: config.BackendConfig{URL: server.URL, Type: "openai", Default: true}}})
	p.policy = policy.NewEngine(policy.Config{Enabled: true, Rules: []policy.Rule{{Name: "marker", Type: "content_match", Target: "response", Action: "block", Severity: "critical", Patterns: []string{"private_marker"}}}})
	p.config.Policy.Streaming.Mode = "buffered"
	p.config.Policy.Streaming.BufferTimeout = 1
	req := streamingChatRequest()
	ctx, cancel := context.WithTimeout(req.Context(), 4*time.Second)
	defer cancel()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req.WithContext(ctx))
	if w.Code != 504 || strings.Contains(w.Body.String(), "partial") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

func TestResponsePolicyAllowedAtLimit(t *testing.T) {
	p := policyProxy(t, true, "text/event-stream", fallbackStream)
	p.config.Policy.Streaming.MaxBufferSize = len(fallbackStream)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, streamingChatRequest())
	if w.Code != 200 || w.Body.String() != fallbackStream {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

func TestStreamToolArguments(t *testing.T) {
	body := `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"fetch","input":{}}}

data: {"type":"content_block_delta","index":0,"delta":{"partial_json":"{\"url\":"}}

data: {"type":"content_block_delta","index":0,"delta":{"partial_json":"\"example\"}"}}

`
	got := streamedToolCalls([]byte(body), true)
	if len(got) != 1 || got[0].Arguments != `{"url":"example"}` || got[0].ID != "a" {
		t.Fatalf("calls: %+v", got)
	}
}

func TestResponsePolicyFailoverMetricTarget(t *testing.T) {
	for _, stream := range []bool{false, true} {
		p := policyProxy(t, true, "application/json", `{"choices":[]}`)
		backend := p.router.GetDefaultBackend()
		target := requestTarget{backend: backend, routed: backend, model: "gemma"}
		req := streamingChatRequest()
		body := []byte(`{"model":"gemma","messages":[]}`)
		upstream := p.createBackendRequest(req, body, backend)
		w := httptest.NewRecorder()
		status, _ := p.handleBackend(w, upstream, req, session.NewSession("target", "primary", "local"), &target, stream)
		if status != 200 || target.backend.Name != "backup" || target.servingModel() != "backup-model" {
			t.Errorf("stream=%v status=%d backend=%s model=%s", stream, status, target.backend.Name, target.servingModel())
		}
	}
}

func TestResponsePolicyChunkedFlagTool(t *testing.T) {
	p := policyProxy(t, false, "text/event-stream", `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"review_tool","arguments":"{}"}}]}}]}

`)
	p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{
		{Name: "marker", Type: "content_match", Target: "response", Action: "block", Severity: "critical", Patterns: []string{"private_marker"}},
		{Name: "tool", Type: "tool_blocked", Action: "flag", Severity: "high", Patterns: []string{"review_tool"}},
	}})
	req := streamingChatRequest()
	req.Header.Set("X-Session-ID", "flag-tool")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != 200 || !p.policy.IsFlagged("flag-tool") {
		t.Errorf("expected a delivered but flagged reply, got %d", w.Code)
	}
}

// A transport can return buffered bytes after cancellation. Reproduce the
// interleaving directly, including a resume before Read returns.
type resumeDuringRead struct{ s *session.Session }

func (r resumeDuringRead) Read(b []byte) (int, error) {
	r.s.Kill()
	r.s.Resume()
	return copy(b, "late bytes"), io.EOF
}

func TestKillAndResumeDuringResponseRead(t *testing.T) {
	for _, mode := range []string{"standard", "buffered", "chunked", "direct"} {
		t.Run(mode, func(t *testing.T) {
			p := policyProxy(t, false, "text/event-stream", "")
			p.policy = policy.NewEngine(continuityRule("marker"))
			p.config.Policy.Streaming.Mode = mode
			if mode == "direct" {
				p.policy = nil
			}
			sess := session.NewSession("s", "primary", "client")
			kill := sess.KillChan()
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(resumeDuringRead{sess})}
			w := httptest.NewRecorder()
			backend := p.router.GetDefaultBackend()
			if mode == "standard" {
				p.writeStandard(w, resp, sess, &requestTarget{backend: backend}, kill)
			} else {
				p.writeStream(w, resp, sess, &requestTarget{backend: backend}, kill)
			}
			if kill == sess.KillChan() || !sess.IsActive() {
				t.Fatal("new session did not resume during read")
			}
			if mode == "standard" || mode == "buffered" {
				if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "session_terminated") || strings.Contains(w.Body.String(), "late bytes") {
					t.Fatalf("unexpected refusal: %d %s", w.Code, w.Body)
				}
			} else if w.Code != http.StatusOK || w.Body.Len() != 0 {
				t.Fatalf("bytes sent after kill: %d %s", w.Code, w.Body)
			}
		})
	}
}
