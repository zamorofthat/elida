package session

import (
	"sync"
	"testing"
	"time"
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

func TestOverlappingCacheWrites(t *testing.T) {
	store := NewCopyStore()
	m := NewManager(store, time.Minute)
	early := m.GetOrCreate("s", "a", "")
	late := m.GetOrCreate("s", "a", "")
	late.RequireSessionCache(true)
	late.RecordReply("a", 55, 1, new(int64(15)))
	late.RecordCacheRoute(CacheRoute{Backend: "a", Reason: "spill"})
	m.Persist(late)
	early.RecordReply("a", 10, 2, new(int64(5)))
	early.RecordCacheRoute(CacheRoute{Backend: "a", Reason: "session"})
	m.Persist(early)
	m.Persist(early)
	got, _ := store.Get("s")
	if !got.RequireSessionCache(false) {
		t.Error("session isolation regressed")
	}
	c := got.CacheByBackend["a"]
	if got.TokensIn != 65 || got.TokensOut != 3 || got.TokensCached != 20 || c.Responses != 2 || c.ReportedPromptTokens != 65 || len(c.Routes) != 2 || *c.CachedPromptTokens != 20 {
		t.Fatalf("tokens %d/%d, cache %+v", got.TokensIn, got.TokensOut, c)
	}
}

func TestCacheRouteMergeAfterWrap(t *testing.T) {
	store := NewCopyStore()
	m := NewManager(store, time.Minute)
	s := m.GetOrCreate("s", "a", "")
	for i := range 140 {
		s.RecordCacheRoute(CacheRoute{Backend: "a", PromptTokens: int64(i)})
		if i == 25 || i == 97 {
			m.Persist(s)
		}
	}
	m.Persist(s)
	m.Persist(s)
	saved, _ := store.Get("s")
	c := saved.CacheByBackend["a"]
	if len(c.Routes) != 64 || c.Dropped != 76 || c.Routes[0].PromptTokens != 76 || c.Routes[63].PromptTokens != 139 {
		t.Fatalf("invalid history: %d routes, %d dropped", len(c.Routes), c.Dropped)
	}
}

func TestCacheIsolationRejectsStaleInstance(t *testing.T) {
	store := NewCopyStore()
	m := NewManager(store, time.Minute)
	stale := m.GetOrCreate("s", "a", "")
	store.Delete("s")
	fresh := m.GetOrCreate("s", "a", "")
	if _, err := m.RequireSessionCache(stale, true); err == nil {
		t.Fatal("stale instance authorized")
	}
	if tight, err := m.RequireSessionCache(fresh, false); err != nil || tight {
		t.Fatal("escalation crossed session instances")
	}
}
