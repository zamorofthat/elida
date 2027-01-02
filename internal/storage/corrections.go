package storage

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// Correction is the verifier's observation about a passing attempt.
// The failure's original timestamp prevents a recycled ID from matching.
type Correction struct {
	Failure RunReference `json:"failure"`
	Action  string       `json:"action"`
}

// Only these diagnostic and action labels can enter later prompts.
var diagnosticActions = map[string][]string{
	"boundary_error":  {"adjust_bounds", "handle_empty"},
	"invalid_input":   {"validate_input", "reject_malformed"},
	"order_error":     {"preserve_order", "sort_values"},
	"duplicate_error": {"deduplicate", "retain_duplicates"},
	"case_error":      {"normalize_case", "preserve_case"},
	"unit_error":      {"convert_units", "correct_rounding"},
	"state_error":     {"reset_state", "copy_before_mutation"},
}

func ValidDiagnostic(code string) bool { return diagnosticActions[code] != nil }

// ValidFailureDiagnostic applies the same rules on submission, storage and recall.
// Older reports may have a diagnostic without an observation.
func (a TaskOutcome) ValidFailureDiagnostic() bool {
	if a.Diagnostic == "" {
		return a.Evidence == nil
	}
	return a.Status == "failed" && a.FailureCode == "test_failure" && a.Correction == nil &&
		ValidDiagnostic(a.Diagnostic) && (a.Evidence == nil || a.Evidence.Valid())
}

func MatchesDiagnostic(code, action string) bool {
	return slices.Contains(diagnosticActions[code], action)
}

func ValidAction(action string) bool {
	for _, actions := range diagnosticActions {
		if slices.Contains(actions, action) {
			return true
		}
	}
	return false
}

// MatchesTask allows a different configuration revision, but holds the task,
// agent, model and verifier constant. Reporter scope is checked separately.
func (a *TaskOutcome) MatchesTask(b *TaskOutcome) bool {
	return a != nil && b != nil && a.TaskID == b.TaskID && a.Agent == b.Agent &&
		a.AgentVersion == b.AgentVersion && a.Model == b.Model && a.EvaluatorVersion == b.EvaluatorVersion
}

// MatchesFailure is checked both at insertion and before CLI recall.
func (c Correction) MatchesFailure(v *OutcomeView, task *TaskOutcome, started time.Time) bool {
	return v != nil && v.RequestCount > 0 && !v.HasFailover && v.ExecutionID == c.Failure.ExecutionID &&
		v.StartTime.Equal(c.Failure.StartTime) && v.StartTime.Before(started) &&
		task.MatchesTask(v.Outcome) && v.Outcome.ValidFailureDiagnostic() &&
		MatchesDiagnostic(v.Outcome.Diagnostic, c.Action)
}

var ErrCorrectionEvidence = errors.New("ineligible diagnostic or correction evidence")

func (s *SQLiteStore) verifyDiagnosticEvidence(ctx context.Context, tx *sql.Tx, v *OutcomeView, report *TaskOutcome) error {
	if !report.ValidFailureDiagnostic() {
		return ErrCorrectionEvidence
	}
	c := report.Correction
	if c == nil && report.Diagnostic == "" {
		return nil
	}
	if v.RequestCount < 1 || v.HasFailover {
		return ErrCorrectionEvidence
	}
	if c == nil {
		return nil
	}
	if c.Failure.ExecutionID == v.ExecutionID || report.Status != "passed" {
		return ErrCorrectionEvidence
	}
	prior, _, err := s.outcomeInTx(ctx, tx, v.Client, v.Evaluator, c.Failure.ExecutionID, c.Failure.StartTime, nil)
	if err != nil {
		return err
	}
	if !c.MatchesFailure(prior, report, v.StartTime) {
		return ErrCorrectionEvidence
	}
	return nil
}
