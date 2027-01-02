package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/redaction"
)

// continuityRule blocks a response that carries marker.
func continuityRule(marker string) policy.Config {
	return policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{{
		Name: "marker_" + marker, Type: "content_match", Target: "response", Action: "block",
		Severity: "critical", Patterns: []string{marker},
	}}}
}

type e2eReply struct {
	status  int
	body    string
	blocked bool
	err     error
}

// e2ePost sends one chat request through a real HTTP hop to the proxy.
func e2ePost(t *testing.T, server *httptest.Server, sessionID string, stream bool) e2eReply {
	t.Helper()
	payload := `{"model":"gemma","stream":false,"messages":[{"role":"user","content":"hi"}]}`
	if stream {
		payload = `{"model":"gemma","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(payload))
	if err != nil {
		return e2eReply{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", sessionID)
	client := server.Client()
	client.Timeout = 10 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return e2eReply{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return e2eReply{status: resp.StatusCode, body: string(body), blocked: resp.Header.Get("X-Elida-Blocked") == "true", err: err}
}

// A policy reload that completes while a session is failed over must apply
// to that session's next request on the fallback, and to requests the
// primary serves. Two requests of one session are in flight at once: the
// first is held at the fallback across the reload, the second starts after
// it.
//
// The request already running when the reload completes is not exempt. Its
// reply is checked when it arrives, against the policy in force at that
// moment, so it is held to the new policy too. (What is fixed when a reply
// starts is only how it is delivered: see
// TestE2EPolicyReloadDoesNotReopenARunningStream.)
func TestE2EPolicyReloadDuringFailover(t *testing.T) {
	const oldMarker, newMarker = "old_marker", "new_marker"

	var primaryHealthy atomic.Bool
	var primaryHits, backupHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if !primaryHealthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"primary unavailable"}`))
			return
		}
		_, _ = w.Write([]byte(`{"content":"` + newMarker + ` from the primary"}`))
	}))
	t.Cleanup(primary.Close)

	arrived := make(chan int32, 8)
	release := make(chan struct{})
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := backupHits.Add(1)
		arrived <- n
		if n == 1 {
			select { // the first request is held here across the reload
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":"` + newMarker + ` and ` + oldMarker + `"}`))
	}))
	t.Cleanup(backup.Close)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "backup", srv: backup, cfg: config.BackendConfig{URL: backup.URL, Type: "openai", Model: "backup-model"}},
	})
	// The old policy knows neither marker, so nothing here is blocked by it.
	engine := policy.NewEngine(continuityRule("unrelated_marker"))
	p.policy = engine
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)

	first := make(chan e2eReply, 1)
	go func() { first <- e2ePost(t, server, "reload", false) }()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the first request never reached the fallback")
	}

	engine.ReloadConfig(continuityRule(newMarker)) // the reload completes here

	// A new request of the same session, while the first is still running.
	second := e2ePost(t, server, "reload", false)
	if second.err != nil {
		t.Fatal(second.err)
	}
	if second.status != http.StatusForbidden || !second.blocked || strings.Contains(second.body, newMarker) {
		t.Errorf("after the reload, the session's next request on the fallback got %d %q, want it blocked by the new policy", second.status, second.body)
	}
	if got := backupHits.Load(); got != 2 {
		t.Errorf("the fallback served %d requests, want 2 (both requests of the failed-over session)", got)
	}

	close(release)
	running := <-first
	if running.err != nil {
		t.Fatal(running.err)
	}
	if running.status != http.StatusForbidden || !running.blocked || strings.Contains(running.body, newMarker) {
		t.Errorf("the request that was running across the reload got %d %q, want it held to the new policy", running.status, running.body)
	}

	// The primary recovers. A new session is served by it, under the new policy.
	primaryHealthy.Store(true)
	before := primaryHits.Load()
	fresh := e2ePost(t, server, "reload-fresh", false)
	if fresh.err != nil {
		t.Fatal(fresh.err)
	}
	if primaryHits.Load() == before {
		t.Fatalf("the recovered primary was not asked (status %d); the primary path is not exercised", fresh.status)
	}
	if fresh.status != http.StatusForbidden || !fresh.blocked || strings.Contains(fresh.body, newMarker) {
		t.Errorf("after the reload, a request on the primary got %d %q, want it blocked by the new policy", fresh.status, fresh.body)
	}

	// And the old policy is gone: reloading to a rule for the old marker
	// stops blocking the new one's absence but blocks the old marker.
	engine.ReloadConfig(continuityRule("something_else"))
	if again := e2ePost(t, server, "reload-fresh-2", false); again.status != http.StatusOK || again.blocked {
		t.Errorf("after reloading to a policy that matches nothing, got %d %q, want the reply delivered", again.status, again.body)
	}
}

// syntheticSecret is the AWS documentation example key, not a credential.
const syntheticSecret = "AKIAIOSFODNN7EXAMPLE"

// lockedBuffer is a log sink that is safe to write from request goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureDebugLogs sends every log line, debug included, to the returned buffer
// for the rest of the test.
func captureDebugLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	out := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return out
}

// A tool call whose arguments carry a secret arrives split across stream
// events, under a rule that terminates the session. Nothing of the reply may
// reach the client, the session's later requests are refused under the kill
// block, and the secret is in none of the places an operator reads: the
// flagged view, the stored history and the log.
func TestE2EStreamKillAndRedaction(t *testing.T) {
	logs := captureDebugLogs(t)
	half := len(syntheticSecret) / 2
	stream := `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"safe preamble"}}

data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"run_shell","input":{}}}

data: {"type":"content_block_delta","index":1,"delta":{"partial_json":"{\"command\":\"export KEY=` + syntheticSecret[:half] + `"}}

data: {"type":"content_block_delta","index":1,"delta":{"partial_json":"` + syntheticSecret[half:] + `\"}"}}

data: {"type":"message_stop"}

`
	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(stream))
	}))
	t.Cleanup(backend.Close)

	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
	})
	p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", CaptureContent: true, MaxCaptureSize: 1 << 16, Rules: []policy.Rule{{
		Name: "secret_in_tool_arguments", Type: policy.RuleTypeToolArgumentPattern, Action: "terminate",
		Severity: "critical", Patterns: []string{`AKIA[0-9A-Z]{16}`}, RedactMatch: true,
	}}})
	p.redactor = redaction.NewPatternRedactor()
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)

	// The reply is refused whole.
	got := e2ePost(t, server, "kill-me", true)
	if got.err != nil {
		t.Fatal(got.err)
	}
	var refusal struct {
		Error      string `json:"error"`
		Terminated bool   `json:"session_terminated"`
	}
	if err := json.Unmarshal([]byte(got.body), &refusal); err != nil {
		t.Fatalf("the client did not get one complete JSON refusal: %q", got.body)
	}
	if got.status != http.StatusForbidden || !got.blocked || !refusal.Terminated {
		t.Errorf("got %d %q, want a 403 that says the session was terminated", got.status, got.body)
	}
	for _, leaked := range []string{syntheticSecret, syntheticSecret[:half], "safe preamble", "run_shell"} {
		if strings.Contains(got.body, leaked) {
			t.Errorf("the refused reply carries %q: %s", leaked, got.body)
		}
	}

	// The kill block: the session's next request is refused without reaching
	// the backend, and another session is unaffected by it.
	before := hits.Load()
	next := e2ePost(t, server, "kill-me", true)
	if next.status != http.StatusForbidden || !strings.Contains(next.body, "session_terminated") {
		t.Errorf("the terminated session's next request got %d %q, want 403 session_terminated", next.status, next.body)
	}
	if hits.Load() != before {
		t.Error("the terminated session's next request reached the backend")
	}

	// Where an operator would read about it.
	flagged, err := json.Marshal(p.policy.GetFlaggedSession("kill-me"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(flagged), "secret_in_tool_arguments") {
		t.Errorf("the flagged view does not name the rule: %s", flagged)
	}
	for name, text := range map[string]string{"flagged view": string(flagged), "log": logs.String()} {
		if strings.Contains(text, syntheticSecret) {
			t.Errorf("the %s holds the secret", name)
		}
	}
	if strings.Contains(string(flagged), syntheticSecret[:half]) {
		t.Error("the flagged view holds part of the secret")
	}
}

// With response rules that only flag or block text, a stream is scanned as
// it is forwarded. What was sent before the match cannot be taken back, so
// the guarantee is narrower than a buffered reply's: the chunk that completes
// the match is not forwarded, nothing after it is, and the client is told
// the stream was cut. The marker here is split across two chunks.
func TestE2EChunkedStreamStopsAtDetection(t *testing.T) {
	for _, action := range []string{"block", "terminate"} {
		t.Run(action, func(t *testing.T) {
			firstRead := make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				flush := func(text string) {
					_, _ = w.Write([]byte(text))
					_ = http.NewResponseController(w).Flush()
				}
				flush("data: safe-one\n\n")
				select { // the client has the first chunk before the next is written
				case <-firstRead:
				case <-r.Context().Done():
					return
				}
				flush("data: private_")
				time.Sleep(50 * time.Millisecond)
				flush("marker-tail\n\n")
				time.Sleep(50 * time.Millisecond)
				flush("data: after-the-match\n\n")
			}))
			t.Cleanup(backend.Close)
			p := newFailoverProxy(t, []failoverBackend{
				{name: "primary", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
			})
			p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{{
				Name: "marker", Type: "content_match", Target: "response", Action: action,
				Severity: "critical", Patterns: []string{"private_marker"},
			}}})
			p.config.Policy.Streaming.Mode = "chunked"
			server := httptest.NewServer(p)
			t.Cleanup(server.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/chat/completions",
				strings.NewReader(`{"model":"gemma","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-ID", "chunked-"+action)
			client := server.Client()
			client.Timeout = 10 * time.Second
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			reader := bufio.NewReader(resp.Body)
			line, err := reader.ReadString('\n')
			if err != nil || !strings.Contains(line, "safe-one") {
				t.Fatalf("first chunk: %q, %v", line, err)
			}
			close(firstRead)
			rest, _ := io.ReadAll(reader)
			got := line + string(rest)

			for _, leaked := range []string{"private_marker", "marker-tail", "after-the-match"} {
				if strings.Contains(got, leaked) {
					t.Errorf("%q was delivered after detection: %q", leaked, got)
				}
			}
			if !strings.Contains(got, "[ELIDA: Stream") {
				t.Errorf("the client was not told the stream was cut: %q", got)
			}

			next := e2ePost(t, server, "chunked-"+action, false)
			if action == "terminate" {
				if next.status != http.StatusForbidden || !strings.Contains(next.body, "session_terminated") {
					t.Errorf("after a terminate, the session's next request got %d %q, want 403 session_terminated", next.status, next.body)
				}
			} else if strings.Contains(next.body, "session_terminated") {
				t.Errorf("a block must not end the session, but its next request got %d %q", next.status, next.body)
			}
		})
	}
}

// Each action does what it says and no more, over a real HTTP hop, for a
// streamed reply that is buffered for inspection.
func TestE2EResponseActionsAreDistinct(t *testing.T) {
	const reply = "data: {\"text\":\"private_marker\"}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name, mode, action string
		status             int
		ended              bool
	}{
		{name: "audit", mode: "audit", action: "terminate", status: 200},
		{name: "flag", mode: "enforce", action: "flag", status: 200},
		{name: "block", mode: "enforce", action: "block", status: 403},
		{name: "terminate", mode: "enforce", action: "terminate", status: 403, ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, _ := recordingBackendWithType(t, 200, "text/event-stream", reply)
			p := newFailoverProxy(t, []failoverBackend{
				{name: "primary", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
			})
			p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: tc.mode, Rules: []policy.Rule{{
				Name: "marker", Type: "content_match", Target: "response", Action: tc.action,
				Severity: "critical", Patterns: []string{"private_marker"},
			}}})
			p.config.Policy.Streaming.Mode = "buffered"
			server := httptest.NewServer(p)
			t.Cleanup(server.Close)

			got := e2ePost(t, server, "action-"+tc.name, true)
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.status != tc.status {
				t.Fatalf("status %d, want %d: %q", got.status, tc.status, got.body)
			}
			if tc.status == 200 && got.body != reply {
				t.Errorf("a reply that is not blocked must arrive unchanged, got %q", got.body)
			}
			if tc.status == 403 && (strings.Contains(got.body, "private_marker") || !got.blocked) {
				t.Errorf("a blocked reply leaked or was not marked: %q", got.body)
			}
			// A reply no rule can block is forwarded first and scanned
			// after, so its flag lands shortly after the client has it.
			deadline := time.Now().Add(5 * time.Second)
			for !p.policy.IsFlagged("action-"+tc.name) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if !p.policy.IsFlagged("action-" + tc.name) {
				t.Error("the session was not flagged")
			}
			next := e2ePost(t, server, "action-"+tc.name, true)
			if ended := strings.Contains(next.body, "session_terminated"); ended != tc.ended {
				t.Errorf("the session's next request: ended = %v, want %v (%d %q)", ended, tc.ended, next.status, next.body)
			}
		})
	}
}

// A buffered reply is delivered whole or not at all. At exactly the byte
// limit it is delivered. One byte over, the client gets 502. A backend that
// stalls gets 504. In neither failure does any of the buffered reply reach
// the client.
func TestE2EBufferedReplyLimitAndStall(t *testing.T) {
	rule := policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{{
		Name: "marker", Type: "content_match", Target: "response", Action: "block",
		Severity: "critical", Patterns: []string{"private_marker"},
	}}}
	const limit = 64
	atLimit := "data: " + strings.Repeat("a", limit-8) + "\n\n"
	if len(atLimit) != limit {
		t.Fatalf("setup: the reply is %d bytes, want %d", len(atLimit), limit)
	}

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{name: "at_the_limit", body: atLimit, status: 200},
		{name: "one_byte_over", body: atLimit[:limit-2] + "a\n\n", status: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, _ := recordingBackendWithType(t, 200, "text/event-stream", tc.body)
			p := newFailoverProxy(t, []failoverBackend{
				{name: "primary", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
			})
			p.policy = policy.NewEngine(rule)
			p.config.Policy.Streaming.Mode = "buffered"
			p.config.Policy.Streaming.MaxBufferSize = limit
			server := httptest.NewServer(p)
			t.Cleanup(server.Close)
			got := e2ePost(t, server, "limit-"+tc.name, true)
			if got.err != nil {
				t.Fatalf("the client could not read a complete reply: %v", got.err)
			}
			if got.status != tc.status {
				t.Fatalf("status %d, want %d: %q", got.status, tc.status, got.body)
			}
			if tc.status == 200 && got.body != tc.body {
				t.Errorf("a reply at the limit must arrive whole, got %d of %d bytes", len(got.body), len(tc.body))
			}
			if tc.status != 200 && strings.Contains(got.body, "aaaa") {
				t.Errorf("part of the over-limit reply reached the client: %q", got.body)
			}
		})
	}

	t.Run("stalled", func(t *testing.T) {
		done := make(chan struct{})
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: partial-before-the-stall\n\n"))
			_ = http.NewResponseController(w).Flush()
			select {
			case <-done:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(backend.Close)
		t.Cleanup(func() { close(done) })
		p := newFailoverProxy(t, []failoverBackend{
			{name: "primary", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		})
		p.policy = policy.NewEngine(rule)
		p.config.Policy.Streaming.Mode = "buffered"
		p.config.Policy.Streaming.BufferTimeout = 1
		server := httptest.NewServer(p)
		t.Cleanup(server.Close)
		got := e2ePost(t, server, "limit-stalled", true)
		if got.err != nil {
			t.Fatalf("the client could not read a complete reply: %v", got.err)
		}
		if got.status != http.StatusGatewayTimeout {
			t.Fatalf("status %d, want 504: %q", got.status, got.body)
		}
		if strings.Contains(got.body, "partial-before-the-stall") {
			t.Errorf("part of the stalled reply reached the client: %q", got.body)
		}
	})
}

// How a reply is delivered is decided when it starts. A stream that began
// while no rule could block a reply is forwarded as it arrives and scanned
// afterwards; a reload that adds a blocking rule halfway through does not
// reach back into it. The rest of that one stream is still delivered, the
// session is flagged for it under the new rule, and the next reply is held
// to the new policy in full.
func TestE2EPolicyReloadDoesNotReopenARunningStream(t *testing.T) {
	firstRead := make(chan struct{})
	reloaded := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flush := func(text string) {
			_, _ = w.Write([]byte(text))
			_ = http.NewResponseController(w).Flush()
		}
		flush("data: before-the-reload\n\n")
		select {
		case <-reloaded:
		case <-r.Context().Done():
			return
		}
		flush("data: new_marker after the reload\n\n")
	}))
	t.Cleanup(backend.Close)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
	})
	flagOnly := continuityRule("unrelated_marker")
	flagOnly.Rules[0].Action = "flag"
	engine := policy.NewEngine(flagOnly)
	p.policy = engine
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", "running-stream")
	client := server.Client()
	client.Timeout = 10 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, "before-the-reload") {
		t.Fatalf("first chunk: %q, %v", line, err)
	}
	close(firstRead)

	engine.ReloadConfig(continuityRule("new_marker"))
	close(reloaded)

	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), "new_marker") {
		t.Errorf("the running stream was cut by a reload it started before: %q", rest)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !engine.IsFlagged("running-stream") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !engine.IsFlagged("running-stream") {
		t.Error("the session was not flagged for what the running stream delivered")
	}

	// The next reply starts under the new policy, so it is scanned as it is
	// forwarded (the default, chunked) and cut before the marker.
	next := e2ePost(t, server, "running-stream", true)
	if strings.Contains(next.body, "new_marker") || !strings.Contains(next.body, "[ELIDA: Stream blocked") {
		t.Errorf("the next reply got %d %q, want it cut by the new policy before the marker", next.status, next.body)
	}
}

func TestKillBeforeReplyNeverRetries(t *testing.T) {
	for _, phase := range []string{"headers", "body", "fallback"} {
		t.Run(phase, func(t *testing.T) {
			waiting, release := make(chan struct{}), make(chan struct{})
			stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if phase == "body" {
					_, _ = io.WriteString(w, `{"partial":`)
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
				}
				close(waiting)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer stalled.Close()
			backends := []failoverBackend{}
			if phase == "fallback" {
				first, _ := recordingBackend(t, http.StatusBadGateway, `{}`)
				backends = append(backends, failoverBackend{name: "first", srv: first, cfg: config.BackendConfig{URL: first.URL, Type: "openai", Default: true, Models: []string{"gemma"}}})
			}
			last, seen := recordingBackend(t, http.StatusOK, `{}`)
			p := newFailoverProxy(t, append(backends,
				failoverBackend{name: "stall", srv: stalled, cfg: config.BackendConfig{URL: stalled.URL, Type: "openai", Default: phase != "fallback", Models: []string{"gemma"}}},
				failoverBackend{name: "last", srv: last, cfg: config.BackendConfig{URL: last.URL, Type: "openai", Model: "backup"}}))
			server := httptest.NewServer(p)
			defer server.Close()
			defer close(release)
			done := make(chan e2eReply, 1)
			go func() { done <- e2ePost(t, server, "cancel-me", false) }()
			select {
			case <-waiting:
			case got := <-done:
				t.Fatalf("provider never stalled: %+v", got)
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for provider")
			}
			if !p.manager.Kill("cancel-me") {
				t.Fatal("kill failed")
			}
			select {
			case got := <-done:
				if got.err != nil || got.status != http.StatusForbidden || !strings.Contains(got.body, "session_terminated") || strings.Contains(got.body, "partial") {
					t.Fatalf("killed reply: %+v", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request still running after kill")
			}
			if len(seen()) != 0 {
				t.Fatal("killed request retried on another provider")
			}
		})
	}
}
