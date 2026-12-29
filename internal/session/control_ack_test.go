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

func (s *rejectedControlStore) PublishKill(*Session) error {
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
	resumed, err := m.ResumeWithCheck("s", func(time.Time, uint64) error {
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

func TestControlResumeRequiresSameKillAtCommit(t *testing.T) {
	for _, change := range []string{"kill again", "replace"} {
		for name, store := range map[string]Store{"memory": NewMemoryStore(), "copy": NewCopyStore()} {
			t.Run(name+"/"+change, func(t *testing.T) {
				m := NewManager(store, time.Minute)
				start := m.GetOrCreate("s", "a", "").StartTime
				if !m.Kill("s") {
					t.Fatal("setup kill failed")
				}
				resumed, err := m.ResumeWithCheck("s", func(checked time.Time, _ uint64) error {
					if !checked.Equal(start) {
						t.Fatal("wrong session start passed to history check")
					}
					other := NewManager(store, time.Minute)
					if change == "replace" {
						store.Delete("s")
						other.GetOrCreate("s", "replacement", "")
					} else if !other.Resume("s") {
						t.Fatal("competing resume failed")
					}
					if !other.Kill("s") {
						t.Fatal("competing kill failed")
					}
					return nil
				})
				if resumed || !errors.Is(err, ErrSessionChanged) {
					t.Fatalf("stale check accepted: resumed=%v err=%v", resumed, err)
				}
				if s, ok := m.Get("s"); !ok || s.GetState() != Killed || (change == "replace" && s.Backend != "replacement") {
					t.Fatal("newer kill or session overwritten")
				}
			})
		}
	}
}

func TestAdmissionAndUnpinRequireCommittedWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		acquire func(*Manager, string, string, string) (*Session, error)
	}{{"explicit", (*Manager).Acquire}, {"generated", (*Manager).AcquireByClient}} {
		t.Run(tc.name, func(t *testing.T) {
			store := &rejectedControlStore{CopyStore: NewCopyStore(), reject: true}
			m := NewManager(store, time.Minute)
			acquire := func() (*Session, error) { return tc.acquire(m, "127.0.0.1:4000", "primary", "http://primary") }
			if s, err := acquire(); s != nil || !errors.Is(err, ErrSessionStore) {
				t.Fatalf("uncommitted admission: session=%v err=%v", s, err)
			}
			if store.Count(nil) != 0 {
				t.Fatal("uncommitted session visible")
			}
			store.reject = false
			s, err := acquire()
			if err != nil || s == nil {
				t.Fatalf("admission retry failed: %v", err)
			}
			s.SetPinnedBackend("backup")
			m.Persist(s)
			store.reject = true
			if ok, unpinErr := m.UnpinChecked(s.ID); ok || !errors.Is(unpinErr, ErrSessionStore) {
				t.Fatalf("uncommitted unpin: ok=%v err=%v", ok, unpinErr)
			}
			if cur, ok := store.Get(s.ID); !ok || cur.GetPinnedBackend() != "backup" {
				t.Fatal("rejected write removed pin")
			}
			store.reject = false
			if !m.Unpin(s.ID) {
				t.Fatal("unpin retry failed")
			}
		})
	}
}

func TestLateCreateHonorsWinningSessionAndKill(t *testing.T) {
	for name, store := range map[string]Store{"memory": NewMemoryStore(), "copy": NewCopyStore()} {
		t.Run(name, func(t *testing.T) {
			m := NewManager(store, time.Minute)
			first := m.GetOrCreate("same", "winner", "")
			// The later request saw a missing key before the first committed.
			joined, err := m.createSession("same", "loser", "", "")
			if err != nil || joined == nil || !joined.StartTime.Equal(first.StartTime) || joined.Backend != "winner" {
				t.Fatalf("winning lifetime replaced: session=%v err=%v", joined, err)
			}
			if !m.Kill("same") {
				t.Fatal("kill failed")
			}
			if late, lateErr := m.createSession("same", "loser", "", ""); late != nil || lateErr != nil {
				t.Fatalf("late create after block: session=%v err=%v", late, lateErr)
			}
		})
	}
}

func TestAcquireWithClientRequiresDurableAttribution(t *testing.T) {
	store := &rejectedControlStore{CopyStore: NewCopyStore()}
	m := NewManager(store, time.Minute)
	const id = "team:legacy"
	older := m.GetOrCreate(id, "backend", "")
	store.reject = true
	if sess, err := m.AcquireWithClient(id, "backend", "", "team"); !errors.Is(err, ErrSessionStore) || sess != nil {
		t.Fatalf("admitted after failed attribution: session=%v, err=%v", sess, err)
	}
	store.reject = false
	sess, err := m.AcquireWithClient(id, "backend", "", "team")
	if err != nil || sess == nil || sess.Metadata["client"] != "team" {
		t.Fatalf("missing client after retry: %v", err)
	}
	m.Persist(older)
	if got, ok := store.Get(id); !ok || got.Metadata["client"] != "team" {
		t.Fatal("stale save removed the client")
	}
	if other, err := m.AcquireWithClient(id, "backend", "", "other"); !errors.Is(err, ErrSessionChanged) || other != nil {
		t.Fatalf("changed existing client: session=%v, err=%v", other, err)
	}
}

// A memory store shares the live session pointer. Simulate a resume after
// the kill commits but before its end callback starts.
type resumeBeforeReportStore struct{ *MemoryStore }

func (s *resumeBeforeReportStore) PublishKill(killed *Session) error {
	if !killed.Resume() {
		return errors.New("resume failed")
	}
	return nil
}

func TestKillReportKeepsOriginalLifetime(t *testing.T) {
	m := NewManager(&resumeBeforeReportStore{NewMemoryStore()}, time.Minute)
	live := m.GetOrCreate("resume", "backend", "client")
	var ended *Session
	m.SetSessionEndCallback(func(s *Session) { ended = s })
	if !m.Kill(live.ID) || !live.IsActive() || live.ResumeCount() != 1 {
		t.Fatal("expected a kill followed by immediate resume")
	}
	if ended == nil || ended.GetState() != Killed || ended.ResumeCount() != 0 || ended.EndTime == nil {
		t.Fatal("kill report picked up the resumed lifetime")
	}
}

type completeBeforeReportStore struct {
	*MemoryStore
	manager *Manager
}

func (s *completeBeforeReportStore) PublishKill(killed *Session) error {
	if !s.manager.Resume(killed.ID) {
		return errors.New("resume failed")
	}
	s.manager.Complete(killed.ID)
	return nil
}

func TestLateKillKeepsCompletionMark(t *testing.T) {
	store := &completeBeforeReportStore{MemoryStore: NewMemoryStore()}
	m := NewManager(store, time.Minute)
	store.manager = m
	m.retentionPeriod = -time.Second
	var killed, completed int
	m.SetSessionEndCallback(func(s *Session) {
		switch s.GetState() {
		case Killed:
			killed++
		case Completed:
			completed++
		}
	})
	s := m.GetOrCreate("late-kill", "backend", "client")
	if !m.Kill(s.ID) {
		t.Fatal("kill failed")
	}
	m.cleanup()
	if killed != 1 || completed != 1 {
		t.Errorf("kill reports = %d, completion reports = %d, want one each", killed, completed)
	}
}

func TestTrackedRequestObservesPeerResume(t *testing.T) {
	store := NewCopyStore()
	m, peer := NewManager(store, time.Minute), NewManager(store, time.Minute)
	s, err := m.AcquireByClient("192.0.2.1", "backend", "http://backend")
	if err != nil || s == nil || !m.Kill(s.ID) || !peer.Resume(s.ID) {
		t.Fatal("could not resume on peer")
	}
	current, err := m.AcquireByClient("192.0.2.1", "backend", "http://backend")
	if err != nil || current == nil || current.ID != s.ID {
		t.Fatal("could not reacquire resumed session")
	}
	finish := m.TrackRequest(current)
	if start, resumes := m.ActiveResume(s.ID); !start.Equal(s.StartTime) || resumes != 1 {
		t.Errorf("peer resume missing before request evaluation: %v %d", start, resumes)
	}
	finish()
	m.Complete(s.ID)
	if _, resumes := m.ActiveResume(s.ID); resumes != 0 {
		t.Error("completion left an active resume")
	}
}

func TestResumeThenTerminateReportsBothEndings(t *testing.T) {
	bothStores(t, func(t *testing.T, store Store) {
		m, rec := endManager(store)
		s := m.GetOrCreate("resume-terminate", "backend", "client")
		if !m.Kill(s.ID) || !m.Resume(s.ID) || !m.Terminate(s.ID) {
			t.Fatal("kill, resume, terminate failed")
		}
		if got := len(rec.ends(s.ID)); got != 2 {
			t.Fatalf("reported %d endings, want both kill and termination", got)
		}
	})
}
