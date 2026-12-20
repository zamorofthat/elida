package session

import (
	"sync"
	"testing"
)

func TestConcurrentCacheSnapshots(t *testing.T) {
	s := NewSession("session", "a", "")
	s.RecordReply("a", 10, 1, new(int64(5)))
	first := s.Snapshot()
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			backend := []string{"a", "b"}[i%2]
			s.RecordReply(backend, 10, 1, new(int64(5)))
			snap := s.Snapshot()
			a, b := snap.CacheByBackend["a"], snap.CacheByBackend["b"]
			if snap.TokensIn != a.ReportedPromptTokens+b.ReportedPromptTokens || snap.TokensCached*2 != snap.TokensIn {
				t.Error("partial token update")
			}
		})
	}
	wg.Wait()
	last := s.Snapshot()
	if *first.CacheByBackend["a"].CachedPromptTokens != 5 || *last.CacheByBackend["a"].CachedPromptTokens != 255 || *last.CacheByBackend["b"].CachedPromptTokens != 250 {
		t.Fatal("cache counts changed across snapshots or backends")
	}
}
