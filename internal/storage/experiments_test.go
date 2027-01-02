package storage

import (
	"path/filepath"
	"sync"
	"testing"
)

func TestExperimentRestartAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	var wg sync.WaitGroup
	created := make(chan bool, 8)
	for range cap(created) {
		wg.Go(func() {
			_, fresh, recordErr := db.RecordExperiment(ctx, "team", "ci", Experiment{ExperimentID: "one", ProblemID: "spill", Source: "kv_replay"})
			if recordErr != nil {
				t.Error(recordErr)
			}
			created <- fresh
		})
	}
	wg.Wait()
	close(created)
	n := 0
	for fresh := range created {
		if fresh {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("created %d times", n)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	page, err := db.Experiments(ctx, "team", "ci", "spill", "", 10)
	if err != nil || len(page.Experiments) != 1 || page.Experiments[0].RecordedAt.IsZero() {
		t.Fatal(page, err)
	}
	if _, err = db.db.Exec("UPDATE experiments SET recorded_at='2001-01-01 00:00:00'"); err != nil {
		t.Fatal(err)
	}
	result, err := db.SweepRetention(ctx, RetentionPolicy{HistoryDays: 1})
	if err != nil || result.Experiments != 1 || result.Total() != 1 {
		t.Fatal(result, err)
	}
	page, err = db.Experiments(ctx, "team", "ci", "spill", "", 10)
	if err != nil || len(page.Experiments) != 0 {
		t.Fatal(page, err)
	}
}
