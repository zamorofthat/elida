package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/control"
	"elida/internal/session"
	"elida/internal/storage"
)

// Fail each stage of a real session ending. A retry must neither lose the
// original snapshot nor append a second set of events after a partial write.
func TestSessionHistoryWriteRecovery(t *testing.T) {
	for _, table := range []string{"sessions", "events", "sdr_integrity"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.db")
			db, openErr := storage.NewSQLiteStore(path)
			if openErr != nil {
				t.Fatal(openErr)
			}
			t.Cleanup(func() { _ = db.Close() })
			store := session.NewMemoryStore()
			a := &app{cfg: &config.Config{Storage: config.StorageConfig{Enabled: true}}, sqliteStore: db, manager: session.NewManager(store, time.Minute)}
			a.initSessionEndCallback()
			h := control.New(store, a.manager, control.WithAuth("admin"), control.WithHistory(db),
				control.WithOutcomeReporters([]config.OutcomeReporter{{Client: "a", Name: "ci", Key: "test"}}))
			defer h.StopStreams()
			get := func(endpoint string, auth bool) *httptest.ResponseRecorder {
				req := httptest.NewRequest("GET", "/control/"+endpoint, nil)
				if auth {
					req.Header.Set("X-API-Key", "admin")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				return w
			}
			checkStats := func(pending int, recovered uint64) {
				t.Helper()
				var stats struct{ History storage.HistoryStats }
				resp := get("stats", true)
				if err := json.Unmarshal(resp.Body.Bytes(), &stats); err != nil || stats.History.Pending != pending || stats.History.Recovered != recovered || stats.History.Dropped != 0 || stats.History.FailedWrites == 0 {
					t.Errorf("unexpected history stats: %s", resp.Body)
				}
			}
			sess := a.manager.GetOrCreate("ended", "backend", "addr")
			fail := "CREATE TRIGGER unavailable BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT, 'storage unavailable'); END"
			recoverSQL := "DROP TRIGGER unavailable"
			if table == "sessions" {
				// Force SQLITE_FULL on the session row without consuming host space.
				// SQLite clamps the limit to the current database size.
				sess.SetMetadata("padding", strings.Repeat("x", 1<<20))
				fail, recoverSQL = "PRAGMA max_page_count = 1", "PRAGMA max_page_count = 100000"
			}
			if _, err := db.DB().Exec(fail); err != nil {
				t.Fatal(err)
			}
			sess.AddTokens(8, 1)
			sess.RecordToolCall("lookup", "function", "request", "private-arguments")
			if !a.manager.Kill(sess.ID) || sess.GetState() != session.Killed {
				t.Fatal("failed write prevented kill")
			}
			if saved, err := db.GetSession(sess.ID); err != nil || saved != nil {
				t.Errorf("partial session persisted or lookup failed: %v", err)
			}
			if events, err := db.ListEvents(storage.ListEventsOptions{SessionID: sess.ID}); err != nil || len(events) != 0 {
				t.Errorf("partial events persisted: %v %v", events, err)
			}
			if ready := get("ready", false); ready.Code != 503 || ready.Body.Len() != 0 || get("health", false).Code != 200 {
				t.Error("expected bodyless 503 readiness and live process")
			}
			if get("stats", false).Code != 401 {
				t.Error("history stats accessible without auth")
			}
			checkStats(1, 0)
			sess.AddTokens(50, 2)
			if _, err := db.DB().Exec(recoverSQL); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for get("ready", false).Code == 503 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if get("ready", false).Code != 200 {
				t.Fatal("storage did not recover")
			}
			checkStats(0, 1)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := storage.NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			saved, err := reopened.GetSession(sess.ID)
			if err != nil || saved == nil || saved.TokensIn != 8 || saved.TokensOut != 1 || saved.Integrity == nil || saved.Integrity.EventCount != 4 {
				t.Fatalf("incomplete restored ending or lookup failed: %v", err)
			}
			for _, kind := range []storage.EventType{storage.EventSessionEnded, storage.EventTokensUsed, storage.EventToolCalled, storage.EventToolSequence} {
				events, err := reopened.ListEvents(storage.ListEventsOptions{SessionID: sess.ID, Type: kind})
				if err != nil || len(events) != 1 {
					t.Errorf("%s: got %d events, %v", kind, len(events), err)
				}
			}
		})
	}
}
