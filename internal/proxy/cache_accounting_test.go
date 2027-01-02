package proxy

import (
	"net/http"
	"testing"

	"elida/internal/config"
	"elida/internal/session"
)

func TestCacheReportCoverage(t *testing.T) {
	for _, tc := range []struct {
		body     string
		reported bool
	}{
		{`{"usage":{"prompt_tokens":10,"total_tokens":10}}`, false},
		{`{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":null}}}`, false},
		{`{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}`, true},
		{`{"usage":{"input_tokens":10,"cache_read_input_tokens":0}}`, true},
		{`{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":11}}}`, false},
		{`{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":-1}}}`, false},
	} {
		for _, u := range []*TokenUsage{ExtractTokenUsage([]byte(tc.body)), collect("data: " + tc.body)} {
			if u == nil || u.CacheReported != tc.reported || u.CachedTokens != 0 {
				t.Errorf("%s: %+v", tc.body, u)
			}
		}
	}
}

func TestCacheMixedCoverage(t *testing.T) {
	s := session.NewSession("s", "b", "")
	resp := &http.Response{StatusCode: 200}
	addTokenUsage(s, nil, resp, "b")
	addTokenUsage(s, collect(openAIUsageStream), resp, "b")
	before := s.Snapshot()
	addTokenUsage(s, ExtractTokenUsage([]byte(`{"usage":{"total_tokens":12,"input_tokens":10,"output_tokens":2,"input_tokens_details":{"cached_tokens":6}}}`)), resp, "b")
	snap := s.Snapshot()
	c := snap.CacheByBackend["b"]
	if before.CacheByBackend["b"].CachedPromptTokens != nil || c.Responses != 3 || c.ReportedResponses != 1 || c.ReportedPromptTokens != 10 || c.CachedPromptTokens == nil || *c.CachedPromptTokens != 6 || snap.TokensIn != 50 || snap.TokensOut != 11 {
		t.Fatalf("unexpected coverage %+v", c)
	}
}

func TestCacheUsageFollowsServingBackend(t *testing.T) {
	primary, _ := recordingBackend(t, 503, `{}`)
	fallback, _ := recordingBackend(t, 200, `{"choices":[],"usage":{"prompt_tokens":8,"total_tokens":8,"prompt_tokens_details":{"cached_tokens":0}}}`)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model"}},
	})
	streamedSessionTokens(t, p, "/v1/chat/completions", `{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`)
	m := p.manager.ListAll()[0].Snapshot().CacheByBackend
	c := m["fallback"]
	if len(m) != 1 || c.CachedPromptTokens == nil || *c.CachedPromptTokens != 0 || c.ReportedPromptTokens != 8 {
		t.Fatalf("wrong backend or lost zero: %+v", m)
	}
}

func TestCacheTranslationDoesNotInventMisses(t *testing.T) {
	for _, tc := range []struct {
		stream            bool
		contentType, body string
		prompt            int64
	}{
		{false, "application/json", openAIReply, 120},
		{true, "text/event-stream", openAIToolStreamReply, 300},
	} {
		p, primary, _ := crossPair(t, 200, tc.contentType, tc.body, allowCrossFormat("fallback"), approvedFallback)
		primary.down.Store(true)
		w := serve(p, claudeRequest(tc.stream))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		snap := p.manager.ListAll()[0].Snapshot()
		c := snap.CacheByBackend["fallback"]
		if snap.TokensIn != tc.prompt || c.Responses != 1 || c.CachedPromptTokens != nil {
			t.Errorf("stream %v: %d prompt, %+v", tc.stream, snap.TokensIn, c)
		}
	}
}
