package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A session's token counts must outlive it: the dashboard shows ended
// sessions from history.
func TestSessionTokensAreSavedToHistory(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now()
	if err = store.SaveSession(SessionRecord{ID: "s1", State: "timeout", StartTime: now.Add(-time.Minute), EndTime: now, Backend: "b", ClientAddr: "c", TokensIn: 4072, TokensOut: 60, TokensCached: 4000}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession("s1")
	if err != nil || got == nil {
		t.Fatalf("GetSession: %v %v", got, err)
	}
	if got.TokensIn != 4072 || got.TokensOut != 60 || got.TokensCached != 4000 {
		t.Errorf("GetSession tokens = %d / %d (%d cached), want 4072 / 60 (4000 cached)", got.TokensIn, got.TokensOut, got.TokensCached)
	}
	list, err := store.ListSessions(ListSessionsOptions{Limit: 10})
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSessions: %d %v", len(list), err)
	}
	if list[0].TokensIn != 4072 || list[0].TokensOut != 60 || list[0].TokensCached != 4000 {
		t.Errorf("ListSessions tokens = %d / %d (%d cached), want 4072 / 60 (4000 cached)", list[0].TokensIn, list[0].TokensOut, list[0].TokensCached)
	}
}

// A database written before the token columns existed still opens, and its
// old rows read as zero tokens.
func TestSessionTokenColumnsAreAddedToAnExistingDatabase(t *testing.T) {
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
	for _, col := range []string{"tokens_in", "tokens_out", "tokens_cached"} {
		if _, err = db.Exec("ALTER TABLE sessions DROP COLUMN " + col); err != nil {
			t.Fatalf("dropping %s to imitate an old database: %v", col, err)
		}
	}
	db.Close()

	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.GetSession("old")
	if err != nil || got == nil {
		t.Fatalf("GetSession on a migrated database: %v %v", got, err)
	}
	if got.TokensIn != 0 || got.TokensOut != 0 {
		t.Errorf("old row tokens = %d / %d, want 0 / 0", got.TokensIn, got.TokensOut)
	}
}
