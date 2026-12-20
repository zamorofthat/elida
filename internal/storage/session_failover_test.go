package storage

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"elida/internal/session"
)

// A session's failover record must outlive it: once the session ends, the
// dashboard shows it from history.
func TestSessionFailoverRecordIsSavedToHistory(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Millisecond)
	events := []session.FailoverEvent{
		{Time: now.Add(-30 * time.Second), From: "anthropic", To: "local", Reason: "connection_refused", Translated: true},
		{Time: now.Add(-10 * time.Second), From: "local", To: "anthropic", Reason: "server_error"},
	}
	dropped := map[string]int{"thinking": 3, "cache_control": 12}
	if err = store.SaveSession(SessionRecord{ID: "s1", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now,
		Backend: "local", ClientAddr: "c", FailoverEvents: events, TranslationDropped: dropped}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession("s1")
	if err != nil || got == nil {
		t.Fatalf("GetSession: %v %v", got, err)
	}
	if len(got.FailoverEvents) != 2 || !got.FailoverEvents[0].Time.Equal(events[0].Time) {
		t.Fatalf("events = %+v, want %+v", got.FailoverEvents, events)
	}
	for i := range events {
		got.FailoverEvents[i].Time = events[i].Time
	}
	if !reflect.DeepEqual(got.FailoverEvents, events) || !reflect.DeepEqual(got.TranslationDropped, dropped) {
		t.Errorf("record = %+v / %v, want %+v / %v", got.FailoverEvents, got.TranslationDropped, events, dropped)
	}

	if err = store.SaveSession(SessionRecord{ID: "s2", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now, Backend: "b", ClientAddr: "c"}); err != nil {
		t.Fatal(err)
	}
	if got, _ = store.GetSession("s2"); got.FailoverEvents != nil || got.TranslationDropped != nil {
		t.Errorf("a session that never failed over reads back %+v / %v, want nothing", got.FailoverEvents, got.TranslationDropped)
	}
}

// A database written before the failover column existed still opens, and
// its old rows read as having no failover record.
func TestSessionFailoverColumnIsAddedToAnExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err = store.SaveSession(SessionRecord{ID: "old", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now, Backend: "b", ClientAddr: "c"}); err != nil {
		t.Fatal(err)
	}
	store.Close()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("ALTER TABLE sessions DROP COLUMN failover"); err != nil {
		t.Fatalf("dropping failover to imitate an old database: %v", err)
	}
	db.Close()

	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer store.Close()
	got, err := store.GetSession("old")
	if err != nil || got == nil || got.FailoverEvents != nil || got.TranslationDropped != nil {
		t.Errorf("old row = %+v, %v; want it readable with no failover record", got, err)
	}
	if err = store.SaveSession(SessionRecord{ID: "new", State: "timeout", StartTime: now, EndTime: now, Backend: "b", ClientAddr: "c",
		FailoverEvents: []session.FailoverEvent{{From: "a", To: "b", Reason: "timeout"}}}); err != nil {
		t.Fatalf("saving to the migrated database: %v", err)
	}
	if got, _ = store.GetSession("new"); len(got.FailoverEvents) != 1 {
		t.Errorf("migrated database lost the record: %+v", got.FailoverEvents)
	}
}

func TestAgreementHistory(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a := &session.Agreement{Version: 1, Hash: "digest", Terms: session.Terms{Model: "demo", Tools: map[string]string{"read": "schema"}}}
	now := time.Now()
	if err = store.SaveSession(SessionRecord{ID: "demo", StartTime: now, EndTime: now, Agreement: a}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession("demo")
	if err != nil || got == nil || !reflect.DeepEqual(got.Agreement, a) {
		t.Fatalf("history round trip: %+v %v", got, err)
	}
}
