package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/policy"
	"elida/internal/session"
)

func blockedHistory(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.DB().Exec("CREATE TRIGGER unavailable BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT, 'unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestPendingEndingPreservesOrderAndBlocksResume(t *testing.T) {
	db, path := blockedHistory(t)
	now := time.Now()
	rec := SessionRecord{ID: "reused", StartTime: now, EndTime: now.Add(time.Second), State: "killed", Metadata: map[string]string{"client": "first"},
		Violations: []Violation{{RuleName: "first", MatchedText: "[REDACTED]"}}}
	if _, err := db.SaveSessionEnd(rec, nil, nil); err == nil {
		t.Fatal("write failure was hidden")
	}
	view := db.WithLiveSessions(session.NewMemoryStore())
	if err := view.MarkResumed(t.Context(), rec.ID, now); !errors.Is(err, errHistoryPending) {
		t.Fatalf("stale resume accepted: %v", err)
	}
	rec.Metadata["client"] = "second"
	rec.Violations[0].MatchedText = "changed"
	newer := SessionRecord{ID: rec.ID, StartTime: now.Add(time.Minute), EndTime: now.Add(2 * time.Minute), State: "completed", TokensIn: 9}
	if err := db.SaveSession(newer); !errors.Is(err, errHistoryPending) {
		t.Fatalf("flagged save overtook pending ending: %v", err)
	}
	if _, err := db.SaveSessionEnd(newer, nil, nil); err == nil {
		t.Fatal("second ending overtook first")
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, openErr := NewSQLiteStore(path)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer reopened.Close()
	saved, err := reopened.GetSession(rec.ID)
	if err != nil || saved == nil || !saved.StartTime.Equal(newer.StartTime) || saved.TokensIn != 9 || len(saved.Violations) != 1 || saved.Violations[0].MatchedText != "[REDACTED]" {
		t.Fatalf("unexpected history after final flush: %+v %v", saved, err)
	}
	events, err := reopened.ListEvents(ListEventsOptions{SessionID: rec.ID, Type: EventViolationDetected})
	if err != nil || len(events) != 1 {
		t.Fatalf("violation events: %+v %v", events, err)
	}
	var info ViolationDetectedData
	if err := json.Unmarshal(events[0].Data, &info); err != nil || info.MatchedText != "[REDACTED]" {
		t.Fatal("queued event changed")
	}
}

func TestSessionEndQueueAccountsForOverflowAndShutdown(t *testing.T) {
	db, _ := blockedHistory(t)
	for i := 0; i < maxPendingEndings+1; i++ {
		if _, err := db.SaveSessionEnd(SessionRecord{ID: fmt.Sprint(i)}, nil, nil); err == nil {
			t.Fatal("unavailable store reported success")
		}
	}
	stats := db.HistoryStats()
	if stats.Pending != maxPendingEndings || stats.Dropped != 1 || stats.PendingBytes <= 0 || stats.PendingBytes > maxPendingBytes || !stats.Degraded {
		t.Fatalf("buffer escaped its bounds: %+v", stats)
	}
	if err := db.Close(); err == nil {
		t.Fatal("close concealed an undrained queue")
	}
	stats = db.HistoryStats()
	if stats.Dropped != maxPendingEndings+1 || stats.Pending != 0 || stats.PendingBytes != 0 {
		t.Fatalf("unaccounted records on shutdown: %+v", stats)
	}
}

func TestOversizeFailureRecoversOnNextWrite(t *testing.T) {
	db, _ := blockedHistory(t)
	rec := SessionRecord{ID: "large", CapturedContent: []CapturedRequest{{RequestBody: strings.Repeat("x", maxPendingBytes)}}}
	if _, err := db.SaveSessionEnd(rec, nil, nil); err == nil {
		t.Fatal("oversized failure was hidden")
	}
	if st := db.HistoryStats(); st.Dropped != 1 || st.PendingBytes != 0 || st.Pending != 0 {
		t.Fatalf("oversize retained: %+v", st)
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveSessionEnd(SessionRecord{ID: "small", EndTime: time.Now()}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if st := db.HistoryStats(); st.Degraded || st.Dropped != 1 || st.Recovered != 0 {
		t.Fatalf("stale readiness after successful write: %+v", st)
	}
}

func TestBadEndingDoesNotBlockOtherSessions(t *testing.T) {
	db, path := blockedHistory(t)
	for _, id := range []string{"pending", "also-pending"} {
		if _, err := db.SaveSessionEnd(SessionRecord{ID: id, EndTime: time.Now()}, nil, nil); err == nil {
			t.Fatal("write failure was hidden")
		}
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable; CREATE TRIGGER broken BEFORE INSERT ON sessions WHEN NEW.id='pending' BEGIN SELECT RAISE(ABORT, 'unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveSessionEnd(SessionRecord{ID: "healthy", EndTime: time.Now()}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if st := db.HistoryStats(); !st.Degraded {
		t.Fatalf("pending ending was forgotten: %+v", st)
	}
	if err := db.Close(); err == nil {
		t.Fatal("failed ending missing at shutdown")
	}
	if st := db.HistoryStats(); st.Dropped != 1 || st.Recovered != 1 {
		t.Fatalf("one bad record blocked a healthy one: %+v", st)
	}
	after, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	for _, id := range []string{"also-pending", "healthy"} {
		if saved, readErr := after.GetSession(id); readErr != nil || saved == nil {
			t.Fatalf("missing %q, %v", id, readErr)
		}
	}
}

func TestAnomalyEncodingFailurePreservesHistory(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rec := SessionRecord{ID: "flagged", State: "flagged", StartTime: time.Now(), Violations: []Violation{{RuleName: "legacy"}}}
	if err = db.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	rec.Violations = []Violation{{RuleName: "invalid", Anomaly: &policy.AnomalyEvidence{Score: math.NaN()}}}
	if err = db.SaveSession(rec); err == nil {
		t.Fatal("invalid evidence silently replaced history")
	}
	saved, err := db.GetSession(rec.ID)
	if err != nil || saved == nil || len(saved.Violations) != 1 || saved.Violations[0].RuleName != "legacy" || saved.Violations[0].Anomaly != nil {
		t.Fatalf("prior finding lost: %+v, %v", saved, err)
	}
}

func TestResumedHistoryCarriesOnlyLatestAnomalyPerRule(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "resume.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now().UTC().Truncate(time.Microsecond)
	finding := func(id string, at time.Time) Violation {
		return Violation{RuleName: "burst", EventID: id, Timestamp: at, Anomaly: &policy.AnomalyEvidence{DetectedAt: at, Score: 0.61}}
	}
	first := finding("prior", start.Add(-time.Minute))
	record := SessionRecord{ID: "reuse", State: "killed", StartTime: start.Add(-time.Hour), EndTime: first.Timestamp, Violations: []Violation{first}}
	if err = db.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	original := finding("on-kill", start.Add(time.Second))
	record.StartTime = start
	record.EndTime = start.Add(2 * time.Second)
	record.Violations = []Violation{original}
	if _, err = db.SaveSessionEnd(record, nil, nil); err != nil {
		t.Fatal(err)
	}
	record.Metadata = map[string]string{"resumed": "true"}
	record.State = "flagged"
	record.Violations = nil
	check := func(want string) {
		t.Helper()
		if saveErr := db.SaveSession(record); saveErr != nil {
			t.Fatal(saveErr)
		}
		row, getErr := db.GetSession(record.ID)
		if getErr != nil || row == nil || len(row.Violations) != 2 || row.Violations[0].EventID != "prior" || row.Violations[1].EventID != want || row.Violations[1].Anomaly == nil {
			t.Fatalf("want prior instance plus %s: %+v %v", want, row, getErr)
		}
	}
	check("on-kill")
	check("on-kill")
	record.Violations = []Violation{finding("new", start.Add(3*time.Second))}
	check("new")
	// A delayed update from before resume cannot roll back the finding.
	record.Violations = []Violation{original}
	check("new")
	record.Violations = nil
	check("new")
}

func TestLateKillPreservesResumedCompletion(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "endings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now().UTC()
	completed := SessionRecord{ID: "late", State: "completed", StartTime: start, EndTime: start.Add(3 * time.Second), RequestCount: 9, Metadata: map[string]string{"resumed": "true"}, Violations: []Violation{{RuleName: "resumed", EventID: "after", Timestamp: start.Add(2 * time.Second)}}}
	if _, err = db.SaveSessionEnd(completed, nil, nil); err != nil {
		t.Fatal(err)
	}
	killed := SessionRecord{ID: completed.ID, State: "killed", StartTime: start, EndTime: start.Add(time.Second), RequestCount: 2, Violations: []Violation{{RuleName: "burst", EventID: "before", Timestamp: start.Add(time.Millisecond), Anomaly: &policy.AnomalyEvidence{Score: 0.7}}}}
	if _, err = db.SaveSessionEnd(killed, nil, nil); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetSession(completed.ID)
	if err != nil || row == nil || row.State != completed.State || row.RequestCount != completed.RequestCount || !row.EndTime.Equal(completed.EndTime) {
		t.Fatalf("late kill replaced completion: %+v, %v", row, err)
	}
	if len(row.Violations) != 2 || row.Violations[0].EventID != "before" || row.Violations[1].EventID != "after" {
		t.Fatalf("missing findings: %+v", row.Violations)
	}
	for _, kind := range []EventType{EventSessionEnded, EventViolationDetected} {
		events, err := db.ListEvents(ListEventsOptions{SessionID: completed.ID, Type: kind})
		if err != nil || len(events) != 2 {
			t.Fatalf("got %d %s events, want two: %v", len(events), kind, err)
		}
	}
}
