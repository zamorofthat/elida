package integration

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"elida/internal/session"
)

// Local Redis is optional. An explicit test address requires a working service.
func skipIfNoRedis(t *testing.T) {
	addr := getRedisAddr()

	client := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		if os.Getenv("REDIS_ADDR") != "" {
			t.Fatalf("configured Redis service unavailable: %v", err)
		}
		t.Skip("Redis not available, skipping test")
	}
}

func getRedisAddr() string {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	return addr
}

func newTestRedisStore(t *testing.T) *session.RedisStore {
	addr := getRedisAddr()

	store, err := session.NewRedisStore(session.RedisConfig{
		Addr:      addr,
		KeyPrefix: "elida:integration-test:",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("failed to create Redis store: %v", err)
	}

	// Clean up test keys before and after
	cleanupTestKeys(t, addr)
	t.Cleanup(func() {
		cleanupTestKeys(t, addr)
		store.Close()
	})

	return store
}

func cleanupTestKeys(_ *testing.T, addr string) {
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()

	ctx := context.Background()
	keys, _ := client.Keys(ctx, "elida:integration-test:*").Result()
	if len(keys) > 0 {
		client.Del(ctx, keys...)
	}
}

func TestRedisStore_BasicOperations(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	// Test Put and Get
	sess := session.NewSession("redis-basic-test", "http://backend", "127.0.0.1")
	sess.AddBytes(100, 200)

	store.Put(sess)

	retrieved, ok := store.Get("redis-basic-test")
	if !ok {
		t.Fatal("expected to find session")
	}
	if retrieved.ID != sess.ID {
		t.Errorf("expected ID %s, got %s", sess.ID, retrieved.ID)
	}
	if retrieved.BytesIn != 100 {
		t.Errorf("expected BytesIn 100, got %d", retrieved.BytesIn)
	}
	if retrieved.BytesOut != 200 {
		t.Errorf("expected BytesOut 200, got %d", retrieved.BytesOut)
	}
}

func TestRedisStore_GetNotFound(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	_, ok := store.Get("nonexistent-session")
	if ok {
		t.Error("expected session not to be found")
	}
}

func TestRedisStore_Delete(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	sess := session.NewSession("delete-test", "http://backend", "127.0.0.1")
	store.Put(sess)
	store.Delete("delete-test")

	_, ok := store.Get("delete-test")
	if ok {
		t.Error("expected session to be deleted")
	}
}

func TestRedisStore_List(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	sess1 := session.NewSession("list-1", "http://backend", "127.0.0.1")
	sess2 := session.NewSession("list-2", "http://backend", "127.0.0.1")
	sess3 := session.NewSession("list-3", "http://backend", "127.0.0.1")
	sess3.SetState(session.Completed)

	store.Put(sess1)
	store.Put(sess2)
	store.Put(sess3)

	// List all
	all := store.List(nil)
	if len(all) != 3 {
		t.Errorf("expected 3 sessions, got %d", len(all))
	}

	// List active only
	active := store.List(session.ActiveFilter)
	if len(active) != 2 {
		t.Errorf("expected 2 active sessions, got %d", len(active))
	}
}

func TestRedisStore_Count(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	sess1 := session.NewSession("count-1", "http://backend", "127.0.0.1")
	sess2 := session.NewSession("count-2", "http://backend", "127.0.0.1")
	sess2.SetState(session.Killed)

	store.Put(sess1)
	store.Put(sess2)

	if count := store.Count(nil); count != 2 {
		t.Errorf("expected count 2, got %d", count)
	}

	if count := store.Count(session.ActiveFilter); count != 1 {
		t.Errorf("expected active count 1, got %d", count)
	}
}

func TestRedisStore_SessionState(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	sess := session.NewSession("state-test", "http://backend", "127.0.0.1")
	store.Put(sess)

	// Update state
	sess.SetState(session.Killed)
	store.Put(sess)

	// Retrieve and verify
	retrieved, _ := store.Get("state-test")
	if retrieved.GetState() != session.Killed {
		t.Errorf("expected state Killed, got %s", retrieved.GetState())
	}
}

func TestRedisStore_Metadata(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	sess := session.NewSession("metadata-test", "http://backend", "127.0.0.1")
	sess.SetMetadata("key1", "value1")
	sess.SetMetadata("key2", "value2")
	store.Put(sess)

	retrieved, _ := store.Get("metadata-test")
	if retrieved.Metadata["key1"] != "value1" {
		t.Error("metadata key1 mismatch")
	}
	if retrieved.Metadata["key2"] != "value2" {
		t.Error("metadata key2 mismatch")
	}
}

func TestRedisStore_KillPersistsAcrossRestart(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	// Create manager and session
	manager := session.NewManager(store, 5*time.Minute)
	manager.GetOrCreate("restart-kill-test", "http://backend", "127.0.0.1")

	// Kill the session
	manager.Kill("restart-kill-test")

	// Simulate restart: create new manager with same store
	manager2 := session.NewManager(store, 5*time.Minute)

	// Try to reuse the killed session - should return nil
	sess := manager2.GetOrCreate("restart-kill-test", "http://backend", "127.0.0.1")
	if sess != nil {
		t.Error("expected killed session to be rejected after simulated restart")
	}
}

func TestRedisStore_KilledStateLoadsCorrectly(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	// Create and kill a session
	sess := session.NewSession("load-killed", "http://backend", "127.0.0.1")
	sess.Kill()
	store.Put(sess)

	// Create a new store instance to simulate fresh load
	store2, err := session.NewRedisStore(session.RedisConfig{
		Addr:      getRedisAddr(),
		KeyPrefix: "elida:integration-test:",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("failed to create second Redis store: %v", err)
	}
	defer store2.Close()

	// Retrieve from Redis
	retrieved, ok := store2.Get("load-killed")
	if !ok {
		t.Fatal("expected to find session")
	}

	// Verify state
	if retrieved.GetState() != session.Killed {
		t.Errorf("expected state Killed, got %s", retrieved.GetState())
	}

	// Verify kill channel is closed
	select {
	case <-retrieved.KillChan():
		// Expected - channel should be closed for killed session
	default:
		t.Error("expected kill channel to be closed for killed session")
	}
}

func TestRedisStore_KillChannel(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)

	sess := session.NewSession("kill-chan-test", "http://backend", "127.0.0.1")
	store.Put(sess)

	// Load the stored lifetime before listening for remote notifications.
	live, ok := store.Get(sess.ID)
	if !ok {
		t.Fatal("missing stored session")
	}
	killChan := live.KillChan()

	// Verify it's not closed
	select {
	case <-killChan:
		t.Error("kill channel should not be closed yet")
	default:
		// Expected
	}

	// Publish kill via the store's method
	if err := store.PublishKill(sess); err != nil {
		t.Fatal(err)
	}
	select {
	case <-killChan:
	case <-time.After(2 * time.Second):
		t.Fatal("kill notification was accepted but never processed")
	}
}

func TestRedisStore_ShadowAndAccountingSurviveRoundTrip(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	manager := session.NewManager(store, 5*time.Minute)

	sess := manager.GetOrCreate("redis-parity-1", "http://backend", "127.0.0.1")
	sess.TouchAndRecord(10, "b1")
	sess.AddTokens(7, 9)
	sess.RecordToolCall("bash", "function", "req-1", `{"cmd":"SENTINEL-ARG"}`)
	sess.RecordSemanticShadow(session.SemanticShadow{DecisionID: "d1", Signal: "injection", Probability: 0.4, Model: "m"})
	sess.RecordCorrelationShadow(session.CorrelationShadow{MatchID: "m1", Rule: "r", EventIDs: []string{"d1"}})
	sess.RecordMessage("user", "SENTINEL-MSG", "b1")
	manager.Persist(sess)

	got, ok := store.Get("redis-parity-1")
	if !ok {
		t.Fatal("expected to find session")
	}
	if in, out := got.GetTokens(); in != 7 || out != 9 {
		t.Errorf("tokens = %d/%d", in, out)
	}
	if got.GetBackendsUsed()["b1"] != 1 {
		t.Errorf("backends used = %v", got.GetBackendsUsed())
	}
	if s := got.GetSemanticShadow(); len(s) != 1 || s[0].DecisionID != "d1" {
		t.Errorf("semantic shadow = %+v", s)
	}
	if c := got.GetCorrelationShadow(); len(c) != 1 || c[0].MatchID != "m1" {
		t.Errorf("correlation shadow = %+v", c)
	}
	if h := got.GetToolCallHistory(); len(h) != 1 || h[0].ToolName != "bash" || h[0].Arguments != nil {
		t.Errorf("tool history = %+v, want the content-free projection", h)
	}
	if len(got.GetMessages()) != 0 {
		t.Error("conversation content must not reach Redis")
	}

	client := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer client.Close()
	raw, err := client.Get(context.Background(), "elida:integration-test:redis-parity-1").Result()
	if err != nil {
		t.Fatalf("raw get: %v", err)
	}
	if strings.Contains(raw, "SENTINEL") {
		t.Errorf("content reached the Redis blob: %s", raw)
	}
}

func TestRedisStore_ResumeApprovalTracksKillGeneration(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	first := session.NewManager(store, time.Minute)
	second := session.NewManager(store, time.Minute)
	const id = "redis-review"
	stale := first.GetOrCreate(id, "backend", "client")
	if !first.Kill(id) {
		t.Fatal("first kill failed")
	}
	// Another controller resumes and kills the same session during review.
	resumed, err := first.ResumeWithCheck(id, func(start time.Time, count uint64) error {
		if !start.Equal(stale.StartTime) || count != 0 || !second.Resume(id) || !second.Kill(id) {
			t.Fatal("could not advance the kill generation")
		}
		return nil
	})
	if resumed || !errors.Is(err, session.ErrSessionChanged) {
		t.Fatalf("stale approval: resumed=%v err=%v", resumed, err)
	}
	first.Persist(stale)
	resumed, err = first.ResumeWithCheck(id, func(start time.Time, count uint64) error {
		if !start.Equal(stale.StartTime) || count != 1 {
			t.Fatalf("wrong kill identity after a late write: %v/%d", start, count)
		}
		return nil
	})
	if !resumed || err != nil {
		t.Fatalf("fresh approval: resumed=%v err=%v", resumed, err)
	}
}

func TestRedisStore_PersistKeepsAKillAndTerminate(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	manager := session.NewManager(store, 5*time.Minute)

	sess := manager.GetOrCreate("redis-parity-kill", "http://backend", "127.0.0.1")
	manager.Terminate("redis-parity-kill")
	sess.AddTokens(1, 1) // the in-flight request finishes after the terminate
	manager.Persist(sess)

	got, ok := store.Get("redis-parity-kill")
	if !ok {
		t.Fatal("expected to find session")
	}
	if got.GetState() != session.Killed || !got.IsTerminated() {
		t.Errorf("state = %s terminated = %v; a terminated session must stay terminated (and unresumable) across Redis", got.GetState(), got.IsTerminated())
	}
	if !sess.IsActive() {
		t.Errorf("Persist must not change the live request's session: state = %s", sess.GetState())
	}
	if manager.Resume("redis-parity-kill") {
		t.Error("a terminated session must not resume")
	}
}

func TestRedisStore_SessionEndRecordIsCompleteUnderRedis(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	manager := session.NewManager(store, 5*time.Minute)

	var gotIn, gotOut int64
	var gotShadows, gotCorrelation int
	manager.SetSessionEndCallback(func(s *session.Session) {
		gotIn, gotOut = s.GetTokens()
		gotShadows = len(s.GetSemanticShadow())
		gotCorrelation = len(s.GetCorrelationShadow())
	})

	sess := manager.GetOrCreate("redis-parity-end", "http://backend", "127.0.0.1")
	sess.AddTokens(3, 4)
	sess.RecordSemanticShadow(session.SemanticShadow{DecisionID: "d1"})
	sess.RecordCorrelationShadow(session.CorrelationShadow{MatchID: "m1"})
	manager.Persist(sess)
	manager.Kill("redis-parity-end") // exports the end-of-session record from a fresh read

	if gotIn != 3 || gotOut != 4 || gotShadows != 1 || gotCorrelation != 1 {
		t.Fatalf("end-of-session record saw tokens %d/%d, %d shadows, %d matches", gotIn, gotOut, gotShadows, gotCorrelation)
	}
}

func TestRedisConcurrentCachePersistence(t *testing.T) {
	skipIfNoRedis(t)
	first := newTestRedisStore(t)
	second := newTestRedisStore(t)
	managers := []*session.Manager{session.NewManager(first, time.Minute), session.NewManager(second, time.Minute)}
	const count = 12
	copies := make([]*session.Session, count)
	for i := range copies {
		copies[i] = managers[i%2].GetOrCreate("cache", "a", "")
	}
	if tight, err := managers[0].RequireSessionCache(copies[0], true); err != nil || !tight {
		t.Fatalf("escalation failed: %v", err)
	}
	if tight, err := managers[1].RequireSessionCache(copies[1], false); err != nil || !tight {
		t.Fatalf("escalation not visible: %v", err)
	}
	done := make(chan struct{}, count)
	for i, s := range copies {
		go func() {
			s.RecordReply("a", 10, 2, new(int64(4)))
			s.RecordCacheRoute(session.CacheRoute{Backend: "a", Reason: "session"})
			managers[i%2].Persist(s)
			managers[i%2].Persist(s)
			done <- struct{}{}
		}()
	}
	for range copies {
		<-done
	}
	got, ok := first.Get("cache")
	if !ok || !got.RequireSessionCache(false) {
		t.Fatal("cache escalation lost")
	}
	c := got.CacheByBackend["a"]
	if got.TokensIn != 10*count || got.TokensOut != 2*count || got.TokensCached != 4*count || c.Responses != count || len(c.Routes) != count {
		t.Fatalf("in=%d out=%d cached=%d responses=%d routes=%d", got.TokensIn, got.TokensOut, got.TokensCached, c.Responses, len(c.Routes))
	}
}

func TestRedisConcurrentCacheCreation(t *testing.T) {
	skipIfNoRedis(t)
	stores := []*session.RedisStore{newTestRedisStore(t), newTestRedisStore(t)}
	const n = 12
	start := make(chan struct{})
	done := make(chan bool, n)
	for i := range n {
		m := session.NewManager(stores[i%2], time.Minute)
		go func() {
			<-start
			s := m.GetOrCreate("first", "a", "")
			if s == nil {
				done <- false
				return
			}
			s.RecordReply("a", 1, 0, nil)
			m.Persist(s)
			done <- true
		}()
	}
	close(start)
	for range n {
		if !<-done {
			t.Error("lost first request")
		}
	}
	got, ok := stores[0].Get("first")
	if !ok || got.TokensIn != n {
		t.Error("concurrent first requests lost accounting")
	}
}

func TestRedisStore_Agreement(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	m := session.NewManager(store, time.Minute)
	m.EnableTermsObservation()
	s := m.GetOrCreate("conversation", "demo", "local")
	stale, _ := m.Get(s.ID)
	offer := session.Terms{Model: "demo", Tools: map[string]string{"read": "schema"}}
	m.ObserveTerms(s, offer, offer)
	m.Persist(stale)
	got, ok := store.Get(s.ID)
	if !ok || got.Agreement == nil || got.Agreement.Hash != s.Agreement.Hash || got.Agreement.Tools["read"] != "schema" {
		t.Fatal("agreement lost on Redis round trip")
	}
}

func TestRedisStore_OutcomeLifecycle(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	s := session.NewSession("team:run", "backend", "client")
	get := func() *session.Session {
		t.Helper()
		current, err := store.GetContext(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	if get() != nil {
		t.Fatal("unexpected live session")
	}
	store.Put(s)
	s.Kill()
	store.Put(s)
	if !get().MatchesOutcome(s.StartTime) {
		t.Fatal("missing first ended session")
	}
	if !s.Resume() {
		t.Fatal("could not resume")
	}
	store.Put(s)
	s.Kill()
	store.Put(s)
	if get().MatchesOutcome(s.StartTime) {
		t.Fatal("ambiguous resumed run eligible for an outcome")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.GetContext(canceled, s.ID); err == nil {
		t.Fatal("failed lookup indistinguishable from missing session")
	}
}

func TestRedisWebSocketSavesPreserveHTTPState(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	m := session.NewManager(store, time.Minute)
	const id = "team:conversation"
	socket, err := m.AcquireWithClient(id, "primary", "", "team")
	if err != nil || socket == nil {
		t.Fatalf("upgrade: %v", err)
	}
	if initial, ok := store.Get(id); !ok || initial.Metadata["client"] != "team" {
		t.Fatal("client missing before the first socket save")
	}
	socket.SetWebSocket()
	socket.Touch()
	end := m.TrackRequest(socket)

	httpReq := m.GetOrCreate(id, "primary", "")
	httpReq.SetPinnedBackend("fallback")
	httpReq.RecordToolCall("read", "function", "req-1", "")
	httpReq.SetMetadata("http", "kept")
	httpReq.AddTokens(7, 9)
	m.Persist(httpReq)
	socket.AddFrame(session.FrameBinary, 12, session.FrameInbound)
	m.Persist(socket)
	check := func(wantPin string, frames int64, calls int) {
		t.Helper()
		current, ok := store.Get(id)
		if !ok {
			t.Fatal("session disappeared")
		}
		s := current.Snapshot()
		if current.GetPinnedBackend() != wantPin || len(s.ToolCallHistory) != calls || s.ToolCalls != calls || s.Metadata["http"] != "kept" {
			t.Errorf("HTTP state lost: pin=%q history=%d calls=%d metadata=%v", current.GetPinnedBackend(), len(s.ToolCallHistory), s.ToolCalls, s.Metadata)
		}
		if !s.IsWebSocket || s.FrameCount != frames || s.BinaryFrames != 1 || s.TextFrames != frames-1 || s.BytesIn != 12 || s.BytesOut != (frames-1)*5 || s.RequestCount != 1 || s.TokensIn != 7 || s.TokensOut != 9 || s.Metadata["client"] != "team" {
			t.Errorf("incorrect merged counters: frames=%d bytes=%d/%d requests=%d tokens=%d/%d", s.FrameCount, s.BytesIn, s.BytesOut, s.RequestCount, s.TokensIn, s.TokensOut)
		}
	}
	check("fallback", 1, 1)
	// An HTTP copy loaded after a socket save inherits the durable flag,
	// but must still be able to update HTTP state.
	next := m.GetOrCreate(id, "fallback", "")
	next.SetPinnedBackend("")
	next.RecordToolCall("write", "function", "req-2", "")
	socket.AddFrame(session.FrameText, 5, session.FrameOutbound)
	m.Persist(socket)
	m.Persist(next)
	check("", 2, 2)
	end()
	check("", 2, 2)
}
