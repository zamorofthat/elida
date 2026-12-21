package session

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/google/uuid"
)

// LiveEvent is deliberately independent of captures and audit payloads.
// IDs are client-controlled, so expose a reference instead of the raw header.
type LiveEvent struct {
	Action        string    `json:"action,omitempty"`
	AgreementHash string    `json:"agreement_hash,omitempty"`
	Finding       string    `json:"finding,omitempty"`
	ToolRef       string    `json:"tool_ref,omitempty"`
	Sequence      uint64    `json:"-"`
	Timestamp     time.Time `json:"timestamp"`
	Type          string    `json:"type"`
	SessionRef    string    `json:"session_ref"`
	From          string    `json:"from,omitempty"`
	To            string    `json:"to,omitempty"`
	Translated    bool      `json:"translated,omitempty"`
	Risk          *float64  `json:"risk_score,omitempty"`
}

const livePageSize = 256

// LiveFeed broadcasts a wakeup, never a payload. Readers pull by cursor and
// release the lock before encoding or writing anything to a socket.
type LiveFeed struct {
	mu    sync.Mutex
	epoch string
	pages [256]*[livePageSize]LiveEvent
	head  uint64
	wake  chan struct{}
}

func (m *Manager) EnableLive() *LiveFeed {
	m.liveOnce.Do(func() {
		m.live.Store(&LiveFeed{epoch: uuid.NewString()})
	})
	return m.live.Load()
}

func (f *LiveFeed) Cursor() (string, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch, f.head
}

// Allocate pages on demand. The 65,536-event ceiling bounds retention
// without allocating the entire buffer on a quiet control server.
func (f *LiveFeed) slot(n uint64) *LiveEvent {
	i := (n / livePageSize) % uint64(len(f.pages))
	if f.pages[i] == nil {
		f.pages[i] = new([livePageSize]LiveEvent)
	}
	return &f.pages[i][n%livePageSize]
}

func (f *LiveFeed) publish(id string, ev LiveEvent) {
	if f == nil {
		return
	}
	sum := sha256.Sum256([]byte(id))
	ev.SessionRef = hex.EncodeToString(sum[:16])
	f.mu.Lock()
	defer f.mu.Unlock()
	ev.Timestamp = time.Now().UTC()
	f.head++
	ev.Sequence = f.head
	*f.slot(f.head - 1) = ev
	if f.wake != nil {
		close(f.wake)
		f.wake = nil
	}
}

func (m *Manager) RecordSwitch(s *Session, ev FailoverEvent) {
	s.AddFailoverEvent(ev)
	m.live.Load().publish(s.ID, LiveEvent{Type: "leg_switched", From: ev.From, To: ev.To, Translated: ev.Translated})
}

func (f *LiveFeed) RiskChanged(id string, score float64) {
	f.publish(id, LiveEvent{Type: "risk_changed", Risk: &score})
}

// Next returns either the next event, a wakeup channel, or a gap. Installing
// the wakeup under the same lock prevents lost events at the replay boundary.
func (f *LiveFeed) Next(after uint64) (LiveEvent, <-chan struct{}, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if after > f.head || f.head-after > uint64(len(f.pages)*livePageSize) {
		return LiveEvent{}, nil, true
	}
	if after == f.head {
		if f.wake == nil {
			f.wake = make(chan struct{})
		}
		return LiveEvent{}, f.wake, false
	}
	ev := *f.slot(after)
	if time.Since(ev.Timestamp) > 5*time.Minute {
		return LiveEvent{}, nil, true
	}
	return ev, nil, false
}
