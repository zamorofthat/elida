package integration

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"elida/internal/control"
	"elida/internal/session"
)

// Redis can reject one operation within EXEC after accepting another. A
// failed transaction is an unknown outcome, never a successful control ACK.
func TestRedisControlErrors(t *testing.T) {
	skipIfNoRedis(t)
	client := redis.NewClient(&redis.Options{Addr: getRedisAddr()})
	defer client.Close()
	for _, action := range []string{"kill", "terminate", "resume", "unpin", "delete", "read"} {
		t.Run(action, func(t *testing.T) {
			prefix := "elida:ack-test:" + uuid.NewString() + ":"
			store, err := session.NewRedisStore(session.RedisConfig{Addr: getRedisAddr(), KeyPrefix: prefix}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			defer client.Del(t.Context(), prefix+"s", prefix+"_index", prefix+migrationSuffix)
			m := session.NewManager(store, time.Minute)
			s := m.GetOrCreate("s", "a", "")
			if s == nil {
				t.Fatal("create failed")
			}
			if action == "resume" && !m.Kill("s") {
				t.Fatal("setup kill failed")
			}
			if action == "unpin" {
				s.SetPinnedBackend("a")
				m.Persist(s)
			}
			method, path, key := http.MethodPost, "/control/sessions/s/"+action, prefix+"_index"
			switch action {
			case "delete":
				method, path = http.MethodDelete, "/control/sessions/s"
			case "read":
				method, path, key = http.MethodGet, "/control/sessions/s", prefix+"s"
			}
			// A string is neither a Redis set for SADD nor a valid session document.
			if err := client.Set(t.Context(), key, "invalid", time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
			if action == "read" {
				store.List(nil)
				indexed, err := client.SIsMember(t.Context(), prefix+"_index", "s").Result()
				if err != nil || !indexed {
					t.Errorf("read failure removed session from index: %v", err)
				}
			}
			w := httptest.NewRecorder()
			control.New(store, m).ServeHTTP(w, httptest.NewRequest(method, path, nil))
			body := w.Body.String()
			if w.Code != 503 || !strings.Contains(body, "session_store_unavailable") || strings.Contains(body, "WRONGTYPE") {
				t.Fatalf("Redis error returned %d %s", w.Code, body)
			}
		})
	}
}

func TestRedisControlDisconnected(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	m := session.NewManager(store, time.Minute)
	if m.GetOrCreate("disconnect", "a", "") == nil {
		t.Fatal("setup failed")
	}
	h := control.New(store, m)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/control/sessions/disconnect/kill", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "session_store_unavailable") {
		t.Fatalf("disconnected store returned %d %s", w.Code, w.Body.String())
	}
}
