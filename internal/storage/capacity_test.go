package storage

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestSaveSessionRecoversFromFullDatabase(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now()
	rec := SessionRecord{
		ID: "prior", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now,
		Metadata: map[string]string{"state": "preserve"},
	}
	if err := store.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := store.GetSession(rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || got.Metadata["state"] != want {
			t.Fatal("persisted metadata differs from the last committed write")
		}
	}

	// SQLite clamps this to the current page count. A larger value now
	// requires growth and triggers SQLITE_FULL without filling the host disk.
	if _, err := store.db.Exec("PRAGMA max_page_count = 1"); err != nil {
		t.Fatal(err)
	}
	rec.Metadata["state"] = strings.Repeat("z", 1<<20)
	writeErr := store.SaveSession(rec)
	var full *sqlite.Error
	if !errors.As(writeErr, &full) || full.Code() != sqlite3.SQLITE_FULL {
		t.Fatalf("expected SQLITE_FULL, got %v", writeErr)
	}
	check("preserve")

	if _, err := store.db.Exec("PRAGMA max_page_count = 100000"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	check(rec.Metadata["state"])
}
