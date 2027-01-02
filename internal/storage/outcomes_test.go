package storage

import (
	"path/filepath"
	"testing"
	"time"
)

// A failed attempt to replace a session must not orphan its earlier outcome.
// A successful replacement by a pre-outcomes writer must not inherit it.
func TestOutcomeSessionReplacement(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	first := time.Now().UTC()
	rec := SessionRecord{ID: "team:job", State: "timeout", StartTime: first, EndTime: first.Add(time.Minute), Metadata: map[string]string{"client": "team"}}
	if err = store.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	report := TaskOutcome{TaskID: "t", Status: "passed", Agent: "a", Model: "m", AgentVersion: "v1", EvaluatorVersion: "v1", ConfigVersion: "c"}
	original, created, err := store.Outcome(ctx, "team", "ci", "job", first, &report)
	if err != nil || !created {
		t.Fatalf("first report created=%v err=%v", created, err)
	}
	if _, err = store.db.Exec(`CREATE TRIGGER reject_save BEFORE INSERT ON sessions
        BEGIN SELECT RAISE(ABORT, 'simulated failure'); END`); err != nil {
		t.Fatal(err)
	}
	rec.StartTime = first.Add(time.Hour)
	rec.EndTime = rec.StartTime.Add(time.Minute)
	if err = store.SaveSession(rec); err == nil {
		t.Fatal("expected save to fail")
	}
	got, _, err := store.Outcome(ctx, "team", "ci", "job", time.Time{}, nil)
	if err != nil || got == nil || got.Outcome == nil || got.RecordedAt == nil || !got.RecordedAt.Equal(*original.RecordedAt) {
		t.Fatalf("rollback lost original report: %v", err)
	}
	// A writer that knows only the sessions table changes the instance.
	if _, err = store.db.Exec("UPDATE sessions SET start_time=?, end_time=? WHERE id=?", rec.StartTime, rec.EndTime, rec.ID); err != nil {
		t.Fatal(err)
	}
	got, _, err = store.Outcome(ctx, "team", "ci", "job", time.Time{}, nil)
	if err != nil || got == nil || got.Outcome != nil || got.RecordedAt != nil {
		t.Fatalf("old verdict visible after reuse: %v", err)
	}
	if _, created, err = store.Outcome(ctx, "team", "ci", "job", rec.StartTime, &report); err != nil || !created {
		t.Fatalf("cannot record new instance: %v", err)
	}
}
