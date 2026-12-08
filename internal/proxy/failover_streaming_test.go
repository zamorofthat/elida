package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"elida/internal/config"
)

const fallbackStream = "data: {\"choices\":[{\"delta\":{\"content\":\"hi from fallback\"}}]}\n\ndata: [DONE]\n\n"

func streamingChatRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// Agents (Claude Code, OpenCode) always stream. A streaming request whose
// backend fails before anything reached the client must fail over just like
// a non-streaming one, and the fallback's stream must reach the client.
func TestStreamingRequestFailsOverToTheFallback(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{"error":"boom"}`)
	fallback, fallbackSeen := recordingBackendWithType(t, http.StatusOK, "text/event-stream", fallbackStream)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, basePath: "/fb", cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
	})

	w := httptest.NewRecorder()
	p.ServeHTTP(w, streamingChatRequest())

	got := fallbackSeen()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d body=%s)", len(got), w.Code, w.Body.String())
	}
	if got[0].path != "/fb/v1/chat/completions" {
		t.Errorf("fallback path = %q, want /fb/v1/chat/completions", got[0].path)
	}
	if auth := got[0].header.Get("Authorization"); auth != "Bearer fallback-key" {
		t.Errorf("fallback Authorization = %q, want the fallback's key", auth)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if !strings.Contains(w.Body.String(), "hi from fallback") {
		t.Errorf("client did not receive the fallback's stream: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "boom") {
		t.Errorf("client received the failed primary's error: %s", w.Body.String())
	}
}

// A primary that cannot be reached at all fails over the same way.
func TestStreamingRequestFailsOverWhenThePrimaryIsUnreachable(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusOK, `{}`)
	fallback, fallbackSeen := recordingBackendWithType(t, http.StatusOK, "text/event-stream", fallbackStream)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	})
	primary.Close() // connection refused from here on

	w := httptest.NewRecorder()
	p.ServeHTTP(w, streamingChatRequest())

	if n := len(fallbackSeen()); n != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d body=%s)", n, w.Code, w.Body.String())
	}
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hi from fallback") {
		t.Errorf("status=%d body=%s, want the fallback's stream", w.Code, w.Body.String())
	}
}

// When no fallback can serve the stream, the client is told failover was
// exhausted, and a fallback of another API type is never contacted.
func TestStreamingFailoverExhaustsWhenOnlyOtherTypesRemain(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{"error":"boom"}`)
	openai, openaiSeen := recordingBackendWithType(t, http.StatusOK, "text/event-stream", fallbackStream)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "openai", srv: openai, cfg: config.BackendConfig{URL: openai.URL, Type: "openai", Model: "gpt-x"}},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-test","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", "client-anthropic-key")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)

	if n := len(openaiSeen()); n != 0 {
		t.Errorf("openai-type backend received %d request(s); want none", n)
	}
	if !strings.Contains(w.Body.String(), "failover_exhausted") {
		t.Errorf("status=%d body=%s, want a failover_exhausted error", w.Code, w.Body.String())
	}
}

// With failover off, a failing stream behaves exactly as before: the
// backend's own error reaches the client.
func TestStreamingErrorPassesThroughWhenFailoverIsOff(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{"error":"boom"}`)
	fallback, fallbackSeen := recordingBackendWithType(t, http.StatusOK, "text/event-stream", fallbackStream)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	})
	p.SetFailoverController(nil)

	w := httptest.NewRecorder()
	p.ServeHTTP(w, streamingChatRequest())

	if n := len(fallbackSeen()); n != 0 {
		t.Errorf("fallback received %d request(s) with failover off", n)
	}
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "boom") {
		t.Errorf("status=%d body=%s, want the primary's 500 passed through", w.Code, w.Body.String())
	}
}
