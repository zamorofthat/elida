package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Snapshot session endings after the configured redaction pass.
// Bound both the number and the serialized size, including captured bodies.
const (
	maxPendingEndings    = 256
	maxPendingBytes      = 8 << 20
	historyRetryInterval = 500 * time.Millisecond
)

var errHistoryPending = errors.New("session history pending recovery")

// HistoryStats reports process-local session finalization health. Public
// readiness exposes only Degraded, never IDs, errors or content.
type HistoryStats struct {
	Durable          bool   `json:"durable,omitempty"`
	CapacityBytes    int64  `json:"capacity_bytes,omitempty"`
	UsedBytes        int64  `json:"used_bytes,omitempty"`
	ReserveBytes     int64  `json:"reserve_bytes,omitempty"`
	QueueFailures    uint64 `json:"queue_failures"`
	AdmissionBlocked bool   `json:"admission_blocked"`
	Degraded         bool   `json:"degraded"`
	Pending          int    `json:"pending"`
	PendingBytes     int    `json:"pending_bytes"`
	FailedWrites     uint64 `json:"failed_writes"`
	Recovered        uint64 `json:"recovered"`
	Dropped          uint64 `json:"dropped"`
}

type sessionEnding struct {
	Record     SessionRecord
	ToolCounts map[string]int
	Calls      []ToolCall
}

type pendingEnding struct {
	id   string
	data []byte
}

// Shared by the store and its WithLiveSessions view. One retry timer per
// store, only while work is pending. The mutex serializes ending order with
// flagged saves, resume invalidation and shutdown.
type historyWriter struct {
	queue     *recoveryQueue
	mu        sync.Mutex
	pending   []pendingEnding
	stats     HistoryStats
	published atomic.Pointer[HistoryStats]
	timer     *time.Timer
	closed    bool
}

// Keep probes independent of the write lock, including during recovery.
func (s *SQLiteStore) HistoryStats() HistoryStats {
	if snapshot := s.history.published.Load(); snapshot != nil {
		return *snapshot
	}
	return HistoryStats{}
}

func (w *historyWriter) publish() {
	snapshot := w.stats
	w.published.Store(&snapshot)
}

func (w *historyWriter) pendingFor(id string) bool {
	if w.queue != nil {
		return w.queue.pendingFor(id)
	}
	for _, p := range w.pending {
		if p.id == id {
			return true
		}
	}
	return false
}

func (r SessionRecord) validateLink() error {
	if r.A2A != nil && !r.A2A.Valid() {
		return errors.New("invalid A2A session link")
	}
	return nil
}

// SaveSessionEnd commits the ending and its events together. On failure,
// take an immutable snapshot before the caller releases the live session.
// The caller exports telemetry only once, outside the retry path.
func (s *SQLiteStore) SaveSessionEnd(record SessionRecord, counts map[string]int, calls []ToolCall) (*SDRIntegrity, error) {
	if err := record.validateLink(); err != nil {
		return nil, err
	}
	w := s.history
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, sql.ErrConnDone
	}
	end := sessionEnding{Record: record, ToolCounts: counts, Calls: calls}
	if w.queue != nil {
		return s.saveDurable(end)
	}
	cause := errHistoryPending
	if !w.pendingFor(record.ID) {
		integrity, err := s.commitEnding(end, 0)
		if err == nil {
			if w.stats.Degraded && len(w.pending) == 0 {
				w.stats.Degraded = false
				w.publish()
			}
			return integrity, nil
		}
		w.stats.FailedWrites++
		w.stats.Degraded = true
		cause = err
	}
	defer w.publish()
	if len(w.pending) >= maxPendingEndings {
		w.stats.Dropped++
		return nil, fmt.Errorf("session ending dropped (history buffer full): %w", cause)
	}
	data, err := json.Marshal(end)
	if err != nil || len(data) > maxPendingBytes-w.stats.PendingBytes {
		w.stats.Dropped++
		return nil, fmt.Errorf("session ending dropped (history buffer full or encoding failed): %w", errors.Join(cause, err))
	}
	w.pending = append(w.pending, pendingEnding{id: record.ID, data: data})
	w.stats.Pending = len(w.pending)
	w.stats.PendingBytes += len(data)
	if w.timer == nil {
		w.timer = time.AfterFunc(historyRetryInterval, s.retryHistory)
	}
	return nil, fmt.Errorf("queued session ending for retry: %w", cause)
}

func (s *SQLiteStore) retryHistory() {
	w := s.history
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.queue != nil {
		s.retryDurable()
		return
	}
	defer w.publish()
	if err := s.flushHistory(); err != nil {
		w.timer.Reset(historyRetryInterval)
		return
	}
	w.timer = nil
}

// Retry each queued ending once under the writer lock. Preserve per-ID
// order without letting one bad row starve unrelated sessions.
func (s *SQLiteStore) flushHistory() error {
	w := s.history
	remaining := w.pending[:0]
	blocked := make(map[string]bool)
	var firstErr error
	for _, p := range w.pending {
		if blocked[p.id] {
			remaining = append(remaining, p)
			continue
		}
		var end sessionEnding
		err := json.Unmarshal(p.data, &end)
		if err == nil {
			_, err = s.commitEnding(end, 0)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			w.stats.FailedWrites++
			blocked[p.id] = true
			remaining = append(remaining, p)
			continue
		}
		w.stats.PendingBytes -= len(p.data)
		w.stats.Recovered++
	}
	drained := len(remaining) == 0 && len(w.pending) > 0
	clear(w.pending[len(remaining):])
	w.pending = remaining
	w.stats.Pending = len(remaining)
	if drained {
		w.stats.Degraded = false
		slog.Info("session history writes recovered", "recovered", w.stats.Recovered, "dropped", w.stats.Dropped)
	}
	return firstErr
}

func (s *SQLiteStore) closeHistory() error {
	w := s.history
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
	}
	if w.queue != nil {
		// Unapplied entries remain durable and are replayed on next start.
		if w.stats.Pending > 0 {
			slog.Warn("session history retained for restart", "pending", w.stats.Pending)
		}
		return w.queue.db.Close()
	}
	defer w.publish()
	if err := s.flushHistory(); err != nil {
		n := len(w.pending)
		w.stats.Dropped += uint64(n)
		w.pending = nil
		w.stats.Pending, w.stats.PendingBytes = 0, 0
		return fmt.Errorf("shutdown dropped %d pending session endings: %w", n, err)
	}
	return nil
}

func (s *SQLiteStore) commitEnding(end sessionEnding, seq int64) (*SDRIntegrity, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if seq != 0 {
		apply, advanceErr := s.history.queue.advance(tx, seq)
		if advanceErr != nil || !apply {
			return nil, advanceErr
		}
	}
	if err = saveSession(tx, end.Record); err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err = end.events(ctx, tx); err != nil {
		return nil, err
	}
	integrity, err := computeAndStoreSDRIntegrity(ctx, tx, end.Record.ID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return integrity, nil
}

func (end sessionEnding) events(ctx context.Context, tx *sql.Tx) error {
	r := end.Record
	add := func(kind EventType, severity string, data any) error {
		return recordEvent(ctx, tx, r.EndTime, kind, r.ID, severity, data)
	}
	// A durable entry may have been read back after restart.
	if err := r.validateLink(); err != nil {
		return err
	}
	if err := add(EventSessionEnded, "", SessionEndedData{
		A2A:   r.A2A,
		State: r.State, DurationMs: r.DurationMs, RequestCount: r.RequestCount,
		BytesIn: r.BytesIn, BytesOut: r.BytesOut,
	}); err != nil {
		return err
	}
	for _, v := range r.Violations {
		// A retained block from a prior instance already emitted its event.
		if !v.Timestamp.IsZero() && v.Timestamp.Before(r.StartTime) {
			continue
		}
		if err := add(EventViolationDetected, v.Severity, ViolationDetectedData{
			RuleName: v.RuleName, Description: v.Description, Severity: v.Severity,
			MatchedText: v.MatchedText, Action: v.Action, EvidenceOnly: v.EvidenceOnly,
			EventID: v.EventID, EventCategory: v.EventCategory, SourceRole: v.SourceRole,
			Anomaly: v.Anomaly,
		}); err != nil {
			return err
		}
	}
	if r.TokensIn > 0 || r.TokensOut > 0 {
		if err := add(EventTokensUsed, "", TokensUsedData{TokensIn: r.TokensIn, TokensOut: r.TokensOut}); err != nil {
			return err
		}
	}
	for name, count := range end.ToolCounts {
		if err := add(EventToolCalled, "", ToolCalledData{ToolName: name, CallCount: count}); err != nil {
			return err
		}
	}
	if len(end.Calls) > 0 {
		return add(EventToolSequence, "", ToolSequenceData{Calls: end.Calls})
	}
	return nil
}
