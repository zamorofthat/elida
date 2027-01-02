package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"
)

// A citation binds a specific record even if an ID is reused after expiry.
type Citation struct {
	ExperimentID string    `json:"experiment_id"`
	RecordedAt   time.Time `json:"recorded_at"`
}

// Recommendations carry revision labels and an objective. They never carry
// executable changes, routes, prompts or credentials.
type Recommendation struct {
	ProposalID        string   `json:"proposal_id"`
	ProblemID         string   `json:"problem_id"`
	Optimizer         string   `json:"optimizer"`
	Objective         string   `json:"objective"`
	Evidence          Citation `json:"evidence"`
	CandidateRevision string   `json:"candidate_revision"`
	RollbackRevision  string   `json:"rollback_revision"`
}

type ReviewRequest struct {
	ProposalID  string    `json:"proposal_id"`
	SubmittedAt time.Time `json:"submitted_at"`
	Action      string    `json:"action"`
	Percent     int       `json:"percent,omitempty"`
	Comparison  *Citation `json:"comparison,omitempty"`
}

type ReviewRecord struct {
	ReviewRequest
	Reviewer   string    `json:"reviewer"`
	ReviewedAt time.Time `json:"reviewed_at"`
}

type RecommendationView struct {
	Recommendation
	SubmittedAt time.Time     `json:"submitted_at"`
	Status      string        `json:"status"`
	Review      *ReviewRecord `json:"review,omitempty"`
	FollowUp    *ReviewRecord `json:"follow_up,omitempty"`
}

var (
	ErrProposalConflict = errors.New("proposal or decision conflicts with existing record")
	ErrCitation         = errors.New("matching experiment evidence required")
	ErrCanary           = errors.New("comparison does not qualify for this canary")
)

type recommendationReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *SQLiteStore) Recommendation(ctx context.Context, client, evaluator, id string) (*RecommendationView, error) {
	return readRecommendation(ctx, s.db, client, evaluator, id)
}

func readRecommendation(ctx context.Context, q recommendationReader, client, evaluator, id string) (*RecommendationView, error) {
	var payload string
	err := q.QueryRowContext(ctx, `SELECT payload FROM recommendations
 WHERE client=? AND evaluator=? AND proposal_id=?`, client, evaluator, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result RecommendationView
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func citedExperiment(ctx context.Context, tx *sql.Tx, client, evaluator, problem string, ref Citation) (*ExperimentView, error) {
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT payload FROM experiments
 WHERE client=? AND evaluator=? AND problem_id=? AND experiment_id=?`, client, evaluator, problem, ref.ExperimentID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCitation
	}
	if err != nil {
		return nil, err
	}
	var e ExperimentView
	if err := json.Unmarshal([]byte(payload), &e); err != nil {
		return nil, err
	}
	if !e.RecordedAt.Equal(ref.RecordedAt) {
		return nil, ErrCitation
	}
	return &e, nil
}

// Propose accepts negative evidence as motivation for a new experiment.
// It never counts that evidence as permission to try the change on users.
func (s *SQLiteStore) Propose(ctx context.Context, client, evaluator string, p Recommendation) (*RecommendationView, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	prior, err := readRecommendation(ctx, tx, client, evaluator, p.ProposalID)
	if err != nil {
		return nil, false, err
	}
	if prior != nil {
		if prior.Recommendation != p {
			return nil, false, ErrProposalConflict
		}
		return prior, false, nil
	}
	e, err := citedExperiment(ctx, tx, client, evaluator, p.ProblemID, p.Evidence)
	if err != nil {
		return nil, false, err
	}
	if p.RollbackRevision != e.BaselineRevision && p.RollbackRevision != e.CandidateRevision {
		return nil, false, ErrCitation
	}
	v := &RecommendationView{Recommendation: p, SubmittedAt: time.Now().UTC(), Status: "pending"}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO recommendations(client,evaluator,proposal_id,evidence_id,payload)
 VALUES(?,?,?,?,?)`, client, evaluator, p.ProposalID, p.Evidence.ExperimentID, string(data))
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// ReviewRecommendation records human decisions in the same snapshot as
// their citations. No state transition here grants a deployment capability.
func (s *SQLiteStore) ReviewRecommendation(ctx context.Context, client, evaluator, reviewer string, r ReviewRequest) (*RecommendationView, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	v, err := readRecommendation(ctx, tx, client, evaluator, r.ProposalID)
	if err != nil || v == nil {
		return v, err
	}
	if !r.SubmittedAt.Equal(v.SubmittedAt) {
		return nil, ErrProposalConflict
	}
	for _, prior := range []*ReviewRecord{v.Review, v.FollowUp} {
		if prior != nil && prior.Reviewer == reviewer && reflect.DeepEqual(prior.ReviewRequest, r) {
			return v, nil
		}
	}
	load := func(ref Citation) (*ExperimentView, error) {
		return citedExperiment(ctx, tx, client, evaluator, v.ProblemID, ref)
	}
	var current *ExperimentView
	if r.Comparison != nil {
		current, err = load(*r.Comparison)
		if err != nil {
			return nil, err
		}
	}
	status, err := v.nextStatus(r, current, load)
	if err != nil {
		return nil, err
	}
	if r.Comparison != nil {
		if err = v.checkLatest(ctx, tx, client, evaluator, current, status); err != nil {
			return nil, err
		}
	}
	record := &ReviewRecord{ReviewRequest: r, Reviewer: reviewer, ReviewedAt: time.Now().UTC()}
	if v.Status == "pending" {
		v.Review = record
	} else {
		v.FollowUp = record
	}
	v.Status = status
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE recommendations SET payload=?,approval_id=?,check_id=?
 WHERE client=? AND evaluator=? AND proposal_id=?`, string(data), v.Review.citedID(), v.FollowUp.citedID(), client, evaluator, r.ProposalID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return v, nil
}

// Both approvals and checks must cite the latest matching archive.
// A new archive ID cannot rehabilitate runs that predate a hold or
// regression. Only a new set of attempts can clear that decision.
func (v *RecommendationView) checkLatest(ctx context.Context, tx *sql.Tx, client, evaluator string, current *ExperimentView, status string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT experiment_id, payload
		FROM experiments
		WHERE client=? AND evaluator=? AND problem_id=?
		  AND json_extract(payload,'$.source')='comparison'
		  AND json_extract(payload,'$.baseline_revision')=?
		  AND json_extract(payload,'$.candidate_revision')=?
		  AND json_extract(payload,'$.workload_sha256')=?
		ORDER BY seq DESC`, client, evaluator, v.ProblemID, v.RollbackRevision, v.CandidateRevision, current.WorkloadSHA256)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	latest := true
	for rows.Next() {
		var id, payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		if latest {
			if id != current.ExperimentID {
				return ErrCanary
			}
			if status == "rollback_required" {
				return nil
			}
			latest = false
			continue
		}
		// An accepted comparison can still miss this proposal's objective.
		var previous ExperimentView
		if err := json.Unmarshal([]byte(payload), &previous); err != nil {
			return err
		}
		if !v.qualifies(&previous) {
			for _, pair := range current.Comparison.Pairs {
				if pair.Baseline == nil || pair.Candidate == nil ||
					!pair.Baseline.StartTime.After(previous.RecordedAt) || !pair.Candidate.StartTime.After(previous.RecordedAt) {
					return ErrCanary
				}
			}
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if latest {
		return ErrCanary
	}
	return nil
}

func (r *ReviewRecord) citedID() string {
	if r == nil || r.Comparison == nil {
		return ""
	}
	return r.Comparison.ExperimentID
}

func (v *RecommendationView) nextStatus(r ReviewRequest, current *ExperimentView, load func(Citation) (*ExperimentView, error)) (string, error) {
	switch v.Status {
	case "pending":
		if r.Action == "reject" {
			return "rejected", nil
		}
		if r.Action != "approve_canary" || r.Comparison == nil {
			return "", ErrProposalConflict
		}
		original, err := load(v.Evidence)
		if err != nil {
			return "", err
		}
		if current.WorkloadSHA256 != original.WorkloadSHA256 || !v.qualifies(current) {
			return "", ErrCanary
		}
		return "canary_approved", nil
	case "canary_approved":
		if r.Action == "stop" {
			return "rollback_required", nil
		}
		if r.Action != "check_canary" || r.Comparison == nil {
			return "", ErrProposalConflict
		}
		before, err := load(*v.Review.Comparison)
		if err != nil {
			return "", err
		}
		if !freshCanary(before, current, v.Review.ReviewedAt) {
			return "", ErrCanary
		}
		if r.Percent > v.Review.Percent || !v.qualifies(current) {
			return "rollback_required", nil
		}
		return "verified", nil
	}
	return "", ErrProposalConflict
}

func (v *RecommendationView) qualifies(e *ExperimentView) bool {
	if e.Source != "comparison" || e.Comparison == nil || e.Decision != "accepted" || e.Report == nil ||
		e.Report.Status != "ready_for_review" || e.BaselineRevision != v.RollbackRevision || e.CandidateRevision != v.CandidateRevision {
		return false
	}
	switch v.Objective {
	case "success":
		return e.Report.Wins > 0
	case "latency":
		return e.Report.P95ChangeMS != nil && *e.Report.P95ChangeMS < 0
	case "cost":
		return e.Report.CostChange != nil && *e.Report.CostChange < 0
	}
	return false
}

// Re-archiving a previously successful run is not a canary check. Keep
// both the input matrix and the evaluator fixed across the two archives.
func freshCanary(before, after *ExperimentView, approved time.Time) bool {
	a, b := before.Comparison, after.Comparison
	if a == nil || b == nil || !after.RecordedAt.After(approved) || a.WorkloadSHA256 != b.WorkloadSHA256 ||
		a.Baseline != b.Baseline || a.Candidate != b.Candidate || a.EvaluatorVersion != b.EvaluatorVersion ||
		a.Budget != b.Budget || a.Repeats != b.Repeats || !slices.Equal(a.Tasks, b.Tasks) {
		return false
	}
	used := make(map[string]bool)
	for _, p := range a.Pairs {
		for _, ref := range []*RunReference{p.Baseline, p.Candidate} {
			if ref != nil {
				used[ref.ExecutionID] = true
			}
		}
	}
	for _, p := range b.Pairs {
		for _, ref := range []*RunReference{p.Baseline, p.Candidate} {
			if ref != nil && (used[ref.ExecutionID] || !ref.StartTime.After(approved)) {
				return false
			}
		}
	}
	return true
}
