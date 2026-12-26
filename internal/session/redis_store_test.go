package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisTTLForKilledSession(t *testing.T) {
	store := &RedisStore{ttl: 10 * time.Minute}
	// The hour is the one in the stored timestamp, even when a replica
	// runs in another time zone or the offset isn't a whole number of hours.
	end := time.Date(2026, 12, 23, 10, 12, 30, 0, time.FixedZone("UTC+0530", 19800))
	for _, tc := range []struct {
		name                    string
		mode                    KillBlockMode
		duration, elapsed, want time.Duration
	}{
		{"permanent", KillBlockPermanent, 0, 0, 0},
		{"remaining duration", KillBlockDuration, 30 * time.Minute, 12 * time.Minute, 18 * time.Minute},
		{"next hour", KillBlockUntilHourChange, 0, 2 * time.Minute, 45*time.Minute + 30*time.Second},
		{"near hour boundary", KillBlockUntilHourChange, 0, 46 * time.Minute, 10 * time.Minute},
		{"expired duration", KillBlockDuration, 30 * time.Minute, 31 * time.Minute, 10 * time.Minute},
		{"legacy without mode", "", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &sessionData{State: Killed, EndTime: &end, KillBlockMode: tc.mode, KillBlockDuration: tc.duration}
			got := store.ttlFor(d, end.Add(tc.elapsed))
			if got != tc.want {
				t.Errorf("TTL = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRedisTTLDoesNotRoundDownBlock(t *testing.T) {
	store := &RedisStore{ttl: 10 * time.Minute}
	now := time.Now()
	d := &sessionData{State: Killed, EndTime: &now, KillBlockMode: KillBlockDuration, KillBlockDuration: 30*time.Minute + time.Nanosecond}
	if got := store.ttlFor(d, now); got != 30*time.Minute+time.Millisecond {
		t.Errorf("TTL = %v, want 30m plus one full millisecond", got)
	}
}

func TestConfiguredKillBlockSurvivesNewManager(t *testing.T) {
	store := NewCopyStore()
	before := NewManagerWithKillBlock(store, 5*time.Minute, KillBlockConfig{Mode: KillBlockPermanent})
	const id = "configured-kill"
	if before.GetOrCreate(id, "http://backend", "127.0.0.1") == nil || !before.Kill(id) {
		t.Fatal("configured kill failed")
	}
	after := NewManagerWithKillBlock(store, 5*time.Minute, KillBlockConfig{Mode: KillBlockDuration, Duration: time.Nanosecond})
	after.retentionPeriod = 0
	after.cleanup()
	if after.GetOrCreate(id, "http://backend", "127.0.0.1") != nil {
		t.Fatal("cleanup on a second manager discarded a configured permanent block")
	}
}

// A GET of the active record can finish decoding after another goroutine
// has killed it. An old read is not a resume.
func TestRedisStaleReadCannotReopenKillSignal(t *testing.T) {
	store := &RedisStore{killChans: make(map[string]*redisKillSignal)}
	active := sessionData{ID: "stale", StartTime: time.Now(), State: Active}
	first := store.sessionFromData(&active)
	first.Kill()
	stale := store.sessionFromData(&active)
	select {
	case <-stale.KillChan():
	default:
		t.Fatal("an older read reopened a killed session")
	}

	resumed := active
	resumed.ResumeCount = 1
	current := store.sessionFromData(&resumed)
	lateKill := active
	lateKill.State = Killed
	store.sessionFromData(&lateKill)
	select {
	case <-current.KillChan():
		t.Fatal("a prior kill canceled the resumed session")
	default:
	}
}

func TestRedisFirstLoadKeepsExistingKillListener(t *testing.T) {
	// Registering a local listener must work even when Redis is unavailable.
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	store := &RedisStore{client: client, killChans: make(map[string]*redisKillSignal)}
	ch := store.GetKillChan("existing")
	active := store.sessionFromData(&sessionData{ID: "existing", State: Active, StartTime: time.Now()})
	select {
	case <-ch:
		t.Fatal("registering or loading the session signaled a kill")
	default:
	}
	active.Kill()
	select {
	case <-ch:
	default:
		t.Fatal("listener did not observe the kill")
	}
}

// Intercept only the Redis command reply. In particular, Redis can accept
// PUBLISH with no command error while reporting zero subscribers.
type publishReply int64

func (p publishReply) DialHook(next redis.DialHook) redis.DialHook { return next }
func (p publishReply) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (p publishReply) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() != "publish" {
			return next(ctx, cmd)
		}
		result, ok := cmd.(*redis.IntCmd)
		if !ok {
			return errors.New("unexpected PUBLISH reply type")
		}
		result.SetVal(int64(p))
		return nil
	}
}

func TestRedisPublishRequiresSubscriber(t *testing.T) {
	for _, n := range []int64{0, 1, 3} {
		client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
		client.AddHook(publishReply(n))
		store := &RedisStore{client: client, killTopic: "test"}
		err := store.PublishKill(NewSession("s", "backend", ""))
		_ = client.Close()
		if (err == nil) != (n > 0) {
			t.Errorf("PUBLISH reported %d subscribers, got error %v", n, err)
		}
	}
}

func TestRedisPublishTransportFailure(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	store := &RedisStore{client: client, killTopic: "test"}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishKill(NewSession("s", "backend", "")); !errors.Is(err, redis.ErrClosed) {
		t.Fatalf("lost Redis publish error: %v", err)
	}
}
