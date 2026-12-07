package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

const anthropicUsageStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":12,"cache_creation_input_tokens":100,"cache_read_input_tokens":3000,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"the usage is fine"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":57}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

const openAIUsageStream = `data: {"choices":[{"delta":{"content":"hi"}}],"usage":null}` + "\n\n" +
	`data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":9,"total_tokens":49}}` + "\n\n" +
	"data: [DONE]\n\n"

func collect(chunks ...string) *TokenUsage {
	var c streamUsage
	for _, ch := range chunks {
		c.Write([]byte(ch))
	}
	return c.Usage()
}

func wantUsage(t *testing.T, got *TokenUsage, in, out int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("no usage found, want %d in / %d out", in, out)
	}
	if got.PromptTokens != in || got.CompletionTokens != out {
		t.Errorf("usage = %d in / %d out, want %d / %d", got.PromptTokens, got.CompletionTokens, in, out)
	}
}

// An Anthropic stream reports input tokens when the message starts and the
// running output total as it ends. Cached prompt tokens are prompt tokens.
func TestStreamUsageAnthropic(t *testing.T) {
	wantUsage(t, collect(anthropicUsageStream), 3112, 57)
}

func TestStreamUsageOpenAIFinalChunk(t *testing.T) {
	wantUsage(t, collect(openAIUsageStream), 40, 9)
}

func TestStreamUsageOpenAIResponsesAPI(t *testing.T) {
	wantUsage(t, collect(`data: {"type":"response.completed","response":{"usage":{"input_tokens":21,"output_tokens":8}}}`+"\n\n"), 21, 8)
}

func TestStreamUsageOllamaFinalLine(t *testing.T) {
	wantUsage(t, collect(`{"message":{"content":"hi"},"done":false}`+"\n"+
		`{"done":true,"prompt_eval_count":30,"eval_count":6}`+"\n"), 30, 6)
}

// Network reads cut events anywhere, including inside a number.
func TestStreamUsageSurvivesSplitReads(t *testing.T) {
	for cut := 1; cut < len(anthropicUsageStream); cut += 7 {
		got := collect(anthropicUsageStream[:cut], anthropicUsageStream[cut:])
		if got == nil || got.PromptTokens != 3112 || got.CompletionTokens != 57 {
			t.Fatalf("cut at %d: got %+v, want 3112 in / 57 out", cut, got)
		}
	}
}

// A final event with no trailing newline still counts.
func TestStreamUsageCountsAnUnterminatedLastLine(t *testing.T) {
	wantUsage(t, collect(`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`), 5, 2)
}

// Reply text that merely mentions usage must not be read as a count.
func TestStreamUsageIgnoresStreamsWithoutUsage(t *testing.T) {
	if got := collect(`data: {"choices":[{"delta":{"content":"\"usage\": {\"prompt_tokens\": 999}"}}]}` + "\n\n"); got != nil {
		t.Errorf("usage = %+v, want none", got)
	}
}

// The part of the prompt served from the provider's cache is reported apart
// from the total, so the two can be told apart. Anthropic names it
// cache_read_input_tokens; the OpenAI APIs put it in the usage details.
func TestUsageReportsCachedPromptTokens(t *testing.T) {
	cases := map[string]*TokenUsage{
		"anthropic stream": collect(anthropicUsageStream),
		"openai stream":    collect(`data: {"choices":[],"usage":{"prompt_tokens":3112,"completion_tokens":9,"total_tokens":3121,"prompt_tokens_details":{"cached_tokens":3000}}}` + "\n\n"),
		"responses stream": collect(`data: {"type":"response.completed","response":{"usage":{"input_tokens":3112,"output_tokens":8,"input_tokens_details":{"cached_tokens":3000}}}}` + "\n\n"),
		"anthropic body":   ExtractTokenUsage([]byte(`{"type":"message","usage":{"input_tokens":12,"cache_creation_input_tokens":100,"cache_read_input_tokens":3000,"output_tokens":57}}`)),
		"openai body":      ExtractTokenUsage([]byte(`{"choices":[],"usage":{"prompt_tokens":3112,"completion_tokens":9,"total_tokens":3121,"prompt_tokens_details":{"cached_tokens":3000}}}`)),
	}
	for name, got := range cases {
		if got == nil || got.PromptTokens != 3112 || got.CachedTokens != 3000 {
			t.Errorf("%s: usage = %+v, want 3112 prompt tokens of which 3000 cached", name, got)
		}
	}
	if got := collect(openAIUsageStream); got == nil || got.CachedTokens != 0 {
		t.Errorf("a reply that reports no cached tokens: usage = %+v, want 0 cached", got)
	}
}

// A non-streaming Anthropic reply counts cached prompt tokens the same way.
func TestExtractTokenUsageCountsAnthropicCachedPromptTokens(t *testing.T) {
	wantUsage(t, ExtractTokenUsage([]byte(`{"type":"message","usage":{"input_tokens":12,"cache_creation_input_tokens":100,"cache_read_input_tokens":3000,"output_tokens":57}}`)), 3112, 57)
}

func streamedSessionTokens(t *testing.T, p *Proxy, path, body string) (in, out int64) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	all := p.manager.ListAll()
	if len(all) != 1 {
		t.Fatalf("got %d sessions, want 1", len(all))
	}
	in, out = all[0].GetTokens()
	if snap := all[0].Snapshot(); snap.TokensCached > in {
		t.Errorf("cached tokens %d exceed prompt tokens %d", snap.TokensCached, in)
	}
	return in, out
}

func TestStreamedReplyAddsItsCachedTokensToTheSession(t *testing.T) {
	backend, _ := recordingBackendWithType(t, http.StatusOK, "text/event-stream", anthropicUsageStream)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "anthropic", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "anthropic", Default: true}},
	})
	streamedSessionTokens(t, p, "/v1/messages", `{"model":"claude-x","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if got := p.manager.ListAll()[0].Snapshot().TokensCached; got != 3000 {
		t.Errorf("session cached tokens = %d, want 3000", got)
	}
}

// Agents always stream, so a session's token counts must come from streams.
func TestStreamedReplyAddsItsTokensToTheSession(t *testing.T) {
	backend, _ := recordingBackendWithType(t, http.StatusOK, "text/event-stream", anthropicUsageStream)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "anthropic", srv: backend, cfg: config.BackendConfig{URL: backend.URL, Type: "anthropic", Default: true}},
	})
	in, out := streamedSessionTokens(t, p, "/v1/messages", `{"model":"claude-x","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if in != 3112 || out != 57 {
		t.Errorf("session tokens = %d / %d, want 3112 / 57", in, out)
	}
}

// With a blocking response rule the proxy scans the stream itself, chunk by
// chunk or fully buffered. Both must count tokens too.
func TestStreamedReplyAddsItsTokensInEveryScanMode(t *testing.T) {
	for _, mode := range []string{"chunked", "buffered"} {
		t.Run(mode, func(t *testing.T) {
			backend, _ := recordingBackendWithType(t, http.StatusOK, "text/event-stream", openAIUsageStream)
			store := session.NewMemoryStore()
			cfg := &config.Config{
				Backend: backend.URL,
				Session: config.SessionConfig{Timeout: 5 * time.Minute, Header: "X-Session-ID", GenerateIfMissing: true},
			}
			cfg.Policy.Streaming.Mode = mode
			engine := policy.NewEngine(policy.Config{Enabled: true, Rules: []policy.Rule{{
				Name: "block_marker", Type: "content_match", Target: "response",
				Patterns: []string{"NEVER_PRESENT_MARKER"}, Severity: "critical", Action: "block",
			}}})
			if !engine.HasBlockingResponseRules() {
				t.Fatal("test rule is not a blocking response rule")
			}
			p, err := New(cfg, store, session.NewManager(store, 5*time.Minute), WithPolicyEngine(engine))
			if err != nil {
				t.Fatal(err)
			}
			in, out := streamedSessionTokens(t, p, "/v1/chat/completions", `{"model":"gemma","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if in != 40 || out != 9 {
				t.Errorf("session tokens = %d / %d, want 40 / 9", in, out)
			}
		})
	}
}
