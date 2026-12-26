package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"elida/internal/session"
)

func killScopeStore(t *testing.T, db int, prefix string) *session.RedisStore {
	t.Helper()
	addr := getRedisAddr()
	s, err := session.NewRedisStore(session.RedisConfig{Addr: addr, DB: db, KeyPrefix: prefix}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		c := redis.NewClient(&redis.Options{Addr: addr, DB: db})
		defer c.Close()
		_ = c.Del(context.Background(), prefix+"same", prefix+"barrier", prefix+"_index", prefix+migrationSuffix).Err()
	})
	return s
}

func awaitRemoteStop(t *testing.T, live *session.Session) {
	t.Helper()
	select {
	case <-live.KillChan():
	case <-time.After(3 * time.Second):
		t.Fatal("current session did not receive the remote kill")
	}
}

// Redis delivers messages in order. A later kill on this subscription
// establishes that any earlier notification has already been processed.
func assertStillLive(t *testing.T, replica, issuer *session.RedisStore, live *session.Session) {
	t.Helper()
	sentinel := session.NewManager(replica, time.Minute).GetOrCreate("barrier", "backend", "")
	if sentinel == nil || !session.NewManager(issuer, time.Minute).Kill("barrier") {
		t.Fatal("barrier kill failed")
	}
	awaitRemoteStop(t, sentinel)
	select {
	case <-live.KillChan():
		t.Error("notification stopped a different deployment or session generation")
	default:
	}
}

func TestRedisKillScopedToDeployment(t *testing.T) {
	skipIfNoRedis(t)
	for _, scope := range []string{"prefix", "db"} {
		t.Run(scope, func(t *testing.T) {
			prefix := "elida:test:" + uuid.NewString() + ":"
			otherDB, otherPrefix := 0, prefix
			if scope == "prefix" {
				otherPrefix = "elida:other:" + uuid.NewString() + ":"
			} else {
				otherDB = 1
			}
			issuer := killScopeStore(t, 0, prefix)
			replica := killScopeStore(t, 0, prefix)
			other := killScopeStore(t, otherDB, otherPrefix)
			otherIssuer := killScopeStore(t, otherDB, otherPrefix)

			// Identical start times rule out a false pass from generation filtering.
			original := session.NewSession("same", "backend", "")
			otherSession := session.NewSession("same", "backend", "")
			otherSession.StartTime = original.StartTime
			issuer.Put(original)
			otherIssuer.Put(otherSession)
			target, ok := replica.Get("same")
			if !ok {
				t.Fatal("missing target")
			}
			unrelated, ok := other.Get("same")
			if !ok {
				t.Fatal("missing independent session")
			}
			if !session.NewManager(issuer, time.Minute).Terminate("same") {
				t.Fatal("termination failed")
			}
			awaitRemoteStop(t, target)
			assertStillLive(t, other, otherIssuer, unrelated)
		})
	}
}

func TestRedisKillRequiresResumeCount(t *testing.T) {
	skipIfNoRedis(t)
	prefix := "elida:test:" + uuid.NewString() + ":"
	issuer := killScopeStore(t, 0, prefix)
	replica := killScopeStore(t, 0, prefix)
	live := session.NewManager(replica, time.Minute).GetOrCreate("same", "backend", "")
	if live == nil {
		t.Fatal("missing session")
	}

	// Missing resume_count must not be interpreted as the first generation.
	client := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer client.Close()
	topic := fmt.Sprintf("elida:kill:v2:0:%x", prefix)
	payload := fmt.Sprintf(`{"id":"same","start_time":%q}`, live.StartTime.Format(time.RFC3339Nano))
	if n, err := client.Publish(t.Context(), topic, payload).Result(); err != nil || n != 2 {
		t.Fatalf("incomplete notice reached %d subscribers: %v", n, err)
	}
	assertStillLive(t, replica, issuer, live)
}

type delayedKillPublisher struct {
	*session.RedisStore
	beforePublish func()
}

func (s *delayedKillPublisher) PublishKill(sess *session.Session) error {
	s.beforePublish()
	return s.RedisStore.PublishKill(sess)
}

func TestRedisKillScopedToLifetime(t *testing.T) {
	skipIfNoRedis(t)
	for _, scenario := range []string{"resumed", "recreated"} {
		t.Run(scenario, func(t *testing.T) {
			prefix := "elida:test:" + uuid.NewString() + ":"
			issuer := killScopeStore(t, 0, prefix)
			replica := killScopeStore(t, 0, prefix)
			proxy := session.NewManager(replica, time.Minute)
			old := proxy.GetOrCreate("same", "backend", "")
			if old == nil {
				t.Fatal("missing initial session")
			}
			var next *session.Session
			control := session.NewManager(issuer, time.Minute)
			delayed := &delayedKillPublisher{issuer, func() {
				if scenario == "resumed" {
					if !control.Resume("same") {
						t.Fatal("resume failed")
					}
				} else {
					issuer.Delete("same")
				}
				next = proxy.GetOrCreate("same", "backend", "")
				if next == nil {
					t.Fatal("missing replacement")
				}
			}}
			if !session.NewManager(delayed, time.Minute).Kill("same") {
				t.Fatal("delayed kill failed")
			}
			awaitRemoteStop(t, old)
			assertStillLive(t, replica, issuer, next)
			if !control.Kill("same") {
				t.Fatal("current kill failed")
			}
			awaitRemoteStop(t, next)
		})
	}
}

func TestRedisKillPreservesLegacyID(t *testing.T) {
	skipIfNoRedis(t)
	prefix := "elida:test:" + uuid.NewString() + ":"
	issuer := killScopeStore(t, 0, prefix)
	replica := killScopeStore(t, 0, prefix)
	client := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer client.Close()

	// Legacy keys kept the original bytes even when JSON replaced them.
	// Give a valid sibling the same start time to test the ID alone.
	const legacy = "idle\xff"
	sibling := string([]rune(legacy))
	defer client.Del(t.Context(), prefix+legacy, prefix+sibling)
	issuer.Put(session.NewSession(sibling, "backend", ""))
	raw, err := client.Get(t.Context(), prefix+sibling).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(t.Context(), prefix+legacy, raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	target, ok := replica.Get(legacy)
	if !ok || target.ID != legacy {
		t.Fatal("missing legacy session")
	}
	other, ok := replica.Get(sibling)
	if !ok || !other.StartTime.Equal(target.StartTime) {
		t.Fatal("missing sibling with matching start time")
	}
	notice, ok := issuer.Get(legacy)
	if !ok {
		t.Fatal("missing session on issuer")
	}
	notice.SetState(session.Killed)
	if err := issuer.PublishKill(notice); err != nil {
		t.Fatal(err)
	}
	assertStillLive(t, replica, issuer, other)
	select {
	case <-target.KillChan():
	default:
		t.Fatal("legacy session missed its kill")
	}
}
