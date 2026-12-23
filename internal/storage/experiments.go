package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"
)

// Experiment is a retrospective decision supplied by a trusted evaluator.
// Exactly one source links it to live outcomes or offline replay evidence.
type Experiment struct {
	Comparison        *ComparisonPlan `json:"comparison,omitempty"`
	ExperimentID      string          `json:"experiment_id"`
	ProblemID         string          `json:"problem_id"`
	Source            string          `json:"source"`
	BaselineRevision  string          `json:"baseline_revision"`
	CandidateRevision string          `json:"candidate_revision"`
	WorkloadSHA256    string          `json:"workload_sha256"`
	Change            string          `json:"change"`
	Hypothesis        string          `json:"hypothesis"`
	ExpectedEffect    string          `json:"expected_effect"`
	SelectionCriteria string          `json:"selection_criteria"`
	Decision          string          `json:"decision"`
	Reason            string          `json:"reason"`
	Runs              *ExperimentRuns `json:"runs,omitempty"`
	KV                *KVReplay       `json:"kv,omitempty"`
}

type ExperimentRuns struct {
	Baseline  RunReference `json:"baseline"`
	Candidate RunReference `json:"candidate"`
}

type RunReference struct {
	ExecutionID string    `json:"execution_id"`
	StartTime   time.Time `json:"start_time"`
}

// KVReplay keeps only aggregate measurements per trial. The digest identifies
// the checksum inventory in the private archive. Raw traces stay there.
type KVReplay struct {
	EvidenceSHA256 string    `json:"evidence_sha256"`
	Rate           int       `json:"rate"`
	Groups         []KVGroup `json:"groups"`
}

type KVGroup struct {
	Stage       string    `json:"stage"`
	Driver      string    `json:"driver"`
	ValidRounds *int      `json:"valid_rounds"`
	Late        *int      `json:"late"`
	Trials      []KVTrial `json:"trials"`
}

type KVTrial struct {
	Round          int     `json:"round"`
	Build          string  `json:"build"`
	Profile        string  `json:"profile"`
	Requests       int     `json:"requests"`
	Switches       *int    `json:"switches"`
	UncachedTokens *int64  `json:"uncached_tokens"`
	P50MS          float64 `json:"p50_ms"`
	P95MS          float64 `json:"p95_ms"`
	RPS            float64 `json:"rps"`
	Late           *int    `json:"late"`
}

type ExperimentView struct {
	Report *ComparisonReport `json:"comparison_report,omitempty"`
	Experiment
	RecordedAt time.Time    `json:"recorded_at"`
	Baseline   *TaskOutcome `json:"baseline_outcome,omitempty"`
	Candidate  *TaskOutcome `json:"candidate_outcome,omitempty"`
}

type ExperimentPage struct {
	Experiments []ExperimentView `json:"experiments"`
	NextBefore  string           `json:"next_before,omitempty"`
}

var (
	ErrComparisonDecision = errors.New("comparison does not support acceptance")
	ErrExperimentConflict = errors.New("a different experiment is already recorded")
	ErrExperimentRuns     = errors.New("matching evaluated runs required")
)

// RecordExperiment freezes the verdicts at first submission. Resolve retries
// before looking up runs, since the original sessions may have since expired.
func (s *SQLiteStore) RecordExperiment(ctx context.Context, client, evaluator string, e Experiment) (*ExperimentView, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var prior string
	err = tx.QueryRowContext(ctx, `
		SELECT payload FROM experiments WHERE client=? AND evaluator=? AND experiment_id=?`,
		client, evaluator, e.ExperimentID).Scan(&prior)
	if err == nil {
		var v ExperimentView
		if err = json.Unmarshal([]byte(prior), &v); err != nil {
			return nil, false, err
		}
		if !reflect.DeepEqual(v.Experiment, e) {
			return nil, false, ErrExperimentConflict
		}
		return &v, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	v := &ExperimentView{Experiment: e, RecordedAt: time.Now().UTC()}
	if e.Runs != nil {
		v.Baseline, err = s.verifiedResult(ctx, tx, client, evaluator, e.Runs.Baseline, e.BaselineRevision)
		if err != nil {
			return nil, false, err
		}
		v.Candidate, err = s.verifiedResult(ctx, tx, client, evaluator, e.Runs.Candidate, e.CandidateRevision)
		if err != nil {
			return nil, false, err
		}
		if v.Baseline.TaskID != v.Candidate.TaskID || v.Baseline.EvaluatorVersion != v.Candidate.EvaluatorVersion {
			return nil, false, ErrExperimentRuns
		}
	}
	if e.Comparison != nil {
		v.Report, err = s.compareInTx(ctx, tx, client, evaluator, e.Comparison)
		if err != nil {
			return nil, false, err
		}
		if e.Decision == "accepted" && v.Report.Status != "ready_for_review" {
			return nil, false, ErrComparisonDecision
		}
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, false, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO experiments(client,evaluator,experiment_id,problem_id,recorded_at,payload)
		VALUES (?,?,?,?,?,?)`, client, evaluator, e.ExperimentID, e.ProblemID, v.RecordedAt, string(payload))
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return v, true, nil
}

func (s *SQLiteStore) verifiedResult(ctx context.Context, tx *sql.Tx, client, evaluator string, ref RunReference, revision string) (*TaskOutcome, error) {
	v, _, err := s.outcomeInTx(ctx, tx, client, evaluator, ref.ExecutionID, ref.StartTime, nil)
	if err != nil {
		return nil, err
	}
	if v == nil || !ref.StartTime.Equal(v.StartTime) || v.Outcome == nil || v.Outcome.ConfigVersion != revision {
		return nil, ErrExperimentRuns
	}
	return v.Outcome, nil
}

// Experiments uses the previous page's last experiment ID as a scoped
// cursor. Never expose a global sequence number to a reporter.
func (s *SQLiteStore) Experiments(ctx context.Context, client, evaluator, problem, before string, limit int) (ExperimentPage, error) {
	page := ExperimentPage{Experiments: []ExperimentView{}}
	if limit < 1 || limit > 50 {
		return page, errors.New("invalid experiment page size")
	}
	query := `SELECT payload FROM experiments WHERE client=? AND evaluator=? AND problem_id=?`
	args := []any{client, evaluator, problem}
	if before != "" {
		query += ` AND seq < (
			SELECT seq FROM experiments WHERE client=? AND evaluator=? AND problem_id=? AND experiment_id=?
		)`
		args = append(args, client, evaluator, problem, before)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY seq DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Experiments) == limit {
			page.NextBefore = page.Experiments[limit-1].ExperimentID
			break
		}
		var data string
		var v ExperimentView
		if err = rows.Scan(&data); err != nil {
			return page, err
		}
		if err = json.Unmarshal([]byte(data), &v); err != nil {
			return page, err
		}
		page.Experiments = append(page.Experiments, v)
	}
	return page, rows.Err()
}
