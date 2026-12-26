package integration

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"elida/internal/config"
	"elida/internal/control"
	"elida/internal/proxy"
	"elida/internal/session"
)

// Cut just one replica's command and subscription connections. The other
// replica can still commit a block and publish it to a real Redis server.
func partitionableRedis(t *testing.T, onlyFirstConnection bool) (addr string, disconnect func(bool)) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var down bool
	links := make(map[net.Conn]net.Conn)
	disconnect = func(cut bool) {
		mu.Lock()
		defer mu.Unlock()
		down = cut
		if cut {
			for c, upstream := range links {
				_ = c.Close()
				_ = upstream.Close()
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			upstream, err := net.DialTimeout("tcp", getRedisAddr(), time.Second)
			mu.Lock()
			if err != nil || down {
				mu.Unlock()
				_ = c.Close()
				if upstream != nil {
					_ = upstream.Close()
				}
				continue
			}
			links[c] = upstream
			// The command connection can pass PING even if the dedicated
			// subscription connection cannot be established.
			if onlyFirstConnection {
				down = true
			}
			mu.Unlock()
			wg.Go(func() {
				_, _ = io.Copy(upstream, c)
				_ = upstream.Close()
			})
			wg.Go(func() {
				_, _ = io.Copy(c, upstream)
				_ = c.Close()
				mu.Lock()
				delete(links, c)
				mu.Unlock()
			})
		}
	})
	t.Cleanup(func() { _ = l.Close(); disconnect(true); wg.Wait() })
	return l.Addr().String(), disconnect
}

func TestRedisStartupRequiresKillSubscription(t *testing.T) {
	skipIfNoRedis(t)
	addr, disconnect := partitionableRedis(t, true)
	prefix := "elida:subscription:" + uuid.NewString() + ":"
	client := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer client.Close()
	defer client.Del(t.Context(), prefix+migrationSuffix)
	for _, phase := range []string{"subscribe to Redis kill notifications", "failed to connect to Redis"} {
		store, err := session.NewRedisStore(session.RedisConfig{Addr: addr, KeyPrefix: prefix}, time.Minute)
		if store != nil {
			_ = store.Close()
			t.Fatal("started with a broken Redis connection")
		}
		if err == nil || !strings.Contains(err.Error(), phase) {
			t.Fatalf("expected failure during %s, got %v", phase, err)
		}
		disconnect(true)
	}
}

func requireSessionControl(t *testing.T, handler http.Handler, id, action string, status int) string {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/control/sessions/"+id+"/"+action, nil))
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d: %s", action, id, w.Code, status, w.Body.String())
	}
	return w.Body.String()
}

func TestRedisDistributedKillDuringPartition(t *testing.T) {
	skipIfNoRedis(t)
	primary := newTestRedisStore(t)
	controller := control.New(primary, session.NewManager(primary, time.Minute))
	addr, disconnect := partitionableRedis(t, false)
	peer, err := session.NewRedisStore(session.RedisConfig{Addr: addr, KeyPrefix: "elida:integration-test:"}, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	m := session.NewManager(peer, time.Minute)
	local := control.New(peer, m)
	start := func(id string) <-chan struct{} {
		t.Helper()
		s, err := m.Acquire(id, "backend", "client")
		if err != nil || s == nil {
			t.Fatalf("start %s: session=%v err=%v", id, s, err)
		}
		return s.KillChan()
	}
	killed, terminated := start("killed"), start("terminated")
	resumed, healthy := start("resumed"), start("healthy")
	missing, replaced := start("missing"), start("replaced")
	disconnect(true)
	requireSessionControl(t, local, "healthy", "kill", http.StatusServiceUnavailable)
	requireSessionControl(t, local, "healthy", "terminate", http.StatusServiceUnavailable)
	if s, err := m.Acquire("healthy", "backend", "client"); !errors.Is(err, session.ErrSessionStore) || s != nil {
		t.Fatalf("admission during outage: session=%v err=%v", s, err)
	}
	primary.Delete("missing")
	primary.Delete("replaced")
	primary.Put(session.NewSession("replaced", "new-backend", ""))
	requireSessionControl(t, controller, "killed", "kill", http.StatusOK)
	requireSessionControl(t, controller, "terminated", "terminate", http.StatusOK)
	requireSessionControl(t, controller, "resumed", "kill", http.StatusOK)
	requireSessionControl(t, controller, "resumed", "resume", http.StatusOK)
	disconnect(false)

	// Do not let a new GET on the replica repair the signals under test.
	deadline := time.After(8 * time.Second)
	for id, signal := range map[string]<-chan struct{}{
		"killed": killed, "terminated": terminated, "resumed": resumed,
		"missing": missing, "replaced": replaced,
	} {
		select {
		case <-signal:
		case <-deadline:
			t.Fatalf("in-flight %s request survived Redis resubscription", id)
		}
	}
	for _, id := range []string{"missing", "replaced"} {
		select {
		case <-start(id):
			t.Fatalf("new lifetime of %s inherited a kill", id)
		default:
		}
	}
	if start("healthy") != healthy {
		t.Fatal("unaffected session changed generation")
	}
	select {
	case <-healthy:
		t.Fatal("uncommitted kill stopped a healthy session")
	default:
	}
	for _, id := range []string{"killed", "terminated"} {
		if s, err := m.Acquire(id, "backend", "client"); err != nil || s != nil {
			t.Fatalf("block lost for %s: session=%v err=%v", id, s, err)
		}
	}
	requireSessionControl(t, local, "terminated", "resume", http.StatusForbidden)
	fresh := start("resumed")
	select {
	case <-fresh:
		t.Fatal("old kill reached resumed session")
	default:
	}
	requireSessionControl(t, controller, "resumed", "kill", http.StatusOK)
	select {
	case <-fresh:
	case <-time.After(3 * time.Second):
		t.Fatal("new kill missed after recovery")
	}
}

func TestRedisKillInterruptsStalledStream(t *testing.T) {
	skipIfNoRedis(t)
	for _, partition := range []bool{false, true} {
		name := "connected"
		if partition {
			name = "reconnected"
		}
		t.Run(name, func(t *testing.T) {
			primary := newTestRedisStore(t)
			controller := control.New(primary, session.NewManager(primary, time.Minute))
			addr, disconnect := partitionableRedis(t, false)
			store, err := session.NewRedisStore(session.RedisConfig{Addr: addr, KeyPrefix: "elida:integration-test:"}, 5*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			stopped, release := make(chan struct{}), make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: ready\n\n")
				if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
					t.Error(flushErr)
				}
				select {
				case <-r.Context().Done():
					close(stopped)
				case <-release:
				}
			}))
			defer provider.Close()
			cfg := config.DefaultConfig()
			cfg.Backend = provider.URL
			cfg.Policy.Enabled = false
			p, err := proxy.New(cfg, store, session.NewManager(store, time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			defer p.StopKV()
			server := httptest.NewServer(p)
			defer server.Close()
			defer close(release)
			client := server.Client()
			client.Timeout = 15 * time.Second
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemma","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-ID", "stall")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			first := make([]byte, len("data: ready\n\n"))
			if _, err = io.ReadFull(resp.Body, first); err != nil || string(first) != "data: ready\n\n" {
				t.Fatalf("stream start: status=%d data=%q err=%v", resp.StatusCode, first, err)
			}
			if partition {
				disconnect(true)
			}
			requireSessionControl(t, controller, "stall", "kill", http.StatusOK)
			disconnect(false)
			select {
			case <-stopped:
			case <-time.After(6 * time.Second):
				t.Fatal("provider still generating after distributed kill")
			}
			if rest, readErr := io.ReadAll(resp.Body); readErr != nil || len(rest) > 0 {
				t.Fatalf("stream after kill: %q, %v", rest, readErr)
			}
		})
	}
}

// Disconnect after WATCH commits but before Redis can accept PUBLISH.
type interruptPublication struct {
	*session.RedisStore
	disconnect func(bool)
}

func (s *interruptPublication) PublishKill(sess *session.Session) error {
	s.disconnect(true)
	return s.RedisStore.PublishKill(sess)
}

func TestRedisOutageBetweenCommitAndPublish(t *testing.T) {
	skipIfNoRedis(t)
	peer := newTestRedisStore(t)
	remote := session.NewManager(peer, time.Minute)
	serving := newTestRedisStore(t)
	remote.GetOrCreate("committed", "backend", "")
	// This replica serves an in-flight request without reloading the session.
	inflight, ok := serving.Get("committed")
	if !ok {
		t.Fatal("serving replica did not load the session")
	}
	addr, disconnect := partitionableRedis(t, false)
	store, err := session.NewRedisStore(session.RedisConfig{Addr: addr, KeyPrefix: "elida:integration-test:"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	issuer := &interruptPublication{store, disconnect}
	m := session.NewManager(issuer, time.Minute)
	live, err := m.Lookup("committed")
	if err != nil || live == nil {
		t.Fatalf("lookup: %v", err)
	}
	body := requireSessionControl(t, control.New(issuer, m), "committed", "kill", http.StatusServiceUnavailable)
	if !strings.Contains(body, "kill_notification_failed") || !strings.Contains(body, `"persisted":true`) {
		t.Fatalf("missing partial acknowledgement: %s", body)
	}
	select {
	case <-live.KillChan():
	default:
		t.Fatal("local request survived committed kill")
	}
	if s, readErr := remote.Acquire("committed", "backend", ""); s != nil || readErr != nil {
		t.Fatalf("remote admission after failed notification: session=%v err=%v", s, readErr)
	}
	if !remote.Resume("committed") {
		t.Fatal("could not resume after failed publication")
	}
	select {
	case <-inflight.KillChan():
		t.Fatal("serving replica did not miss the first notification")
	default:
	}
	if !remote.Kill("committed") {
		t.Fatal("second kill failed")
	}
	awaitRemoteStop(t, inflight)
}

func TestRedisListRetainsUnreadableSession(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	store.Put(session.NewSession("visible", "backend", ""))
	client := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer client.Close()
	const prefix = "elida:integration-test:"
	ctx := t.Context()
	if err := client.SAdd(ctx, prefix+"_index", "missing", "damaged").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, prefix+"damaged", "invalid JSON", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if got := store.List(nil); len(got) != 1 || got[0].ID != "visible" {
		t.Fatalf("unexpected list: %v", got)
	}
	for id, want := range map[string]bool{"missing": false, "damaged": true, "visible": true} {
		if member, err := client.SIsMember(ctx, prefix+"_index", id).Result(); err != nil || member != want {
			t.Fatalf("index membership for %s: got %v, want %v, err=%v", id, member, want, err)
		}
	}
}
