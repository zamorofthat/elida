package storage

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func userVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func setUserVersion(t *testing.T, path string, v int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// PRAGMA takes no bound parameter; v is a test constant.
	if _, err := db.Exec("PRAGMA user_version = " + strconv.Itoa(v)); err != nil {
		t.Fatal(err)
	}
}

// A new database, and one written by a release from before the version was
// recorded (user_version 0), are stamped with this release's schema version.
func TestStoreStampsTheSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "elida.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if got := userVersion(t, path); got != SchemaVersion {
		t.Fatalf("a new database has schema version %d, want %d", got, SchemaVersion)
	}

	setUserVersion(t, path, 0) // as an earlier release left it
	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("a database from before the version was recorded was refused: %v", err)
	}
	_ = store.Close()
	if got := userVersion(t, path); got != SchemaVersion {
		t.Fatalf("an older database was left at schema version %d, want %d", got, SchemaVersion)
	}
}

// A database a newer release has opened is refused, untouched, with an error
// that says what to do: this binary cannot know what the newer schema means.
func TestStoreRefusesADatabaseFromANewerRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "elida.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	setUserVersion(t, path, SchemaVersion+1)

	store, err = NewSQLiteStore(path)
	if err == nil {
		_ = store.Close()
		t.Fatal("a database from a newer release was opened")
	}
	for _, want := range []string{"newer", "backup"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if got := userVersion(t, path); got != SchemaVersion+1 {
		t.Errorf("the refused database's schema version was changed to %d", got)
	}
}

func TestLegacySchemaAddsAgentEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the sessions table independently of today's migration, using
	// the version 1 layout from before agent history was introduced.
	_, err = db.Exec(`
		PRAGMA user_version = 1;
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY, state TEXT NOT NULL,
			start_time DATETIME NOT NULL, end_time DATETIME NOT NULL, duration_ms INTEGER NOT NULL,
			request_count INTEGER NOT NULL DEFAULT 0, bytes_in INTEGER NOT NULL DEFAULT 0,
			bytes_out INTEGER NOT NULL DEFAULT 0, tokens_in INTEGER NOT NULL DEFAULT 0,
			tokens_out INTEGER NOT NULL DEFAULT 0, tokens_cached INTEGER NOT NULL DEFAULT 0,
			cache_by_backend TEXT, backend TEXT NOT NULL, client_addr TEXT NOT NULL,
			metadata TEXT, captured_content TEXT, violations TEXT,
			fingerprint_distance REAL DEFAULT 0, fingerprint_bucket TEXT DEFAULT '',
			fingerprint_class TEXT DEFAULT '', semantic_shadow TEXT DEFAULT '',
			semantic_decisions TEXT DEFAULT '', correlation_shadow TEXT DEFAULT '',
			panel_opinions TEXT DEFAULT '', created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			instruction_hash TEXT, instruction_file_type TEXT, prior_history TEXT DEFAULT '', failover TEXT DEFAULT ''
		);
		INSERT INTO sessions (id,state,start_time,end_time,duration_ms,backend,client_addr,request_count,tokens_cached)
		VALUES ('pre-lineage','completed','2026-01-01 00:00:00','2026-01-01 00:00:01',1000,'legacy','localhost',3,42);
	`)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	record, err := reopened.GetSession("pre-lineage")
	if err != nil || record == nil || record.Backend != "legacy" || record.RequestCount != 3 || record.TokensCached != 42 {
		t.Fatal("existing session history did not survive migration", err)
	}
	var count int
	if err = reopened.DB().QueryRow("SELECT COUNT(*) FROM agent_events").Scan(&count); err != nil || count != 0 {
		t.Fatal("expected empty agent history without enabling agent controls", err)
	}
	if userVersion(t, path) != SchemaVersion {
		t.Fatal("wrong version after additive migration")
	}
}
