package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"elida/internal/session"
)

// Seed v0.36.0 wire records directly. Using the current store to write
// them would already apply the correct TTL and hide upgrade regressions.
func TestRedisLegacyKillUpgrade(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	base := "elida:migration:" + uuid.NewString() + ":"
	prefix := base + "t*?[x]\\:"
	cfg := session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}
	index := prefix + "_index"
	defer c.Del(ctx, index, prefix+migrationSuffix)
	end := time.Now().UTC().Add(-7 * time.Minute).Truncate(time.Millisecond).Add(time.Nanosecond)
	const normal = 5*time.Minute + time.Second
	records := []struct {
		id                  string
		state               session.State
		mode                string
		duration, ttl, want time.Duration
	}{
		{"permanent", session.Killed, "permanent", 0, normal, -1},
		{"terminated", session.Killed, "permanent", 0, normal, -1},
		{"implicit", session.Killed, "", 0, normal, -1},
		{"unindexed", session.Killed, "permanent", 0, normal, -1},
		{"timed", session.Killed, "duration", 30 * time.Minute, normal, 23 * time.Minute},
		{"short", session.Killed, "duration", 8 * time.Minute, normal, normal},
		{"expired", session.Killed, "duration", time.Minute, normal, normal},
		{"active", session.Active, "", 0, normal, normal},
		{"completed", session.Completed, "", 0, normal, normal},
		{"persistent", session.Killed, "duration", 30 * time.Minute, 0, -1},
	}
	values := make(map[string]string)
	for _, r := range records {
		doc := map[string]any{"id": r.id, "state": r.state, "start_time": end.Add(-time.Minute),
			"terminated": r.id == "terminated", "extra": "preserve unknown fields"}
		if r.state != session.Active {
			doc["end_time"] = end
		}
		if r.mode != "" {
			doc["kill_block_mode"], doc["kill_block_duration"] = r.mode, r.duration
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		key := prefix + r.id
		values[key] = string(raw)
		if err := c.Set(ctx, key, raw, r.ttl).Err(); err != nil {
			t.Fatal(err)
		}
		defer c.Del(ctx, key)
		if r.id != "unindexed" {
			if err := c.SAdd(ctx, index, r.id).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A naive SCAN MATCH prefix+"*" would select this other tenant.
	neighbor := base + "teamx:permanent"
	if err := c.Set(ctx, neighbor, values[prefix+"permanent"], normal).Err(); err != nil {
		t.Fatal(err)
	}
	defer c.Del(ctx, neighbor)
	for range 2 {
		store, err := session.NewRedisStore(cfg, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		// Check before anyone reads or writes a session through the store.
		for _, r := range records {
			key := prefix + r.id
			got, err := c.PTTL(ctx, key).Result()
			if err != nil {
				t.Fatal(err)
			}
			if (r.want == -1 && got != -1) || (r.want > 0 && (got < r.want-5*time.Second || got > r.want+time.Second)) {
				t.Errorf("%s: TTL %v, want %v", r.id, got, r.want)
			}
			if val, err := c.Get(ctx, key).Result(); err != nil || val != values[key] {
				t.Errorf("%s: migration changed the stored document, err=%v", r.id, err)
			}
		}
		if got, err := c.PTTL(ctx, neighbor).Result(); err != nil || got <= 0 {
			t.Fatalf("other tenant's expiry changed: %v, %v", got, err)
		}
		m := session.NewManager(store, time.Second)
		if m.GetOrCreate("permanent", "backend", "") != nil || m.Resume("terminated") {
			t.Fatal("lost kill or termination after upgrade")
		}
	}
}

func TestRedisLegacyMigrationReadError(t *testing.T) {
	skipIfNoRedis(t)
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	cfg := session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: "elida:migration:" + uuid.NewString() + ":"}
	key := cfg.KeyPrefix + "broken"
	if err := c.Set(t.Context(), key, "{", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	defer c.Del(t.Context(), key)
	if store, err := session.NewRedisStore(cfg, time.Minute); err == nil {
		store.Close()
		t.Fatal("accepted an unreadable session during upgrade")
	}
	if err := c.Set(t.Context(), key, `{"id":"broken","state":2,"kill_block_mode":"permanent"}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	defer c.Del(t.Context(), cfg.KeyPrefix+"_index", cfg.KeyPrefix+migrationSuffix)
	store, err := session.NewRedisStore(cfg, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if ttl, err := c.PTTL(t.Context(), key).Result(); err != nil || ttl != -1 {
		t.Fatalf("expiry after repair: %v, err=%v", ttl, err)
	}
}

func TestRedisLegacyConcurrentStartup(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	prefix := "elida:migration:" + uuid.NewString() + ":"
	cfg := session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}
	// More than one repair batch, including records without index entries.
	keys := []string{prefix + "_index"}
	defer c.Del(ctx, prefix+migrationSuffix)
	defer func() { c.Del(ctx, keys...) }()
	pipe := c.Pipeline()
	for range 140 {
		id := uuid.NewString()
		keys = append(keys, prefix+id)
		raw, err := json.Marshal(map[string]any{"id": id, "state": session.Killed, "start_time": time.Now().Add(-time.Minute),
			"end_time": time.Now(), "kill_block_mode": "permanent"})
		if err != nil {
			t.Fatal(err)
		}
		pipe.Set(ctx, prefix+id, raw, time.Minute)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	resume := strings.TrimPrefix(keys[1], prefix)
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Go(func() {
			store, err := session.NewRedisStore(cfg, time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			defer store.Close()
			if i == 0 && !session.NewManager(store, time.Minute).Resume(resume) {
				t.Error("resume failed")
			}
		})
	}
	wg.Wait()
	if n, err := c.SCard(ctx, prefix+"_index").Result(); err != nil || n != int64(len(keys)-1) {
		t.Fatalf("recovered index size %d, err=%v", n, err)
	}
	for _, key := range keys[1:] {
		ttl, err := c.PTTL(ctx, key).Result()
		if err != nil || (key == keys[1] && ttl <= 0) || (key != keys[1] && ttl != -1) {
			t.Fatalf("unexpected expiry after concurrent startup and resume: %v, err=%v", ttl, err)
		}
	}
}

const migrationSuffix = "\x00kill-ttl:v1"

func TestRedisLegacyMigrationOnce(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	prefix := "elida:migration:" + uuid.NewString() + ":"
	marker, key := prefix+migrationSuffix, prefix+"idle"
	defer c.Del(ctx, marker, key, prefix+"_index")
	cfg := session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}
	open := func() {
		t.Helper()
		store, err := session.NewRedisStore(cfg, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	open()
	if ttl, err := c.PTTL(ctx, marker).Result(); err != nil || ttl != -1 {
		t.Errorf("missing persistent completion marker, TTL %v err=%v", ttl, err)
	}
	// A second start must leave even an unreadable record alone. Its
	// contents are still checked on lookup, independent of migration.
	if err := c.Set(ctx, key, "{", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	open()
	// Restoring a pre-upgrade namespace also removes the marker.
	if err := c.Del(ctx, marker).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, key, `{"id":"someone-else","state":2}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if store, err := session.NewRedisStore(cfg, time.Minute); err == nil {
		store.Close()
		t.Fatal("accepted an unrelated session ID")
	}
	if err := c.Set(ctx, key, `{"id":"idle","state":2}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	open()
	if ttl, err := c.PTTL(ctx, key).Result(); err != nil || ttl != -1 {
		t.Fatalf("restore missed kill: %v %v", ttl, err)
	}
}

func TestRedisLegacyMigrationRetriesIndex(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	prefix := "elida:migration:" + uuid.NewString() + ":"
	index, marker := prefix+"_index", prefix+migrationSuffix
	defer c.Del(ctx, index, marker, prefix+"implicit", prefix+"longer")
	cfg := session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}
	if err := c.Set(ctx, prefix+"implicit", `{"id":"implicit","state":2}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	raw, marshalErr := json.Marshal(map[string]any{"id": "longer", "state": session.Killed, "end_time": time.Now(), "kill_block_mode": "duration", "kill_block_duration": time.Minute})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if err := c.Set(ctx, prefix+"longer", raw, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, index, "not a set", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if store, err := session.NewRedisStore(cfg, time.Minute); err == nil {
		store.Close()
		t.Fatal("accepted failed index update")
	}
	if n, err := c.Exists(ctx, marker).Result(); err != nil || n != 0 {
		t.Fatal("failed repair left a marker", n, err)
	}
	if err := c.Del(ctx, index).Err(); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewRedisStore(cfg, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := store.List(nil); len(got) != 2 {
		t.Errorf("got %d kills after retry, want 2", len(got))
	}
	if ttl, err := c.PTTL(ctx, prefix+"longer").Result(); err != nil || ttl < 59*time.Minute {
		t.Errorf("shortened TTL %v, err=%v", ttl, err)
	}
}

func TestRedisLegacySessionIDEncoding(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	prefix := "elida:migration:" + uuid.NewString() + ":"
	legacy := "old\xff\xfe"
	display := string([]rune(legacy))
	defer c.Del(ctx, prefix+migrationSuffix, prefix+"_index", prefix+legacy, prefix+display, prefix+"new\xff")
	raw, marshalErr := json.Marshal(map[string]any{"id": legacy, "state": session.Killed})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if err := c.Set(ctx, prefix+legacy, raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, prefix+display, `{"id":"old\ufffd\ufffd","state":0}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewRedisStore(session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := store.List(nil); len(got) != 1 || got[0].ID != legacy || got[0].GetState() != session.Killed {
		t.Fatal("legacy key lost its identity")
	}
	if ttl, err := c.PTTL(ctx, prefix+legacy).Result(); err != nil || ttl != -1 {
		t.Error("missed legacy kill", ttl, err)
	}
	if ttl, err := c.PTTL(ctx, prefix+display).Result(); err != nil || ttl <= 0 {
		t.Error("changed valid session", ttl, err)
	}
	if _, err := session.NewManager(store, time.Minute).Acquire("new\xff", "b", ""); err == nil {
		t.Error("accepted invalid ID")
	}
	if n, err := c.Exists(ctx, prefix+"new\xff").Result(); err != nil || n != 0 {
		t.Error("invalid ID written", n, err)
	}
}

func TestRedisLegacyTimeoutPersists(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	prefix := "elida:migration:" + uuid.NewString() + ":"
	const id = "idle\xff"
	key, sibling, index := prefix+id, prefix+string([]rune(id)), prefix+"_index"
	defer c.Del(ctx, key, sibling, index, prefix+migrationSuffix)
	start := time.Now().UTC().Add(-time.Hour)
	raw, marshalErr := json.Marshal(map[string]any{"id": id, "state": session.Active, "start_time": start, "last_activity": start})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if err := c.Set(ctx, key, raw, 5*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.SAdd(ctx, index, id).Err(); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewRedisStore(session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Write back the timed-out copy just as the manager does. The next
	// idle scan must not find another active copy of the same lifetime.
	active := store.List(session.ActiveFilter)
	if len(active) != 1 || active[0].ID != id {
		t.Fatal("legacy session missing from active index")
	}
	s := active[0]
	s.SetState(session.TimedOut)
	store.Put(s)
	if got := store.Count(session.ActiveFilter); got != 0 {
		t.Errorf("next idle scan still sees %d active sessions", got)
	}
	saved, err := store.GetContext(ctx, id)
	if err != nil || saved == nil || saved.GetState() != session.TimedOut || saved.EndTime == nil ||
		!saved.EndTime.Equal(*s.EndTime) || !saved.StartTime.Equal(start) {
		t.Errorf("timeout not persisted on the original key: %v", err)
	}
	m := session.NewManager(store, time.Minute)
	exports := 0
	m.SetSessionEndCallback(func(ended *session.Session) {
		if ended.ID != id || ended.GetState() != session.TimedOut {
			t.Error("exported the wrong session or state")
		}
		exports++
	})
	m.DrainActiveSessions()
	m.DrainActiveSessions()
	if exports != 1 {
		t.Errorf("got %d end callbacks, want 1", exports)
	}
	if _, err := m.Acquire(id, "b", ""); err == nil {
		t.Error("reused an invalid ID for a new lifetime")
	}
	if n, err := c.Exists(ctx, sibling).Result(); err != nil || n != 0 {
		t.Error("wrote a key with the replacement character", n, err)
	}

	// A stale copy must not overwrite a different record or recreate a
	// legacy key after it expires.
	other := strings.Replace(string(raw), "idle", "other", 1)
	if err := c.Set(ctx, key, other, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	store.Put(s)
	if got, err := c.Get(ctx, key).Result(); err != nil || got != other {
		t.Error("overwrote mismatched record", got, err)
	}
	if err := c.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	store.Put(s)
	if n, err := c.Exists(ctx, key).Result(); err != nil || n != 0 {
		t.Error("recreated an expired legacy key", n, err)
	}
}

func TestRedisLegacyMigrationLease(t *testing.T) {
	skipIfNoRedis(t)
	ctx := t.Context()
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	prefix := "elida:migration:" + uuid.NewString() + ":"
	marker, owner := prefix+migrationSuffix, uuid.NewString()
	defer c.Del(ctx, marker, prefix+"blocked", prefix+"_index")
	if err := c.Set(ctx, marker, owner, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, prefix+"blocked", `{"id":"blocked","state":2}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	cfg := session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix, MigrationTimeout: 100 * time.Millisecond}
	store, waitErr := session.NewRedisStore(cfg, time.Minute)
	if store != nil {
		store.Close()
		t.Fatal("served before the other replica finished")
	}
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("expected migration timeout, got %v", waitErr)
	}
	if got, err := c.Get(ctx, marker).Result(); err != nil || got != owner {
		t.Fatal("waiter changed the lease", err)
	}
	if ttl, err := c.PTTL(ctx, prefix+"blocked").Result(); err != nil || ttl <= 0 {
		t.Fatal("waiter ran migration", ttl, err)
	}
	// A crashed owner cannot leave peers waiting indefinitely.
	if err := c.PExpire(ctx, marker, 100*time.Millisecond).Err(); err != nil {
		t.Fatal(err)
	}
	cfg.MigrationTimeout = 5 * time.Second
	store, err := session.NewRedisStore(cfg, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if ttl, err := c.PTTL(ctx, prefix+"blocked").Result(); err != nil || ttl != -1 {
		t.Fatal("lost block on takeover", ttl, err)
	}
}
