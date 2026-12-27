package main

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

// The child exits without running Close. In the second case the history
// transaction commits but the queue acknowledgement fails before exit.
func TestDurableHistoryCrash(t *testing.T) {
	if path := os.Getenv("ELIDA_TEST_RECOVERY_CONFIG"); path != "" {
		a := openRecoveryApp(t, path)
		if os.Getenv("ELIDA_TEST_RECOVERY_PAUSE") == "history" {
			if _, err := a.sqliteStore.DB().Exec("PRAGMA max_page_count=1"); err != nil {
				t.Fatal(err)
			}
		}
		a.cfg.Policy.Enabled = true
		a.cfg.Policy.Preset = "standard"
		a.cfg.Policy.Rules = nil
		a.cfg.ApplyPolicyPreset()
		if err := a.setupPolicyEngine(); err != nil {
			t.Fatal(err)
		}
		sess := a.manager.GetOrCreate("before-crash", "backend", "client")
		sess.SetMetadata("large", string(make([]byte, 65536)))
		sess.AddTokens(7, 2)
		triggerCompoundFinding(t, a, sess)
		if !a.manager.Kill(sess.ID) {
			t.Fatal("kill failed")
		}
		if a.sqliteStore.HistoryStats().Pending != 1 {
			t.Fatal("no durable ending pending at crash")
		}
		saved, readErr := a.sqliteStore.GetSession(sess.ID)
		if readErr != nil || (saved != nil) != (os.Getenv("ELIDA_TEST_RECOVERY_PAUSE") == "ack") {
			t.Fatalf("unexpected history state at crash: persisted=%v err=%v", saved != nil, readErr)
		}
		os.Exit(37)
	}
	for _, stage := range []string{"history", "ack"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			queue := filepath.Join(dir, "recovery")
			yaml := "backend: http://127.0.0.1:8181\nstorage:\n  enabled: true\n  path: " + strconv.Quote(filepath.Join(dir, "history.db")) + "\n  recovery:\n    enabled: true\n    path: " + strconv.Quote(queue) + "\n    max_size: 8MB\n    mode: strict\n"
			if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
				t.Fatal(err)
			}
			if stage == "ack" {
				setAckFailure(t, path, queue, true)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDurableHistoryCrash$")
			cmd.Env = append(os.Environ(), "ELIDA_TEST_RECOVERY_CONFIG="+path, "ELIDA_TEST_RECOVERY_PAUSE="+stage)
			out, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 37 {
				t.Fatalf("child failed before simulated crash: %v %s", err, out)
			}
			if stage == "ack" {
				setAckFailure(t, path, queue, false)
			}
			for n := 0; n < 2; n++ {
				a := openRecoveryApp(t, path)
				saved, readErr := a.sqliteStore.GetSession("before-crash")
				if readErr != nil || saved == nil || saved.TokensIn != 7 || saved.Integrity == nil || saved.Integrity.EventCount != 3 {
					t.Fatalf("ending incomplete after restart %d: %v", n, readErr)
				}
				checkCompoundHistory(t, a.sqliteStore, "before-crash")
				for _, kind := range []storage.EventType{storage.EventSessionEnded, storage.EventTokensUsed} {
					events, listErr := a.sqliteStore.ListEvents(storage.ListEventsOptions{SessionID: "before-crash", Type: kind})
					if listErr != nil || len(events) != 1 {
						t.Fatalf("%s after restart: %d, %v", kind, len(events), listErr)
					}
				}
				if st := a.sqliteStore.HistoryStats(); st.Pending != 0 || st.Dropped != 0 {
					t.Fatalf("queue after restart: %+v", st)
				}
				if closeErr := a.sqliteStore.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
			}
		})
	}
}

func openRecoveryApp(t *testing.T, path string) *app {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg, manager: session.NewManager(session.NewMemoryStore(), time.Minute)}
	a.initSQLiteStorage()
	a.initSessionEndCallback()
	return a
}

func setAckFailure(t *testing.T, path, dir string, enable bool) {
	t.Helper()
	query := "DROP TRIGGER stop_ack"
	if enable {
		a := openRecoveryApp(t, path)
		if err := a.sqliteStore.Close(); err != nil {
			t.Fatal(err)
		}
		query = "CREATE TRIGGER stop_ack BEFORE DELETE ON pending BEGIN SELECT RAISE(ABORT,'crash before ack'); END"
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(query); err != nil {
		t.Fatal(err)
	}
}
