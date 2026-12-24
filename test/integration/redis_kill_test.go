package integration

import (
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"elida/internal/session"
)

// Inspect the real key lifetime. A second manager rejecting the ID immediately
// after a kill would also pass if Redis deleted a permanent block in ten minutes.
func checkRedisLifetime(t *testing.T, c *redis.Client, id string, want time.Duration) {
	t.Helper()
	got, err := c.PTTL(t.Context(), "elida:integration-test:"+id).Result()
	if err != nil {
		t.Fatal(err)
	}
	if want == 0 {
		if got != -1 { // Redis PTTL returns -1 for a persistent key, -2 for a missing key.
			t.Errorf("%s: TTL = %v, want a persistent key", id, got)
		}
		return
	}
	if got < want-5*time.Second || got > want+time.Second {
		t.Errorf("%s: TTL = %v, want about %v", id, got, want)
	}
}

func TestRedisKillRetention(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()

	timed := session.KillBlockConfig{Mode: session.KillBlockDuration, Duration: 30 * time.Minute}
	permanent := session.KillBlockConfig{Mode: session.KillBlockPermanent}
	short := session.KillBlockConfig{Mode: session.KillBlockDuration, Duration: time.Minute}
	for _, tc := range []struct {
		id         string
		configured session.KillBlockConfig
		override   *session.KillBlockConfig
		terminate  bool
		wantTTL    time.Duration
	}{
		{"configured-duration", timed, nil, false, 30 * time.Minute},
		{"configured-permanent", permanent, nil, false, 0},
		{"override-permanent", timed, &permanent, false, 0},
		{"override-duration", permanent, &timed, false, 30 * time.Minute},
		{"short-override", permanent, &short, false, 10 * time.Minute},
		{"terminate", timed, nil, true, 30 * time.Minute},
	} {
		t.Run(tc.id, func(t *testing.T) {
			m := session.NewManagerWithKillBlock(store, 5*time.Minute, tc.configured)
			live := m.GetOrCreate(tc.id, "http://backend", "127.0.0.1")
			if live == nil {
				t.Fatal("session not created")
			}
			if tc.terminate {
				if !m.Terminate(tc.id) {
					t.Fatal("termination failed")
				}
			} else if !m.KillWithBlock(tc.id, tc.override) {
				t.Fatal("kill failed")
			}
			checkRedisLifetime(t, c, tc.id, tc.wantTTL)

			// A request that began before the kill finishes on a different
			// copy. Its accounting must not reset the block's Redis expiry.
			live.AddTokens(1, 1)
			m.Persist(live)
			checkRedisLifetime(t, c, tc.id, tc.wantTTL)

			// A fresh store has no local session or kill-channel state.
			peer, err := session.NewRedisStore(session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: "elida:integration-test:"}, 5*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			other := session.NewManager(peer, 5*time.Minute)
			if other.GetOrCreate(tc.id, "http://backend", "127.0.0.1") != nil {
				t.Fatal("fresh manager accepted blocked ID")
			}
			got, ok := other.Get(tc.id)
			if !ok || got.EndTime == nil {
				t.Fatal("killed session or end time missing")
			}
			want := tc.configured
			if tc.override != nil {
				want = *tc.override
			}
			mode, until := other.KillBlockStatus(got)
			if mode != want.Mode || (mode == session.KillBlockDuration && (until == nil || !until.Equal(got.EndTime.Add(want.Duration)))) {
				t.Errorf("reloaded block = %q until %v, want %+v", mode, until, want)
			}
			if tc.id == "override-permanent" {
				if !other.Terminate(tc.id) {
					t.Fatal("upgrade to termination failed")
				}
				checkRedisLifetime(t, c, tc.id, 0)
			}
		})
	}
}

// Simulate an accounting update twelve minutes into a thirty-minute
// block. A write must neither cut the block short nor restart its timer.
func TestRedisKillRetentionLateSave(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	const id = "late-save"
	m := session.NewManager(store, 5*time.Minute)
	live := m.GetOrCreate(id, "http://backend", "127.0.0.1")
	if live == nil || !m.KillWithBlock(id, &session.KillBlockConfig{Mode: session.KillBlockDuration, Duration: 30 * time.Minute}) {
		t.Fatal("kill failed")
	}
	killed, ok := m.Get(id)
	if !ok {
		t.Fatal("killed session missing")
	}
	end := time.Now().Add(-12 * time.Minute)
	killed.EndTime = &end
	store.Put(killed)
	m.Persist(live)
	checkRedisLifetime(t, c, id, 18*time.Minute)
}

func TestRedisResumeRestoresExpiry(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	c := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer c.Close()
	m := session.NewManagerWithKillBlock(store, 5*time.Minute, session.KillBlockConfig{Mode: session.KillBlockPermanent})
	const id = "resume-ttl"
	if m.GetOrCreate(id, "http://backend", "127.0.0.1") == nil || !m.Kill(id) {
		t.Fatal("kill failed")
	}
	checkRedisLifetime(t, c, id, 0)
	if !m.Resume(id) {
		t.Fatal("resume failed")
	}
	checkRedisLifetime(t, c, id, 10*time.Minute)
	resumed := m.GetOrCreate(id, "http://backend", "127.0.0.1")
	if resumed == nil {
		t.Fatal("resumed session still blocked")
	}
	select {
	case <-resumed.KillChan():
		t.Fatal("resumed session retained its closed kill channel")
	default:
	}
	if !m.KillWithBlock(id, &session.KillBlockConfig{Mode: session.KillBlockDuration, Duration: 20 * time.Minute}) {
		t.Fatal("second kill failed")
	}
	checkRedisLifetime(t, c, id, 20*time.Minute)
}

// A replica can accept the first request, see a remote kill and resume,
// and then accept another request for the same ID. Only the new request
// may continue after the resume.
func TestRedisKillResumeAcrossStores(t *testing.T) {
	skipIfNoRedis(t)
	first, second := newTestRedisStore(t), newTestRedisStore(t)
	proxy := session.NewManager(first, 5*time.Minute)
	control := session.NewManagerWithKillBlock(second, 5*time.Minute, session.KillBlockConfig{Mode: session.KillBlockPermanent})
	const id = "remote-resume"
	for i := 0; i < 2; i++ {
		live := proxy.GetOrCreate(id, "http://backend", "127.0.0.1")
		if live == nil {
			t.Fatalf("request %d rejected before kill", i)
		}
		select {
		case <-live.KillChan():
			t.Fatal("new request inherited a prior kill")
		default:
		}
		if !control.Kill(id) {
			t.Fatal("kill failed")
		}
		select {
		case <-live.KillChan():
		case <-time.After(2 * time.Second):
			t.Fatalf("request %d did not receive the remote kill", i)
		}
		if !control.Resume(id) {
			t.Fatal("resume failed")
		}
		proxy.Persist(live)
	}
}
