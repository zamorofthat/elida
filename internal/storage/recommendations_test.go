package storage

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestRecommendationPersistenceAndExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.db")
	db, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	e, _, err := db.RecordExperiment(ctx, "team", "ci", Experiment{ProblemID: "compile", ExperimentID: "first", BaselineRevision: "A", CandidateRevision: "B"})
	if err != nil {
		t.Fatal(err)
	}
	p := Recommendation{ProposalID: "next", ProblemID: "compile", CandidateRevision: "C", RollbackRevision: "A",
		Evidence: Citation{ExperimentID: "first", RecordedAt: e.RecordedAt}, Optimizer: "local", Objective: "success"}
	var wg sync.WaitGroup
	results := make(chan bool, 6)
	for range cap(results) {
		wg.Go(func() {
			_, fresh, recordErr := db.Propose(ctx, "team", "ci", p)
			if recordErr != nil {
				t.Error(recordErr)
			}
			results <- fresh
		})
	}
	wg.Wait()
	close(results)
	n := 0
	for created := range results {
		if created {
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
	v, err := db.Recommendation(ctx, "team", "ci", "next")
	if err != nil || v == nil || v.Status != "pending" {
		t.Fatal(v, err)
	}
	if _, err = db.db.Exec("UPDATE experiments SET recorded_at=?", time.Now().AddDate(0, 0, -3)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SweepRetention(ctx, RetentionPolicy{HistoryDays: 1}); err != nil {
		t.Fatal(err)
	}
	v, err = db.Recommendation(ctx, "team", "ci", "next")
	if err != nil || v != nil {
		t.Fatal(v, err)
	}
}
