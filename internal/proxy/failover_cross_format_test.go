package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
)

type sentRequest struct {
	path, query string
	header      http.Header
	body        string
}

// replyingBackend records what it is sent and answers every request with
// the given status, content type and body.
func replyingBackend(t *testing.T, status int, contentType, body string) (*httptest.Server, func() []sentRequest) {
	t.Helper()
	var mu sync.Mutex
	var sent []sentRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, sentRequest{path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), body: string(raw)})
		mu.Unlock()
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Provider-Internal", "secret-routing-info")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []sentRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]sentRequest(nil), sent...)
	}
}

const (
	openAIReply = `{"id":"chatcmpl-fb1","object":"chat.completion","model":"fb-model","choices":[{"index":0,"message":{"role":"assistant","content":"from the fallback"},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":8,"total_tokens":128}}`

	openAIToolStreamReply = `data: {"id":"chatcmpl-fb2","choices":[{"index":0,"delta":{"role":"assistant","content":"Looking."}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-fb2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}}]}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-fb2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-fb2","choices":[],"usage":{"prompt_tokens":300,"completion_tokens":25,"total_tokens":325}}` + "\n\ndata: [DONE]\n\n"

	anthropicReply = `{"id":"msg_fb1","type":"message","role":"assistant","model":"claude-fb","content":[{"type":"text","text":"from the fallback"}],"stop_reason":"end_turn","usage":{"input_tokens":120,"output_tokens":8}}`
)

// claudeRequest is a Claude Code-shaped request: its own credential and
// provider headers, a system prompt, thinking, and a tool, in session s1.
func claudeRequest(stream bool) *http.Request {
	body := `{"model":"claude-test","max_tokens":64000,"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,
		"thinking":{"type":"enabled","budget_tokens":1000},"system":"Be brief.",
		"messages":[
			{"role":"user","content":"list the files"},
			{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"}]}],
		"tools":[{"name":"Bash","description":"Run a command","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "client-anthropic-key")
	req.Header.Set("Authorization", "Bearer client-oauth-token")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "claude-code-20250219")
	req.Header.Set("X-Stainless-Lang", "js")
	req.Header.Set("X-Session-ID", "s1")
	return req
}

func allowCrossFormat(names ...string) func(*FailoverConfig) {
	return func(c *FailoverConfig) { c.CrossFormat, c.CrossFormatAllow = true, names }
}

// crossPair is an Anthropic primary and an OpenAI-format fallback approved
// for cross-format failover.
func crossPair(t *testing.T, fallbackStatus int, fallbackType, fallbackBody string, tune func(*FailoverConfig), fallback config.BackendConfig) (p *Proxy, primary *switchBackend, sent func() []sentRequest) {
	t.Helper()
	primary = newSwitchBackend(t, "application/json", anthropicReply)
	srv, sent := replyingBackend(t, fallbackStatus, fallbackType, fallbackBody)
	fallback.URL = srv.URL
	if fallback.Type == "" {
		fallback.Type = "openai"
	}
	p = newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "fallback", srv: srv, cfg: fallback},
	}, tune)
	return p, primary, sent
}

var approvedFallback = config.BackendConfig{Model: "fb-model", APIKey: "fallback-key"}

func serve(p *Proxy, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	return w
}

// The point of the feature: Claude Code's session carries on when Anthropic
// is down, served by a backend that speaks another API.
func TestAnthropicClientFailsOverToAnOpenAIBackend(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)

	w := serve(p, claudeRequest(false))

	got := sent()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1 (status=%d body=%s)", len(got), w.Code, w.Body.String())
	}
	if got[0].path != "/v1/chat/completions" || got[0].query != "" {
		t.Errorf("fallback was sent %s?%s, want /v1/chat/completions", got[0].path, got[0].query)
	}
	var sentBody struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Thinking any `json:"thinking"`
	}
	if err := json.Unmarshal([]byte(got[0].body), &sentBody); err != nil {
		t.Fatalf("fallback was sent a body that is not JSON: %s", got[0].body)
	}
	if sentBody.Model != "fb-model" || len(sentBody.Messages) != 4 || sentBody.Messages[0].Role != "system" ||
		sentBody.Messages[3].Role != "tool" || sentBody.Messages[3].ToolCallID != "toolu_1" ||
		len(sentBody.Tools) != 1 || sentBody.Tools[0].Function.Name != "Bash" || sentBody.Thinking != nil {
		t.Errorf("fallback was not sent a Chat Completions request for its own model: %s", got[0].body)
	}

	var reply struct {
		Type    string `json:"type"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("client received a body that is not JSON: %s", w.Body.String())
	}
	if w.Code != http.StatusOK || reply.Type != "message" || reply.Model != "claude-test" || reply.StopReason != "end_turn" ||
		len(reply.Content) != 1 || reply.Content[0].Text != "from the fallback" {
		t.Errorf("status=%d body=%s, want an Anthropic message for the model the client asked for", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Provider-Internal") != "" {
		t.Error("the fallback's own response headers reached the client")
	}

	sess, _ := p.manager.Get("s1")
	if pinned := sess.GetPinnedBackend(); pinned != "fallback" {
		t.Errorf("pinned backend = %q, want fallback", pinned)
	}
	if in, out := sess.GetTokens(); in != 120 || out != 8 {
		t.Errorf("tokens = %d in, %d out; want 120 and 8", in, out)
	}
}

// A client's provider credential must never reach another provider, and
// neither must the headers that only mean something to its own.
func TestCrossFormatRequestCarriesNoClientCredentialOrProviderHeaders(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))
	serve(p, claudeRequest(false)) // the pinned request, too

	got := sent()
	if len(got) != 2 {
		t.Fatalf("fallback received %d requests, want 2", len(got))
	}
	for i, req := range got {
		if auth := req.header.Get("Authorization"); auth != "Bearer fallback-key" {
			t.Errorf("request %d: Authorization = %q, want the fallback's own key", i, auth)
		}
		for _, name := range []string{"x-api-key", "anthropic-version", "anthropic-beta", "X-Stainless-Lang", "X-Session-ID", "X-Elida-API-Key"} {
			if v := req.header.Get(name); v != "" {
				t.Errorf("request %d: %s = %q reached the fallback", i, name, v)
			}
		}
		for name, values := range req.header {
			if joined := strings.Join(values, " "); strings.Contains(joined, "client-anthropic-key") || strings.Contains(joined, "client-oauth-token") {
				t.Errorf("request %d: header %s carries the client's credential", i, name)
			}
		}
	}
}

func TestAnthropicClientReceivesAnAnthropicStreamFromAnOpenAIBackend(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "text/event-stream", openAIToolStreamReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)

	w := serve(p, claudeRequest(true))

	body := w.Body.String()
	for _, want := range []string{
		"event: message_start\n", `"model":"claude-test"`,
		`"text":"Looking."`,
		`"content_block":{"id":"call_1","input":{},"name":"Bash","type":"tool_use"}`,
		`"partial_json":"{\"command\":\"ls\"}"`,
		`"stop_reason":"tool_use"`,
		"event: message_stop\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("client stream lacks %s\n%s", want, body)
		}
	}
	if strings.Contains(body, "chat.completion") || strings.Contains(body, "[DONE]") {
		t.Errorf("OpenAI stream content reached the Anthropic client:\n%s", body)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if got := sent(); len(got) != 1 || !strings.Contains(got[0].body, `"include_usage":true`) || got[0].header.Get("Accept") != "text/event-stream" {
		t.Errorf("fallback was not asked for a stream with usage: %+v", got)
	}
	sess, _ := p.manager.Get("s1")
	if in, out := sess.GetTokens(); in != 300 || out != 25 {
		t.Errorf("tokens = %d in, %d out; want 300 and 25", in, out)
	}
}

// Stay on the fallback: later requests of the session are translated and
// sent straight there.
func TestPinnedCrossFormatSessionKeepsBeingTranslated(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))
	primary.down.Store(false) // recovered, but the session stays where it is

	w := serve(p, claudeRequest(false))

	if n := len(primary.seen()); n != 1 {
		t.Errorf("primary received %d requests, want only the one that failed", n)
	}
	got := sent()
	if len(got) != 2 || got[1].path != "/v1/chat/completions" || !strings.Contains(got[1].body, `"model":"fb-model"`) {
		t.Fatalf("the pinned request was not translated for the fallback: %+v", got)
	}
	if !strings.Contains(w.Body.String(), `"type":"message"`) || !strings.Contains(w.Body.String(), "from the fallback") {
		t.Errorf("status=%d body=%s, want an Anthropic message from the fallback", w.Code, w.Body.String())
	}
}

// Nothing changes for a config that does not opt in, and a fallback is only
// used for another format when the operator named it and gave it a key.
func TestCrossFormatFailoverNeedsApproval(t *testing.T) {
	cases := map[string]struct {
		tune     func(*FailoverConfig)
		fallback config.BackendConfig
	}{
		"cross_format is off":              {nil, approvedFallback},
		"the fallback is not in allow":     {allowCrossFormat("someone-else"), approvedFallback},
		"the fallback has no key":          {allowCrossFormat("fallback"), config.BackendConfig{Model: "fb-model"}},
		"the fallback speaks Ollama's API": {allowCrossFormat("fallback"), config.BackendConfig{Type: "ollama", Model: "fb-model", APIKey: "k"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, c.tune, c.fallback)
			primary.down.Store(true)

			w := serve(p, claudeRequest(false))

			if n := len(sent()); n != 0 {
				t.Errorf("fallback received %d requests, want none", n)
			}
			if w.Code != 529 || !strings.Contains(w.Body.String(), "overloaded_error") {
				t.Errorf("status=%d body=%s, want the Anthropic failover error", w.Code, w.Body.String())
			}
		})
	}
}

func TestOpenAIClientFailsOverToAnAnthropicBackend(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", openAIReply)
	fallback, sent := replyingBackend(t, http.StatusOK, "application/json", anthropicReply)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "anthropic", Model: "claude-fb", APIKey: "anthropic-key"}},
	}, allowCrossFormat("fallback"))
	primary.down.Store(true)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemma","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-openai-key")
	req.Header.Set("OpenAI-Organization", "org-1")
	w := serve(p, req)

	got := sent()
	if len(got) != 1 || got[0].path != "/v1/messages" {
		t.Fatalf("fallback requests = %+v, want one to /v1/messages (status=%d body=%s)", got, w.Code, w.Body.String())
	}
	h := got[0].header
	if h.Get("x-api-key") != "anthropic-key" || h.Get("anthropic-version") == "" || h.Get("Authorization") != "" || h.Get("OpenAI-Organization") != "" {
		t.Errorf("fallback headers = %v, want its own x-api-key and anthropic-version and nothing of the client's", h)
	}
	if !strings.Contains(got[0].body, `"model":"claude-fb"`) || !strings.Contains(got[0].body, `"system":"Be brief."`) || !strings.Contains(got[0].body, `"max_tokens"`) {
		t.Errorf("fallback was not sent a Messages request: %s", got[0].body)
	}
	var reply struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != http.StatusOK || reply.Object != "chat.completion" ||
		reply.Model != "gemma" || len(reply.Choices) != 1 || reply.Choices[0].Message.Content != "from the fallback" || reply.Choices[0].FinishReason != "stop" {
		t.Errorf("status=%d body=%s, want a chat.completion for the model the client asked for", w.Code, w.Body.String())
	}
}

// An error from the fallback that is not a failure (the request itself was
// refused) reaches the client in the client's own error format.
func TestCrossFormatErrorIsTranslated(t *testing.T) {
	p, primary, _ := crossPair(t, http.StatusBadRequest, "application/json",
		`{"error":{"message":"context length exceeded","type":"invalid_request_error"}}`, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)

	for _, stream := range []bool{false, true} {
		w := serve(p, claudeRequest(stream))
		var got struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusBadRequest ||
			got.Type != "error" || got.Error.Type != "invalid_request_error" || got.Error.Message != "context length exceeded" {
			t.Errorf("stream=%v: status=%d body=%s, want the error as an Anthropic invalid_request_error", stream, w.Code, w.Body.String())
		}
	}
}

// Only the chat call can be translated. Anything else is not sent to a
// backend of another format.
func TestOtherEndpointsAreNotFailedOverAcrossFormats(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Session-ID", "s1")
	w := serve(p, req)

	if n := len(sent()); n != 0 {
		t.Errorf("fallback received %d requests for count_tokens, want none", n)
	}
	if w.Code != 529 {
		t.Errorf("status=%d body=%s, want the failover error", w.Code, w.Body.String())
	}
}

// Once a session is pinned to a backend of another format, ELIDA answers
// count_tokens itself and refuses the rest in the client's error format.
func TestPinnedCrossFormatSessionOtherEndpoints(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))
	primaryBefore, fallbackBefore := len(primary.seen()), len(sent())

	count := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens",
		strings.NewReader(`{"model":"claude-test","messages":[{"role":"user","content":"`+strings.Repeat("word ", 400)+`"}]}`))
	count.Header.Set("X-Session-ID", "s1")
	w := serve(p, count)
	var counted struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &counted); err != nil || w.Code != http.StatusOK || counted.InputTokens < 100 {
		t.Errorf("count_tokens: status=%d body=%s, want an estimate of the input tokens", w.Code, w.Body.String())
	}

	other := httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{}`))
	other.Header.Set("X-Session-ID", "s1")
	w = serve(p, other)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"type":"not_found_error"`) {
		t.Errorf("other endpoint: status=%d body=%s, want an Anthropic 404", w.Code, w.Body.String())
	}

	if len(primary.seen()) != primaryBefore || len(sent()) != fallbackBefore {
		t.Error("a backend was contacted for an endpoint that cannot be translated")
	}
}

func TestCrossFormatRequestLimits(t *testing.T) {
	t.Run("max_tokens is capped to what the fallback accepts", func(t *testing.T) {
		fallback := approvedFallback
		fallback.MaxOutputTokens = 8192
		p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), fallback)
		primary.down.Store(true)
		serve(p, claudeRequest(false))
		if got := sent(); len(got) != 1 || !strings.Contains(got[0].body, `"max_tokens":8192`) {
			t.Errorf("fallback request = %+v, want max_tokens 8192", got)
		}
	})
	t.Run("without a limit of its own, the context window is the cap", func(t *testing.T) {
		fallback := approvedFallback
		fallback.ContextWindow = 32000
		p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), fallback)
		primary.down.Store(true)
		serve(p, claudeRequest(false))
		if got := sent(); len(got) != 1 || !strings.Contains(got[0].body, `"max_tokens":32000`) {
			t.Errorf("fallback request = %+v, want max_tokens 32000", got)
		}
	})
}

func TestChatEndpointUnderABasePath(t *testing.T) {
	cases := []struct{ base, format, want string }{
		{"", "openai", "/v1/chat/completions"},
		{"/inference/openai", "openai", "/inference/openai/v1/chat/completions"},
		{"/v1", "openai", "/v1/chat/completions"},
		{"/api/v1/", "openai", "/api/v1/chat/completions"},
		{"", "anthropic", "/v1/messages"},
		{"/anthropic/v1", "anthropic", "/anthropic/v1/messages"},
	}
	for _, c := range cases {
		if got := chatEndpoint(c.base, c.format); got != c.want {
			t.Errorf("chatEndpoint(%q, %s) = %q, want %q", c.base, c.format, got, c.want)
		}
	}
}

// The operator must be able to see the switch: when it happened, between
// which backends, why, and what the translation left out.
func TestCrossFormatFailoverIsRecordedOnTheSession(t *testing.T) {
	p, primary, _ := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))

	sess, _ := p.manager.Get("s1")
	snap := sess.Snapshot()
	if len(snap.FailoverEvents) != 1 {
		t.Fatalf("failover events = %+v, want one", snap.FailoverEvents)
	}
	ev := snap.FailoverEvents[0]
	if ev.From != "primary" || ev.To != "fallback" || ev.Reason != "server_error" || !ev.Translated || ev.Time.IsZero() {
		t.Errorf("event = %+v, want primary to fallback, server_error, translated, with a time", ev)
	}
	if snap.TranslationDropped["thinking"] != 1 || snap.TranslationDropped["option:thinking"] != 1 {
		t.Errorf("dropped = %v, want the thinking block and option counted", snap.TranslationDropped)
	}
}

func TestSameFormatFailoverIsRecordedAsNotTranslated(t *testing.T) {
	p, primary, _ := stickyPair(t)
	primary.down.Store(true)
	chat(t, p, "s1")

	sess, _ := p.manager.Get("s1")
	events := sess.Snapshot().FailoverEvents
	if len(events) != 1 || events[0].From != "primary" || events[0].To != "fallback" || events[0].Translated {
		t.Errorf("events = %+v, want one untranslated switch from primary to fallback", events)
	}
}

// A translated session whose fallback fails in turn goes back to a backend
// of its own format untranslated, with the client's own headers.
func TestCrossFormatSessionCanFailBackToItsOwnFormat(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", anthropicReply)
	fallback := newSwitchBackend(t, "application/json", openAIReply)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "fallback", srv: fallback.srv, cfg: config.BackendConfig{URL: fallback.srv.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
	}, allowCrossFormat("fallback"))
	primary.down.Store(true)
	serve(p, claudeRequest(false))
	primary.down.Store(false)
	fallback.down.Store(true)

	w := serve(p, claudeRequest(false))

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"msg_fb1"`) {
		t.Errorf("status=%d body=%s, want the primary's own reply, untouched", w.Code, w.Body.String())
	}
	models, keys := primary.seen(), primary.keys
	if n := len(models); n != 2 || models[1] != "claude-test" || keys[1] != "Bearer client-oauth-token" {
		t.Errorf("primary saw models %v and credentials %v, want the client's own request the second time", models, keys)
	}
	sess, _ := p.manager.Get("s1")
	events := sess.Snapshot().FailoverEvents
	if len(events) != 2 || events[1].From != "fallback" || events[1].To != "primary" || events[1].Translated {
		t.Errorf("events = %+v, want a second, untranslated one from fallback to primary", events)
	}
}

func TestCrossFormatRequestToMistralUsesItsToolIDForm(t *testing.T) {
	fallback := approvedFallback
	fallback.Type = "mistral"
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), fallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))

	got := sent()
	if len(got) != 1 {
		t.Fatalf("fallback received %d requests, want 1", len(got))
	}
	var body struct {
		Messages []struct {
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(got[0].body), &body); err != nil || len(body.Messages) != 4 || len(body.Messages[2].ToolCalls) != 1 {
		t.Fatalf("unexpected request: %s", got[0].body)
	}
	call, result := body.Messages[2].ToolCalls[0].ID, body.Messages[3].ToolCallID
	if len(call) != 9 || call != result || strings.ContainsAny(call, "_-") {
		t.Errorf("tool call id %q and its result's %q, want the same nine letters and digits", call, result)
	}
	if auth := got[0].header.Get("Authorization"); auth != "Bearer fallback-key" {
		t.Errorf("Authorization = %q, want the fallback's key", auth)
	}
}

func TestPinnedCrossFormatSessionRefusesARequestItCannotRead(t *testing.T) {
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-test","messages":"not a list"}`))
	req.Header.Set("X-Session-ID", "s1")
	w := serve(p, req)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"type":"invalid_request_error"`) {
		t.Errorf("status=%d body=%s, want an Anthropic 400", w.Code, w.Body.String())
	}
	if n := len(sent()); n != 1 {
		t.Errorf("fallback received %d requests, want only the first", n)
	}
}

// A rate limit from the fallback that nothing else can take reaches the
// client in its own format, still saying how long to wait.
func TestCrossFormatRateLimitKeepsRetryAfter(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", anthropicReply)
	var calls atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, openAIReply)
			return
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error"}}`)
	}))
	t.Cleanup(fallback.Close)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
	}, allowCrossFormat("fallback"))
	primary.down.Store(true)
	serve(p, claudeRequest(false))

	for _, stream := range []bool{false, true} {
		w := serve(p, claudeRequest(stream))
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "7" ||
			!strings.Contains(w.Body.String(), `"type":"rate_limit_error"`) || !strings.Contains(w.Body.String(), `"type":"error"`) {
			t.Errorf("stream=%v: status=%d Retry-After=%q body=%s, want an Anthropic 429 with Retry-After 7",
				stream, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
	}
}

// A fallback whose reply cannot be read is a fallback that failed: the
// session must not be left pinned to it.
func TestCrossFormatFallbackWithAnUnreadableReplyIsNotKept(t *testing.T) {
	for name, reply := range map[string]struct {
		status      int
		contentType string
		body        string
	}{
		"a page that is not JSON":     {http.StatusOK, "text/html", "<html>welcome</html>"},
		"a reply with no choices":     {http.StatusOK, "application/json", `{"id":"x","choices":[]}`},
		"its key is refused":          {http.StatusUnauthorized, "application/json", `{"error":{"message":"bad key"}}`},
		"a stream that is a web page": {http.StatusOK, "text/event-stream", "<html>welcome</html>"},
		"a stream with nothing in it": {http.StatusOK, "text/event-stream", ""},
		"a stream that is an error":   {http.StatusOK, "text/event-stream", "data: {\"error\":{\"message\":\"bad key\"}}\n\n"},
		"a stream nobody asked for":   {http.StatusOK, "text/event-stream", openAIToolStreamReply},
		"the chat endpoint is absent": {http.StatusNotFound, "text/plain", "404 page not found"},
	} {
		t.Run(name, func(t *testing.T) {
			p, primary, _ := crossPair(t, reply.status, reply.contentType, reply.body, allowCrossFormat("fallback"), approvedFallback)
			primary.down.Store(true)

			for _, stream := range []bool{false, true} {
				if stream && name == "a stream nobody asked for" {
					continue // asked for: that one is a good reply
				}
				w := serve(p, claudeRequest(stream))
				if w.Code != 529 || !strings.Contains(w.Body.String(), "overloaded_error") {
					t.Errorf("stream=%v: status=%d body=%s, want the Anthropic failover error", stream, w.Code, w.Body.String())
				}
			}
			sess, _ := p.manager.Get("s1")
			snap := sess.Snapshot()
			if snap.PinnedBackend != "" || len(snap.FailoverEvents) != 0 {
				t.Errorf("pinned to %q with events %+v, want no pin and no switch recorded", snap.PinnedBackend, snap.FailoverEvents)
			}
			if len(snap.TranslationDropped) != 0 {
				t.Errorf("dropped = %v, want nothing counted for a request that was not served", snap.TranslationDropped)
			}
		})
	}
}

// A request one fallback cannot be sent is still tried on the next.
func TestFailoverCarriesOnPastAFallbackTheRequestCannotBeTranslatedFor(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", anthropicReply)
	second := newSwitchBackend(t, "application/json", anthropicReply)
	cross, sent := replyingBackend(t, http.StatusOK, "application/json", openAIReply)
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "cross", srv: cross, cfg: config.BackendConfig{URL: cross.URL, Type: "openai", Model: "fb-model", APIKey: "k"}},
		{name: "second", srv: second.srv, cfg: config.BackendConfig{URL: second.srv.URL, Type: "anthropic", Model: "claude-fb"}},
	}, func(c *FailoverConfig) {
		c.CrossFormat, c.CrossFormatAllow = true, []string{"cross"}
		c.FallbackOrder = []string{"primary", "cross", "second"}
		// The skipped fallback must not use up the one retry there is.
		c.MaxRetries = 1
	})
	primary.down.Store(true)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-test","messages":"not a list"}`))
	req.Header.Set("X-Session-ID", "s1")
	w := serve(p, req)

	if n := len(sent()); n != 0 {
		t.Errorf("the cross-format fallback received %d requests, want none", n)
	}
	if n := len(second.seen()); n != 1 || w.Code != http.StatusOK {
		t.Errorf("second backend saw %d requests, status=%d body=%s; want it to serve the request", n, w.Code, w.Body.String())
	}
	if n := len(primary.seen()); n != 1 {
		t.Errorf("primary saw %d requests, want the one that failed", n)
	}
	sess, _ := p.manager.Get("s1")
	if failed := sess.GetFailedBackends(); len(failed) != 1 || failed[0] != "primary" {
		t.Errorf("failed backends = %v, want only primary: the other was never contacted", failed)
	}
}

// Requests that are not the chat call follow the session's gates like any
// other, and go to the routed backend whenever the pin does not apply.
func TestPinnedCrossFormatSessionOtherEndpointsFollowTheSessionsRules(t *testing.T) {
	countTokens := func(text string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens",
			strings.NewReader(`{"model":"claude-test","messages":[{"role":"user","content":"`+text+`"}]}`))
		req.Header.Set("X-Session-ID", "s1")
		return req
	}
	t.Run("a killed session gets no answer", func(t *testing.T) {
		p, primary, _ := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
		primary.down.Store(true)
		serve(p, claudeRequest(false))
		p.manager.Kill("s1")

		if w := serve(p, countTokens("hi")); w.Code == http.StatusOK || strings.Contains(w.Body.String(), "input_tokens") {
			t.Errorf("status=%d body=%s, want the killed session refused", w.Code, w.Body.String())
		}
	})
	t.Run("a conversation too large for the pinned backend goes to the routed one", func(t *testing.T) {
		fallback := approvedFallback
		fallback.ContextWindow = 400
		p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), fallback)
		primary.down.Store(true)
		serve(p, claudeRequest(false))
		primary.down.Store(false)
		before := len(primary.seen())

		w := serve(p, countTokens(strings.Repeat("word ", 4000)))

		if len(primary.seen()) != before+1 || len(sent()) != 1 {
			t.Errorf("primary saw %d new requests and the fallback %d in all (status=%d); want the count sent to the primary", len(primary.seen())-before, len(sent()), w.Code)
		}
	})
	t.Run("the request counts as the session's activity", func(t *testing.T) {
		p, primary, _ := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
		primary.down.Store(true)
		serve(p, claudeRequest(false))
		serve(p, countTokens("hi"))
		sess, _ := p.manager.Get("s1")
		if n := sess.Snapshot().RequestCount; n != 2 {
			t.Errorf("request count = %d, want 2", n)
		}
	})
}

func TestCrossFormatRequestUsesTheFallbacksReplyLimitField(t *testing.T) {
	fallback := approvedFallback
	fallback.MaxTokensField = "max_completion_tokens"
	p, primary, sent := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), fallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))
	if got := sent(); len(got) != 1 || !strings.Contains(got[0].body, `"max_completion_tokens":64000`) || strings.Contains(got[0].body, `"max_tokens"`) {
		t.Errorf("fallback request = %+v, want max_completion_tokens and no max_tokens", got)
	}
}

// Later requests are sized by the client's own bytes, so the tokens a
// fallback counted are set against the client's request, not the smaller
// or larger translated one.
func TestCrossFormatReplySizesTheSessionByTheClientsRequest(t *testing.T) {
	for _, stream := range []bool{false, true} {
		contentType, reply, want := "application/json", openAIReply, int64(120)
		if stream {
			contentType, reply, want = "text/event-stream", openAIToolStreamReply, 300
		}
		p, primary, _ := crossPair(t, http.StatusOK, contentType, reply, allowCrossFormat("fallback"), approvedFallback)
		primary.down.Store(true)
		req := claudeRequest(stream)
		size := req.ContentLength
		serve(p, req)

		sess, _ := p.manager.Get("s1")
		if got := sess.EstimatePromptTokens(size); got != want {
			t.Errorf("stream=%v: a request of the same size is estimated at %d tokens, want the %d the fallback counted", stream, got, want)
		}
	}
}

// A fallback that goes bad after the session moved to it (its key revoked,
// say) is a failed backend: the session moves on, and the client is not
// shown an error about a credential that is not its own.
func TestPinnedCrossFormatBackendThatTurnsRequestsAwayIsLeft(t *testing.T) {
	for name, bad := range map[string]struct {
		status      int
		contentType string
		body        string
	}{
		"its key is refused":       {http.StatusUnauthorized, "application/json", `{"error":{"message":"Incorrect API key provided: k"}}`},
		"a reply that is no reply": {http.StatusOK, "text/html", "<html>maintenance</html>"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stream=%v", name, stream), func(t *testing.T) {
				primary := newSwitchBackend(t, "application/json", anthropicReply)
				var calls atomic.Int32
				fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 1 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, openAIReply)
						return
					}
					w.Header().Set("Content-Type", bad.contentType)
					w.WriteHeader(bad.status)
					_, _ = io.WriteString(w, bad.body)
				}))
				t.Cleanup(fallback.Close)
				p := newFailoverProxyWith(t, []failoverBackend{
					{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
					{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "k"}},
				}, allowCrossFormat("fallback"))
				primary.down.Store(true)
				serve(p, claudeRequest(false))
				primary.down.Store(false)

				w := serve(p, claudeRequest(stream))

				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"msg_fb1"`) || strings.Contains(w.Body.String(), "API key") {
					t.Errorf("status=%d body=%s, want the recovered primary's reply", w.Code, w.Body.String())
				}
				sess, _ := p.manager.Get("s1")
				if pinned := sess.GetPinnedBackend(); pinned != "primary" {
					t.Errorf("pinned to %q, want the session moved back to primary", pinned)
				}
			})
		}
	}
}

// A request ELIDA answers itself is the pinned backend's business, not the
// routed one's: nothing was sent there.
func TestLocallyAnsweredRequestIsNotBookedToTheRoutedBackend(t *testing.T) {
	p, primary, _ := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	serve(p, claudeRequest(false))
	sess, _ := p.manager.Get("s1")
	before := sess.Snapshot()

	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Session-ID", "s1")
	serve(p, req)

	after := sess.Snapshot()
	if after.Backend != "fallback" || after.BackendsUsed["primary"] != before.BackendsUsed["primary"] {
		t.Errorf("backend=%q used=%v (before %v), want the request kept off the primary's books", after.Backend, after.BackendsUsed, before.BackendsUsed)
	}
}

// What a reply says is not what it is: text that mentions an error event is
// still a reply.
func TestCrossFormatStreamThatTalksAboutErrorsIsAReply(t *testing.T) {
	stream := `data: {"id":"c9","choices":[{"index":0,"delta":{"role":"assistant","content":"SSE sends\nevent: error\non failure, and \"error\": in JSON"}}]}` + "\n\n" +
		`data: {"id":"c9","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	stream = strings.ReplaceAll(stream, "SSE sends\nevent: error\non", `SSE sends\nevent: error\non`)
	p, primary, _ := crossPair(t, http.StatusOK, "text/event-stream", stream, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)

	w := serve(p, claudeRequest(true))

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "event: message_stop") || !strings.Contains(w.Body.String(), "on failure") {
		t.Errorf("status=%d body=%s, want the reply relayed", w.Code, w.Body.String())
	}
}

// Every reply that is not relayed must be closed, or its connection is
// never given back: with one connection allowed, the next request to the
// fallback would wait for it forever.
func TestRepliesLeftBehindByFailoverAreClosed(t *testing.T) {
	for _, stream := range []bool{false, true} {
		primary := newSwitchBackend(t, "application/json", anthropicReply)
		var refuse atomic.Bool
		var calls atomic.Int32
		fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if refuse.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"bad key"}}`)
				return
			}
			_, _ = io.WriteString(w, openAIReply)
		}))
		t.Cleanup(fallback.Close)
		p := newFailoverProxyWith(t, []failoverBackend{
			{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
			{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "k"}},
		}, allowCrossFormat("fallback"))
		backend, _ := p.router.GetBackend("fallback")
		backend.Transport.MaxConnsPerHost = 1
		primary.down.Store(true)
		serve(p, claudeRequest(false))
		primary.down.Store(false)
		refuse.Store(true)
		serve(p, claudeRequest(stream)) // the fallback refuses; the primary serves

		refuse.Store(false)
		primary.down.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		w := serve(p, claudeRequest(false).WithContext(ctx))
		cancel()
		if calls.Load() != 3 || w.Code != http.StatusOK {
			t.Errorf("stream=%v: the fallback was reached %d times and the last request got %d; a reply was left open", stream, calls.Load(), w.Code)
		}
	}
}

// A fallback of another API is judged by its first event, so a stream that
// sends its headers and then nothing must not hold the request: with
// first_byte_timeout set, the wait for that event is limited too.
func TestCrossFormatStreamThatStallsAfterItsHeadersIsLeft(t *testing.T) {
	primary := newSwitchBackend(t, "application/json", anthropicReply)
	second := newSwitchBackend(t, "text/event-stream", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_2\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); stalled.Close() })
	p := newFailoverProxyWith(t, []failoverBackend{
		{name: "primary", srv: primary.srv, cfg: config.BackendConfig{URL: primary.srv.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}}},
		{name: "stalled", srv: stalled, cfg: config.BackendConfig{URL: stalled.URL, Type: "openai", Model: "fb-model", APIKey: "k"}},
		{name: "second", srv: second.srv, cfg: config.BackendConfig{URL: second.srv.URL, Type: "anthropic", Model: "claude-fb"}},
	}, func(c *FailoverConfig) {
		c.CrossFormat, c.CrossFormatAllow = true, []string{"stalled"}
		c.FallbackOrder = []string{"primary", "stalled", "second"}
		c.FirstByteTimeout = 300 * time.Millisecond
	})
	primary.down.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	w := serve(p, claudeRequest(true).WithContext(ctx))

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "msg_2") || time.Since(start) > 2*time.Second {
		t.Errorf("status=%d after %v body=%s; want the second fallback's stream within the limit", w.Code, time.Since(start).Round(time.Millisecond), w.Body.String())
	}
	sess, _ := p.manager.Get("s1")
	if pinned := sess.GetPinnedBackend(); pinned != "second" {
		t.Errorf("pinned to %q, want second", pinned)
	}
}

// A whole reply is held to the same rule as a stream: reasoning the
// client's API has no place for is counted on the session.
func TestCrossFormatWholeReplyCountsWhatItLeavesOut(t *testing.T) {
	reply := `{"id":"chatcmpl-1","object":"chat.completion","model":"fb","choices":[{"index":0,"message":{"role":"assistant","content":"ok","reasoning":"thought it through"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`
	p, primary, _ := crossPair(t, http.StatusOK, "application/json", reply, allowCrossFormat("fallback"), approvedFallback)
	primary.down.Store(true)
	if rec := serve(p, claudeRequest(false)); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	sess, _ := p.manager.Get("s1")
	if got := sess.Snapshot().TranslationDropped["reasoning"]; got != 1 {
		t.Errorf("dropped = %v, want the reply's reasoning counted once", sess.Snapshot().TranslationDropped)
	}
}

// TestCrossFormatTurnTen uses synthetic Claude Code traffic, not a captured
// session. Only turn ten fails at the primary. Turn eleven tests the pin.
func TestCrossFormatTurnTen(t *testing.T) {
	for _, scenario := range []string{"messages", "stream", "unapproved", "reload"} {
		t.Run(scenario, func(t *testing.T) {
			allow := allowCrossFormat("fallback")
			if scenario == "unapproved" {
				allow = allowCrossFormat("other")
			}
			contentType, response := "application/json", openAIReply
			if scenario == "stream" {
				contentType, response = "text/event-stream", openAIToolStreamReply
			}
			p, primary, sent := crossPair(t, http.StatusOK, contentType, response, allow, approvedFallback)
			if scenario == "reload" {
				p.policy = policy.NewEngine(continuityRule("unrelated_marker"))
			}
			type message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			}
			var history []message
			for turn := 1; turn <= 11; turn++ {
				primary.down.Store(turn == 10)
				if turn == 11 && scenario == "reload" {
					p.policy.ReloadConfig(continuityRule("from the fallback"))
				}
				stream := scenario == "stream" && turn >= 10
				req := claudeRequest(stream)
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if turn == 1 {
					if err := json.Unmarshal(body["messages"], &history); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				body["messages"], err = json.Marshal(history)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req.Body = io.NopCloser(bytes.NewReader(raw))
				req.ContentLength = int64(len(raw))
				w := serve(p, req)
				if turn == 10 && scenario == "unapproved" {
					s, _ := p.manager.Get("s1")
					if w.Code != 529 || len(sent()) != 0 || len(s.Snapshot().FailoverEvents) != 0 {
						t.Fatalf("unapproved destination: status %d, fallback calls %d", w.Code, len(sent()))
					}
					return
				}
				if turn == 11 && scenario == "reload" {
					if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "from the fallback") {
						t.Fatalf("reloaded policy did not block pinned response: %d %s", w.Code, w.Body.String())
					}
					break
				}
				if w.Code != http.StatusOK {
					t.Fatalf("turn %d: %d %s", turn, w.Code, w.Body.String())
				}
				if stream {
					blocks := turnTenStreamBlocks(t, w.Body.String())
					history = append(history, message{"assistant", blocks},
						message{"user", json.RawMessage(`[{"type":"tool_result","tool_use_id":"call_1","content":"b.txt"}]`)})
					continue
				}
				var reply struct {
					Type, Role, Model string
					Content           json.RawMessage
				}
				if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Type != "message" || reply.Role != "assistant" || len(reply.Content) == 0 || (turn >= 10 && (reply.Model != "claude-test" || !bytes.Contains(reply.Content, []byte("from the fallback")))) {
					t.Fatalf("turn %d: invalid Anthropic message %s", turn, w.Body.String())
				}
				history = append(history, message{reply.Role, reply.Content}, message{"user", json.RawMessage(fmt.Sprintf(`"follow-up %d"`, turn))})
			}
			got := sent()
			if len(primary.seen()) != 10 || len(got) != 2 {
				t.Fatalf("primary calls %d, fallback calls %d", len(primary.seen()), len(got))
			}
			for i, r := range got {
				checkTurnTenHistory(t, r, 10+i, scenario == "stream")
			}
			s, _ := p.manager.Get("s1")
			events := s.Snapshot().FailoverEvents
			if len(events) != 1 || !events[0].Translated || events[0].From != "primary" || events[0].To != "fallback" || events[0].Reason != "server_error" {
				t.Fatalf("want one translated switch, got %+v", events)
			}
		})
	}
}

func checkTurnTenHistory(t *testing.T, r sentRequest, turn int, stream bool) {
	t.Helper()
	var chat struct {
		Messages []struct {
			Role       string
			Content    json.RawMessage
			ToolCallID string `json:"tool_call_id"`
			Calls      []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err := json.Unmarshal([]byte(r.body), &chat); err != nil {
		t.Fatal(err)
	}
	m := chat.Messages
	if len(m) != 4+2*(turn-1) {
		t.Fatalf("turn %d: unexpected history %s", turn, r.body)
	}
	checkPair := func(i int, id, result string) {
		t.Helper()
		calls := m[i].Calls
		if m[i].Role != "assistant" || len(calls) != 1 || calls[0].ID != id || calls[0].Function.Name != "Bash" || calls[0].Function.Arguments != `{"command":"ls"}` ||
			m[i+1].Role != "tool" || m[i+1].ToolCallID != id || string(m[i+1].Content) != result {
			t.Fatalf("turn %d: broken tool pair %s in %s", turn, id, r.body)
		}
	}
	checkPair(2, "toolu_1", `"a.txt"`)
	for n := 1; n < turn; n++ {
		i := 4 + 2*(n-1)
		if n == 10 && stream {
			checkPair(i, "call_1", `"b.txt"`)
			continue
		}
		if m[i].Role != "assistant" || string(m[i].Content) != `"from the fallback"` || m[i+1].Role != "user" || string(m[i+1].Content) != fmt.Sprintf(`"follow-up %d"`, n) {
			t.Fatalf("turn %d: lost exchange %d in %s", turn, n, r.body)
		}
	}
}

// Reassemble the fixture's text and tool deltas just as a client would.
func turnTenStreamBlocks(t *testing.T, body string) json.RawMessage {
	t.Helper()
	var text, args strings.Builder
	var id, name, model, stop string
	for line := range strings.SplitSeq(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Message struct{ Model string }
			Block   struct{ ID, Name, Type string } `json:"content_block"`
			Delta   struct {
				Text    string
				Partial string `json:"partial_json"`
				Stop    string `json:"stop_reason"`
			}
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatal(err)
		}
		if event.Message.Model != "" {
			model = event.Message.Model
		}
		if event.Block.Type == "tool_use" {
			id, name = event.Block.ID, event.Block.Name
		}
		if event.Delta.Stop != "" {
			stop = event.Delta.Stop
		}
		text.WriteString(event.Delta.Text)
		args.WriteString(event.Delta.Partial)
	}
	if model != "claude-test" || id != "call_1" || name != "Bash" || text.String() != "Looking." || args.String() != `{"command":"ls"}` ||
		stop != "tool_use" || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("invalid Anthropic stream: %s", body)
	}
	blocks, err := json.Marshal([]map[string]any{
		{"type": "text", "text": text.String()},
		{"type": "tool_use", "id": id, "name": name, "input": json.RawMessage(args.String())},
	})
	if err != nil {
		t.Fatal(err)
	}
	return blocks
}

func TestLiveEventsCrossFormatFailover(t *testing.T) {
	p, primary, _ := crossPair(t, http.StatusOK, "application/json", openAIReply, allowCrossFormat("fallback"), approvedFallback)
	feed := p.manager.EnableLive()
	primary.down.Store(true)
	if w := serve(p, claudeRequest(false)); w.Code != http.StatusOK {
		t.Fatalf("failover: %d %s", w.Code, w.Body.String())
	}
	_, head := feed.Cursor()
	switches := 0
	for i := uint64(0); i < head; i++ {
		ev, wake, gap := feed.Next(i)
		if gap || wake != nil {
			t.Fatalf("missing event after %d", i)
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{"list the files", "client-anthropic-key", "client-oauth-token", "fallback-key", "command", "a.txt", "from the fallback", "toolu_1"} {
			if strings.Contains(string(raw), private) {
				t.Fatalf("private content in live event %d", i)
			}
		}
		if ev.Type == "leg_switched" {
			switches++
			if ev.From != "primary" || ev.To != "fallback" || !ev.Translated {
				t.Fatalf("wrong switch: %+v", ev)
			}
		}
	}
	if switches != 1 {
		t.Fatalf("got %d live switches, want one", switches)
	}
}
