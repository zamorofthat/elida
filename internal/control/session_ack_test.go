package control

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
)

func TestControlSessionReadFailure(t *testing.T) {
	store := unavailableLiveSessions{session.NewMemoryStore()}
	h := New(store, session.NewManager(store, time.Minute))
	for _, route := range []string{"GET /s", "POST /s/kill", "DELETE /s", "POST /s/terminate", "POST /s/resume", "POST /s/unpin"} {
		t.Run(route, func(t *testing.T) {
			method, path, _ := strings.Cut(route, " ")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(method, "/control/sessions"+path, nil))
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "session_store_unavailable") {
				t.Errorf("failed lookup returned %d %s", w.Code, w.Body.String())
			}
		})
	}
}

type notificationFailure struct {
	*session.CopyStore
	calls int
}

func (s *notificationFailure) PublishKill(*session.Session) error {
	s.calls++
	return errors.New("private Redis detail")
}

func TestControlKillNotificationFailure(t *testing.T) {
	for _, op := range []string{"kill", "terminate"} {
		t.Run(op, func(t *testing.T) {
			store := &notificationFailure{CopyStore: session.NewCopyStore()}
			m := session.NewManager(store, time.Minute)
			m.GetOrCreate("s", "a", "")
			ends := 0
			m.SetSessionEndCallback(func(*session.Session) { ends++ })
			w := httptest.NewRecorder()
			New(store, m).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/control/sessions/s/"+op, nil))
			body := w.Body.String()
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(body, "kill_notification_failed") || !strings.Contains(body, `"persisted":true`) || strings.Contains(body, "private Redis detail") {
				t.Errorf("notification failure returned %d %s", w.Code, body)
			}
			if store.calls != 1 || ends != 1 || m.GetOrCreate("s", "a", "") != nil {
				t.Fatalf("want one publish, one end and a stored block, calls=%d ends=%d", store.calls, ends)
			}
		})
	}
}

type changingSessionStore struct {
	*session.CopyStore
	afterLookup func()
	failReads   bool
}

func (s *changingSessionStore) GetContext(_ context.Context, id string) (*session.Session, error) {
	if s.failReads {
		return nil, errors.New("private failure detail")
	}
	current, _ := s.Get(id)
	if s.afterLookup != nil {
		s.afterLookup()
		s.afterLookup = nil
	}
	return current, nil
}

func TestControlLifecycleRaces(t *testing.T) {
	for _, tc := range []struct {
		action string
		status int
		code   string
	}{{"kill", http.StatusConflict, "session_changed"}, {"terminate", http.StatusConflict, "session_changed"}, {"resume", http.StatusServiceUnavailable, "session_store_unavailable"}} {
		t.Run(tc.action, func(t *testing.T) {
			store := &changingSessionStore{CopyStore: session.NewCopyStore()}
			m := session.NewManager(store, time.Minute)
			m.GetOrCreate("s", "a", "")
			store.afterLookup = func() {
				if tc.action == "resume" {
					store.failReads = true
					return
				}
				store.Delete("s")
				store.Put(session.NewSession("s", "new", ""))
			}
			w := httptest.NewRecorder()
			New(store, m).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/control/sessions/s/"+tc.action, nil))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("got %d %s", w.Code, w.Body.String())
			}
			if current, ok := store.Get("s"); !ok || !current.IsActive() {
				t.Fatal("changed session was blocked")
			}
		})
	}
}
