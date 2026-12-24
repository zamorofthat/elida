package session

import (
	"errors"
	"testing"
	"time"
)

// Fail at commit, after the callback has calculated a new state. No changes
// made by a failed WATCH attempt should become visible to the caller.
type rejectedControlStore struct {
	*CopyStore
	reject        bool
	notifications int
}

func (s *rejectedControlStore) PublishKill(string) error {
	s.notifications++
	return nil
}

func (s *rejectedControlStore) update(id string, fn func(*sessionData) *sessionData) error {
	if !s.reject {
		return s.CopyStore.update(id, fn)
	}
	err := s.CopyStore.update(id, func(cur *sessionData) *sessionData {
		fn(cur)
		return nil
	})
	if err != nil {
		return err
	}
	return errors.New("write rejected")
}

func TestControlWriteFailureNeverAcknowledged(t *testing.T) {
	for action, change := range map[string]func(*Manager, string) bool{
		"kill": (*Manager).Kill, "terminate": (*Manager).Terminate, "resume": (*Manager).Resume,
	} {
		t.Run(action, func(t *testing.T) {
			store := &rejectedControlStore{CopyStore: NewCopyStore()}
			m := NewManager(store, time.Minute)
			m.GetOrCreate("s", "a", "")
			if action == "resume" && !m.Kill("s") {
				t.Fatal("setup kill failed")
			}
			ends := 0
			m.SetSessionEndCallback(func(*Session) { ends++ })
			feed := m.EnableLive()
			store.notifications = 0
			store.reject = true
			if change(m, "s") {
				t.Error("acknowledged rejected write")
			}
			if _, cursor := feed.Cursor(); cursor != 0 || ends != 0 {
				t.Errorf("failed write emitted %d live events and %d endings", cursor, ends)
			}
			if store.notifications != 0 {
				t.Fatal("notified peers before confirming the write")
			}
			store.reject = false
			if !change(m, "s") {
				t.Fatal("retry failed")
			}
			if action != "resume" && ends != 1 {
				t.Errorf("reported %d endings, want one", ends)
			}
		})
	}
}

func TestControlResumeCannotUndoConcurrentTermination(t *testing.T) {
	store := NewCopyStore()
	m := NewManager(store, time.Minute)
	m.GetOrCreate("s", "a", "")
	if !m.Kill("s") {
		t.Fatal("setup kill failed")
	}
	resumed, err := m.ResumeWithCheck("s", func(time.Time) error {
		if !NewManager(store, time.Minute).Terminate("s") {
			t.Fatal("concurrent termination failed")
		}
		return nil
	})
	sess, _ := m.Get("s")
	if resumed || !errors.Is(err, ErrSessionChanged) || !sess.IsTerminated() || sess.IsActive() {
		t.Fatalf("stale resume undid termination: resumed=%v err=%v", resumed, err)
	}
}
