package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

var (
	ErrHistoryUnavailable = errors.New("session history unavailable")
	ErrSessionStore       = errors.New("session store unavailable")
	ErrSessionChanged     = errors.New("session changed during control operation")
	ErrKillNotification   = errors.New("kill notification failed after saving the block")
	ErrSessionNotFound    = errors.New("session not found")
)

// Lookup distinguishes a missing session from an unavailable store.
func (m *Manager) Lookup(id string) (*Session, error) {
	if reader, ok := m.store.(interface {
		GetContext(context.Context, string) (*Session, error)
	}); ok {
		s, err := reader.GetContext(context.Background(), id)
		if err != nil {
			return nil, storeError(id, err)
		}
		return s, nil
	}
	s, _ := m.store.Get(id)
	return s, nil
}

func storeError(id string, err error) error {
	slog.Error("session store operation failed", "session_id", id, "error", err)
	return fmt.Errorf("%w: %w", ErrSessionStore, err)
}

// Memory transitions already changed the stored pointer. Writing it again
// after a revocation notice could overwrite a newer incarnation.
func (m *Manager) persistTransition(s *Session) bool {
	if store, ok := m.store.(*MemoryStore); ok {
		cur, _ := store.Get(s.ID)
		return cur == s
	}
	m.store.Put(s)
	return true
}

// Apply the command to the latest committed copy, including accounting
// updates. A WATCH retry must never act on a different lifetime or reverse
// a competing lifecycle change. Only the committed attempt can signal live
// requests or produce an end record.
func (m *Manager) changeSession(original *Session, apply func(*Session)) (*Session, error) {
	store, ok := m.store.(dataPutter)
	if !ok {
		apply(original)
		if !m.persistTransition(original) {
			return nil, ErrSessionChanged
		}
		return original, nil
	}

	var changed *Session
	err := store.update(original.ID, func(cur *sessionData) *sessionData {
		changed = nil
		if cur == nil || !cur.StartTime.Equal(original.StartTime) || cur.State != original.State ||
			cur.Terminated != original.Terminated || !sameEnd(cur.EndTime, original.EndTime) ||
			(original.saved != nil && cur.ResumeCount != original.saved.ResumeCount) {
			return nil
		}
		// A private channel keeps a rejected transaction from closing the
		// shared Redis kill signal.
		changed = newSessionFromData(cur, make(chan struct{}))
		apply(changed)
		return sessionToData(changed)
	})
	if err != nil {
		return nil, storeError(original.ID, err)
	}
	if changed == nil {
		return nil, ErrSessionChanged
	}
	if changed.GetState() == Killed && original.stopKill != nil {
		original.stopKill()
	}
	return changed, nil
}

func sameEnd(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// A successful PUBLISH confirms Redis accepted the notification. It does
// not acknowledge receipt by each replica. Keep the block if publishing fails.
func (m *Manager) publishKill(sess *Session) error {
	if publisher, ok := m.store.(interface{ PublishKill(*Session) error }); ok {
		if err := publisher.PublishKill(sess); err != nil {
			slog.Error("session block saved but notification failed", "session_id", sess.ID, "error", err)
			return fmt.Errorf("%w: %w", ErrKillNotification, err)
		}
	}
	return nil
}
