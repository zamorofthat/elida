package integration

import (
	"encoding/json"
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
	defer c.Del(ctx, index)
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
	defer c.Del(t.Context(), cfg.KeyPrefix+"_index")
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
	// More than a SCAN page, including records without index entries.
	keys := []string{prefix + "_index"}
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
