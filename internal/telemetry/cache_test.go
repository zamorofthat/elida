package telemetry

import (
	"testing"

	"elida/internal/session"
)

func TestCacheEventsPreserveUnknownAndZero(t *testing.T) {
	for _, cached := range []*int64{nil, new(int64), new(int64(7))} {
		c := session.CacheStats{Responses: 2, CachedPromptTokens: cached}
		if cached != nil {
			c.ReportedResponses = 1
			c.ReportedPromptTokens = 10
		}
		spans, _ := exportForTest(t, SessionRecord{SessionID: "s", CacheByBackend: map[string]session.CacheStats{"fallback": c}})
		if len(spans) != 1 || len(spans[0].Events) != 1 {
			t.Fatal("expected one cache observation")
		}
		event := spans[0].Events[0]
		attrs := map[string]any{}
		for _, kv := range event.Attributes {
			attrs[string(kv.Key)] = kv.Value.AsInterface()
		}
		if event.Name != "cache.usage" || attrs[AttrBackend] != "fallback" || attrs["cache.responses"] != c.Responses || attrs["cache.reported_responses"] != c.ReportedResponses {
			t.Fatalf("wrong coverage: %+v", event)
		}
		got, ok := attrs["cache.cached_prompt_tokens"]
		if ok != (cached != nil) || (ok && got != *cached) {
			t.Errorf("wrong cache count: %+v", event)
		}
	}
}
