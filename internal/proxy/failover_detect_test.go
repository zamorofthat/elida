package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
)

// hungBackend accepts requests and never answers them.
func hungBackend(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func firstByte(d time.Duration) func(*FailoverConfig) {
	return func(c *FailoverConfig) { c.FirstByteTimeout = d }
}

// A backend that accepts the connection and then says nothing is a failed
// backend: without a limit the agent waits on it for as long as it likes.
func TestHungStreamingBackendFailsOverAfterFirstByteTimeout(t *testing.T) {
	primary := hungBackend(t)
	fallback, fallbackSeen := recordingBackendWithType(t, http.StatusOK, "text/event-stream", fallbackStream)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	}, firstByte(50*time.Millisecond))

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, streamingChatRequest())
		done <- w
	}()

	select {
	case w := <-done:
		if n := len(fallbackSeen()); n != 1 {
			t.Fatalf("fallback received %d requests, want 1 (status=%d body=%s)", n, w.Code, w.Body.String())
		}
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hi from fallback") {
			t.Errorf("status=%d body=%s, want the fallback's stream", w.Code, w.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the request was still waiting on the hung backend after 3s")
	}
}

// Once a stream has started, the limit no longer applies: a long pause in
// the middle of a reply is not a failure.
func TestFirstByteTimeoutDoesNotCutAStreamThatHasStarted(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"second\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(primary.Close)
	fallback, fallbackSeen := recordingBackendWithType(t, http.StatusOK, "text/event-stream", fallbackStream)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	}, firstByte(50*time.Millisecond))

	w := httptest.NewRecorder()
	p.ServeHTTP(w, streamingChatRequest())

	if body := w.Body.String(); !strings.Contains(body, "first") || !strings.Contains(body, "second") || !strings.Contains(body, "[DONE]") {
		t.Errorf("body=%q, want the primary's whole stream", body)
	}
	if n := len(fallbackSeen()); n != 0 {
		t.Errorf("fallback received %d requests, want none", n)
	}
}

// A non-streaming reply sends its headers only when the whole answer is
// ready, so a slow one is a model thinking, not a hung backend.
func TestFirstByteTimeoutLeavesNonStreamingRequestsAlone(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"slow but fine"}}]}`)
	}))
	t.Cleanup(primary.Close)
	fallback, fallbackSeen := recordingBackend(t, http.StatusOK, `{"choices":[]}`)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	}, firstByte(50*time.Millisecond))

	if body := chat(t, p, "s1"); !strings.Contains(body, "slow but fine") {
		t.Errorf("body=%s, want the primary's reply", body)
	}
	if n := len(fallbackSeen()); n != 0 {
		t.Errorf("fallback received %d requests, want none", n)
	}
}

// rateLimited answers every request with a 429 asking to wait retryAfter.
func rateLimited(t *testing.T, retryAfter string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", retryAfter)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error"}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func retryAfterProxy(t *testing.T, retryAfter string, limit time.Duration, fallbackType string) (*Proxy, func() []seenRequest) {
	t.Helper()
	primary := rateLimited(t, retryAfter)
	fallback, fallbackSeen := recordingBackend(t, http.StatusOK, `{"choices":[{"message":{"content":"from fallback"}}]}`)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: fallbackType, Model: "fb-model"}},
	}, func(c *FailoverConfig) { c.MaxRetryAfter = limit })
	return p, fallbackSeen
}

func chatResponse(p *Proxy) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	return w
}

// Providers send Retry-After with their rate limits. A wait longer than the
// operator's limit means the backend is unavailable for this session's
// purposes, so the request moves to a fallback.
func TestRateLimitWithALongRetryAfterFailsOver(t *testing.T) {
	p, fallbackSeen := retryAfterProxy(t, "60", 10*time.Second, "openai")

	w := chatResponse(p)

	if n := len(fallbackSeen()); n != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d body=%s)", n, w.Code, w.Body.String())
	}
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "from fallback") {
		t.Errorf("status=%d body=%s, want the fallback's reply", w.Code, w.Body.String())
	}
}

// A short wait is the client's to honor: it gets the 429 and its Retry-After.
func TestRateLimitWithAShortRetryAfterIsLeftToTheClient(t *testing.T) {
	p, fallbackSeen := retryAfterProxy(t, "2", 10*time.Second, "openai")

	w := chatResponse(p)

	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "2" {
		t.Errorf("status=%d Retry-After=%q, want the primary's 429 with Retry-After 2", w.Code, w.Header().Get("Retry-After"))
	}
	if n := len(fallbackSeen()); n != 0 {
		t.Errorf("fallback received %d requests, want none", n)
	}
}

// With no limit set, a 429 that carries Retry-After is never a failure.
func TestRateLimitWithRetryAfterIsNotAFailureByDefault(t *testing.T) {
	p, fallbackSeen := retryAfterProxy(t, "3600", 0, "openai")

	w := chatResponse(p)

	if w.Code != http.StatusTooManyRequests {
		t.Errorf("status=%d, want the primary's 429", w.Code)
	}
	if n := len(fallbackSeen()); n != 0 {
		t.Errorf("fallback received %d requests, want none", n)
	}
}

// When nothing else can take a rate-limited request, the client gets the
// provider's own 429 and its Retry-After, so it waits as long as the
// provider asked instead of retrying on its own schedule.
func TestLongRetryAfterWithNoFallbackRelaysTheRateLimit(t *testing.T) {
	p, fallbackSeen := retryAfterProxy(t, "60", 10*time.Second, "anthropic")

	w := chatResponse(p)

	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Errorf("status=%d Retry-After=%q body=%s, want the primary's 429 with Retry-After 60", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "slow down") {
		t.Errorf("body=%s, want the primary's own error", w.Body.String())
	}
	if n := len(fallbackSeen()); n != 0 {
		t.Errorf("fallback of another API received %d requests, want none", n)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		header string
		want   time.Duration
		ok     bool
	}{
		{"30", 30 * time.Second, true},
		{" 5 ", 5 * time.Second, true},
		{"0", 0, true},
		{"1.5", 1500 * time.Millisecond, true},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second, true},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0, true},
		{"", 0, false},
		{"soon", 0, false},
		{"-4", 0, false},
	}
	for _, c := range cases {
		got, ok := parseRetryAfter(c.header, now)
		if got != c.want || ok != c.ok {
			t.Errorf("parseRetryAfter(%q) = %v, %v; want %v, %v", c.header, got, ok, c.want, c.ok)
		}
	}
}

// longChatRequest is a request whose body is about size bytes.
func longChatRequest(size int) *http.Request {
	body := `{"model":"gemma","messages":[{"role":"user","content":"` + strings.Repeat("word ", size/5) + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", "s1")
	return req
}

// A conversation larger than a fallback's context window would only come
// back from it as a 400, which the client then receives. The fallback is
// passed over and the next one that fits takes the request.
func TestFailoverSkipsAFallbackWhoseContextWindowIsTooSmall(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	small, smallSeen := recordingBackend(t, http.StatusOK, `{"choices":[{"message":{"content":"from small"}}]}`)
	large, largeSeen := recordingBackend(t, http.StatusOK, `{"choices":[{"message":{"content":"from large"}}]}`)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "small", srv: small, cfg: config.BackendConfig{URL: small.URL, Type: "openai", Model: "small-model", ContextWindow: 1000}},
		{name: "large", srv: large, cfg: config.BackendConfig{URL: large.URL, Type: "openai", Model: "large-model", ContextWindow: 200000}},
	})

	w := httptest.NewRecorder()
	p.ServeHTTP(w, longChatRequest(20000)) // about 5,000 tokens

	if n := len(smallSeen()); n != 0 {
		t.Errorf("the 1,000-token backend received %d requests, want none", n)
	}
	if n := len(largeSeen()); n != 1 || !strings.Contains(w.Body.String(), "from large") {
		t.Errorf("large backend received %d requests, status=%d body=%s; want its reply", n, w.Code, w.Body.String())
	}
}

// A request that fits is sent, and a backend with no context_window is
// treated as large enough.
func TestFailoverUsesAFallbackTheRequestFits(t *testing.T) {
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{}`)
	small, smallSeen := recordingBackend(t, http.StatusOK, `{"choices":[{"message":{"content":"from small"}}]}`)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "small", srv: small, cfg: config.BackendConfig{URL: small.URL, Type: "openai", Model: "small-model", ContextWindow: 1000}},
	})

	w := httptest.NewRecorder()
	p.ServeHTTP(w, longChatRequest(2000)) // about 500 tokens

	if n := len(smallSeen()); n != 1 || !strings.Contains(w.Body.String(), "from small") {
		t.Errorf("small backend received %d requests, status=%d body=%s; want its reply", n, w.Code, w.Body.String())
	}
}

// The size of a request is judged by what the provider last counted for
// this session, not only by its length: here the provider reported far more
// tokens per byte than the length-based guess assumes.
func TestContextWindowFitUsesTheSessionsOwnTokenCounts(t *testing.T) {
	primary := newSwitchBackend(t, "application/json",
		`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":4000,"completion_tokens":5,"total_tokens":4005}}`)
	small, smallSeen := recordingBackend(t, http.StatusOK, `{"choices":[{"message":{"content":"from small"}}]}`)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "small", srv: small, cfg: config.BackendConfig{URL: small.URL, Type: "openai", Model: "small-model", ContextWindow: 1000}},
	})

	// About 500 tokens by length, but the provider counted 4,000.
	w := httptest.NewRecorder()
	p.ServeHTTP(w, longChatRequest(2000))
	if w.Code != http.StatusOK {
		t.Fatalf("first request: status %d: %s", w.Code, w.Body.String())
	}

	primary.down.Store(true)
	w = httptest.NewRecorder()
	p.ServeHTTP(w, longChatRequest(2000))

	if n := len(smallSeen()); n != 0 {
		t.Errorf("the 1,000-token backend received %d requests for a 4,000-token conversation, want none", n)
	}
	if w.Code == http.StatusOK {
		t.Errorf("status=%d body=%s, want a failover error", w.Code, w.Body.String())
	}
}

// A pinned session that has outgrown its fallback goes back through normal
// routing for that request.
func TestPinIsIgnoredOnceTheSessionOutgrowsThePinnedBackend(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", `{"choices":[{"message":{"content":"from primary"}}]}`)
	small, smallSeen := recordingBackend(t, http.StatusOK, `{"choices":[{"message":{"content":"from small"}}]}`)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "small", srv: small, cfg: config.BackendConfig{URL: small.URL, Type: "openai", Model: "small-model", ContextWindow: 1000}},
	})
	primary.down.Store(true)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, longChatRequest(2000))
	if n := len(smallSeen()); n != 1 {
		t.Fatalf("small backend received %d requests, want the failed-over one", n)
	}
	primary.down.Store(false)

	w = httptest.NewRecorder()
	p.ServeHTTP(w, longChatRequest(20000))

	if n := len(smallSeen()); n != 1 {
		t.Errorf("small backend received %d requests, want no more after the session outgrew it", n)
	}
	if !strings.Contains(w.Body.String(), "from primary") {
		t.Errorf("status=%d body=%s, want the primary's reply", w.Code, w.Body.String())
	}
}

// exhausted sends one request in path's API to a primary of backendType
// that is down and has no fallback.
func exhausted(t *testing.T, backendType, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	primary, _ := recordingBackend(t, http.StatusInternalServerError, `{"error":"boom"}`)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: backendType, Default: true}},
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	return w
}

// When no backend can serve a request the client is told so in its own
// API's error shape, with a status its SDK retries, so the agent's own
// retry logic applies instead of the run failing on an unknown 502.
func TestFailoverExhaustedAnswersInTheClientsErrorFormat(t *testing.T) {
	const marker = "failover_exhausted"

	t.Run("anthropic", func(t *testing.T) {
		for _, stream := range []string{"false", "true"} {
			w := exhausted(t, "anthropic", "/v1/messages",
				`{"model":"claude-test","stream":`+stream+`,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
			var got struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("stream=%s: body is not JSON: %s", stream, w.Body.String())
			}
			if w.Code != 529 || got.Type != "error" || got.Error.Type != "overloaded_error" || !strings.Contains(got.Error.Message, marker) {
				t.Errorf("stream=%s: status=%d body=%s, want a 529 overloaded_error naming %s", stream, w.Code, w.Body.String(), marker)
			}
		}
	})

	t.Run("openai", func(t *testing.T) {
		w := exhausted(t, "openai", "/v1/chat/completions", `{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`)
		var got struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("body is not an OpenAI error object: %s", w.Body.String())
		}
		if w.Code != http.StatusServiceUnavailable || got.Error.Type != "server_error" || got.Error.Code != marker || got.Error.Message == "" {
			t.Errorf("status=%d body=%s, want a 503 server_error with code %s", w.Code, w.Body.String(), marker)
		}
	})

	t.Run("ollama", func(t *testing.T) {
		w := exhausted(t, "ollama", "/api/chat", `{"model":"llama3","messages":[{"role":"user","content":"hi"}]}`)
		var got struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("body is not an Ollama error: %s", w.Body.String())
		}
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(got.Error, marker) {
			t.Errorf("status=%d body=%s, want a 503 naming %s", w.Code, w.Body.String(), marker)
		}
	})
}
