package control

import (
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

func (s *notificationFailure) PublishKill(id string) error {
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
