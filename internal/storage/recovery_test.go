package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRecoveryReserveAndReplay(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%v", strict), func(t *testing.T) {
			db, path := blockedHistory(t)
			dir := filepath.Join(t.TempDir(), "queue")
			const budget = 1 << 20
			if err := db.EnableRecovery(dir, budget, strict); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			record := SessionRecord{ID: "first", StartTime: now, EndTime: now.Add(time.Second), State: "completed", Metadata: map[string]string{"fixture": strings.Repeat("x", 930_000)}}
			if _, err := db.SaveSessionEnd(record, nil, nil); err == nil {
				t.Fatal("blocked history reported success")
			}
			st := db.HistoryStats()
			if !st.Durable || st.Pending != 1 || st.CapacityBytes != budget || st.UsedBytes < budget-st.ReserveBytes || st.AdmissionBlocked != strict || db.CanStartSession() == strict {
				t.Fatalf("reserve: %+v", st)
			}
			record.Metadata["fixture"] = "updated"
			if _, err := db.SaveSessionEnd(SessionRecord{ID: "small", StartTime: now, EndTime: now.Add(time.Second)}, nil, nil); err == nil {
				t.Fatal("did not queue in-flight ending")
			}
			if _, err := db.SaveSessionEnd(SessionRecord{ID: "too-big", CapturedContent: []CapturedRequest{{RequestBody: strings.Repeat("y", budget)}}}, nil, nil); err == nil {
				t.Fatal("overflow reported success")
			}
			if st = db.HistoryStats(); st.Pending != 2 || st.Dropped != 1 || st.QueueFailures == 0 || st.UsedBytes > budget {
				t.Fatalf("capacity accounting: %+v", st)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(dir, "recovery.db"))
			if err != nil || info.Size() > budget || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
				t.Fatalf("queue file: %v %v", info, err)
			}
			reopened, openErr := NewSQLiteStore(path)
			if openErr != nil {
				t.Fatal(openErr)
			}
			defer reopened.Close()
			if bindErr := reopened.EnableRecovery(dir, budget, strict); bindErr != nil {
				t.Fatal(bindErr)
			}
			if reopened.HistoryStats().Pending != 2 {
				t.Fatal("lost queued endings on restart")
			}
			if _, execErr := reopened.DB().Exec("DROP TRIGGER unavailable"); execErr != nil {
				t.Fatal(execErr)
			}
			waitRecovery(t, reopened)
			got, readErr := reopened.GetSession("first")
			if readErr != nil || got == nil || len(got.Metadata["fixture"]) != 930_000 {
				t.Fatal("queued snapshot was not immutable")
			}
			if st = reopened.HistoryStats(); st.Recovered != 2 || st.PendingBytes != 0 || st.AdmissionBlocked || !reopened.CanStartSession() {
				t.Fatalf("failed to reopen: %+v", st)
			}
		})
	}
}

func waitRecovery(t *testing.T, db *SQLiteStore) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if !db.HistoryStats().Degraded {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery still pending: %+v", db.HistoryStats())
}

func TestRecoveryQueueIdentityAndReusedID(t *testing.T) {
	db, path := blockedHistory(t)
	dir := filepath.Join(t.TempDir(), "queue")
	if err := db.EnableRecovery(dir, 4<<20, true); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < 37; i++ {
		start := now.Add(time.Duration(i) * time.Minute)
		if _, err := db.SaveSessionEnd(SessionRecord{ID: "reused", StartTime: start, EndTime: start.Add(time.Second), TokensIn: int64(i + 1)}, nil, nil); err == nil {
			t.Fatal("failed to queue")
		}
	}
	if err := db.MarkResumed(t.Context(), "reused", now); !errors.Is(err, errHistoryPending) {
		t.Fatalf("resume while queued: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := NewSQLiteStore(filepath.Join(t.TempDir(), "other.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if bindErr := other.EnableRecovery(dir, 4<<20, true); bindErr == nil {
		t.Fatal("queue accepted by different database")
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, execErr := reopened.DB().Exec("DROP TRIGGER unavailable"); execErr != nil {
		t.Fatal(execErr)
	}
	if bindErr := reopened.EnableRecovery(dir, 4<<20, true); bindErr != nil {
		t.Fatal(bindErr)
	}
	waitRecovery(t, reopened)
	got, readErr := reopened.GetSession("reused")
	if readErr != nil || got == nil || got.TokensIn != 37 || got.Integrity == nil || got.Integrity.EventCount != 74 {
		t.Fatal("replay lost ordering or duplicated events")
	}
	if st := reopened.HistoryStats(); st.Recovered != 37 || st.Pending != 0 {
		t.Fatalf("replay: %+v", st)
	}
}

func TestRecoveryRefusesSharedQueueAndMissingQueue(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	path := filepath.Join(t.TempDir(), "history.db")
	open := func() *SQLiteStore {
		s, err := NewSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	first := open()
	if err := first.EnableRecovery(dir, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	if err := open().EnableRecovery(dir, 1<<20, true); err == nil {
		t.Fatal("second writer obtained queue")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := open()
	if err := restarted.EnableRecovery(dir, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	if err := open().EnableRecovery(dir, 1<<20, true); err == nil {
		t.Fatal("second writer obtained queue after restart")
	}
	if err := restarted.Close(); err != nil {
		t.Fatal(err)
	}
	if err := open().EnableRecovery(filepath.Join(t.TempDir(), "other"), 1<<20, true); err == nil {
		t.Fatal("new queue silently replaced original")
	}
}

func TestRecoveryRefusesForeignFilesAndEmptyQueueReuse(t *testing.T) {
	dir := t.TempDir()
	first, err := NewSQLiteStore(filepath.Join(dir, "recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(filepath.Join(dir, "recovery.db"), 0600); err != nil {
		t.Fatal(err)
	}
	db, _ := blockedHistory(t)
	if err = db.EnableRecovery(dir, 1<<20, true); err == nil {
		t.Fatal("accepted another history file as recovery.db")
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err = db.EnableRecovery(empty, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	second, _ := blockedHistory(t)
	if err = second.EnableRecovery(empty, 1<<20, true); err == nil {
		t.Fatal("reassigned a bound but unused queue to another history database")
	}
}

func TestRecoveryQueueWriteFailureFallsBackAndReopens(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.EnableRecovery(filepath.Join(t.TempDir(), "queue"), 1<<20, true); err != nil {
		t.Fatal(err)
	}
	queue := db.history.queue.db
	if _, err = queue.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec := SessionRecord{ID: "direct", StartTime: now, EndTime: now.Add(time.Second), TokensIn: 5}
	if _, err = db.SaveSessionEnd(rec, nil, nil); err != nil {
		t.Fatal(err)
	}
	if stats := db.HistoryStats(); !stats.AdmissionBlocked || stats.QueueFailures != 1 || stats.Dropped != 0 || stats.Pending != 0 {
		t.Fatalf("failed queue write: %+v", stats)
	}
	if _, err = queue.Exec("PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	waitRecovery(t, db)
	if !db.CanStartSession() {
		t.Fatal("strict admission did not resume")
	}
	rec.ID = "after"
	if _, err = db.SaveSessionEnd(rec, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"direct", "after"} {
		got, readErr := db.GetSession(id)
		if readErr != nil || got == nil || got.Integrity == nil || got.Integrity.EventCount != 2 {
			t.Fatalf("incomplete history for %s: %v", id, readErr)
		}
	}
}

func TestRecoveryReserveBoundary(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		available, blockSize uint64
		reserve              int64
		want                 bool
	}{
		{"at reserve", 2, 4096, 8192, false},
		{"one byte above", 2, 4096, 8191, true},
		{"one byte below", 2, 4096, 8193, false},
		{"large volume", 1 << 52, 4096, 8192, true},
		{"invalid block size", 1, 0, 8192, false},
		{"invalid reserve", 1, 4096, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := recoveryQueue{reserve: tc.reserve}
			if got := q.aboveReserve(tc.available, tc.blockSize); got != tc.want {
				t.Fatalf("aboveReserve = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecoveryRejectsQueueSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.db")
	if err := os.WriteFile(outside, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "recovery.db")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	db, _ := blockedHistory(t)
	if err := db.EnableRecovery(dir, 1<<20, true); err == nil {
		t.Fatal("accepted a symlink as the recovery queue")
	}
	if info, err := os.Stat(outside); err != nil || info.Size() != 0 {
		t.Fatal("target outside the recovery directory changed")
	}
}
