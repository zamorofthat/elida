package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"time"
)

// Revision labels and model identifiers, never raw evaluation output.
var outcomeLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)

// ValidOutcomeLabel applies the same label contract before a CLI run and on submission.
func ValidOutcomeLabel(value string) bool { return outcomeLabel.MatchString(value) }

// TaskOutcome contains evaluator claims only. Do not add the agent's
// transcript, tool arguments or free-form diagnostics here.
type TaskOutcome struct {
	Evidence         *FailureEvidence `json:"evidence,omitempty"`
	Diagnostic       string           `json:"diagnostic,omitempty"`
	Correction       *Correction      `json:"correction,omitempty"`
	Trial            *TrialContext    `json:"trial,omitempty"`
	TaskID           string           `json:"task_id"`
	Agent            string           `json:"agent"`
	AgentVersion     string           `json:"agent_version"`
	Model            string           `json:"model"`
	ConfigVersion    string           `json:"config_version"`
	EvaluatorVersion string           `json:"evaluator_version"`
	Status           string           `json:"status"`
	FailureCode      string           `json:"failure_code,omitempty"`
	Score            *float64         `json:"score,omitempty"`
	CostUSDMicros    *int64           `json:"cost_usd_micros,omitempty"`
	Retries          *int64           `json:"retries,omitempty"`
}

// forRetry normalizes the referenced failure's timestamp for comparison.
// Use a copy to preserve the original report and its UTC offset.
func (o TaskOutcome) forRetry() TaskOutcome {
	if o.Correction != nil {
		c := *o.Correction
		c.Failure.StartTime = c.Failure.StartTime.UTC()
		o.Correction = &c
	}
	return o
}

// OutcomeView projects only run counters and this evaluator's result.
type OutcomeView struct {
	HasFailover  bool         `json:"has_failover,omitempty"`
	Client       string       `json:"client"`
	Evaluator    string       `json:"evaluator"`
	ExecutionID  string       `json:"execution_id"`
	StartTime    time.Time    `json:"start_time"`
	State        string       `json:"state"`
	DurationMS   int64        `json:"duration_ms"`
	RequestCount int64        `json:"request_count"`
	TokensIn     int64        `json:"tokens_in"`
	TokensOut    int64        `json:"tokens_out"`
	TokensCached int64        `json:"tokens_cached"`
	Outcome      *TaskOutcome `json:"outcome"`
	RecordedAt   *time.Time   `json:"recorded_at,omitempty"`
}

var (
	ErrOutcomeConflict = errors.New("a different outcome is already recorded")
	ErrOutcomeStale    = errors.New("session start time has changed")
)

// Outcome reads a named client's ended session and optionally attaches a
// verdict. The lookup and insert share the store's single connection and
// transaction so a session save cannot race the start-time check.
func (s *SQLiteStore) Outcome(ctx context.Context, client, evaluator, executionID string, start time.Time, report *TaskOutcome) (*OutcomeView, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	v, created, err := s.outcomeInTx(ctx, tx, client, evaluator, executionID, start, report)
	if err != nil || !created {
		return v, created, err
	}
	if err = tx.Commit(); err != nil {
		return nil, false, err
	}
	return v, true, nil
}

func (s *SQLiteStore) outcomeInTx(ctx context.Context, tx *sql.Tx, client, evaluator, executionID string, start time.Time, report *TaskOutcome) (*OutcomeView, bool, error) {
	id := client + ":" + executionID
	v := &OutcomeView{Client: client, Evaluator: evaluator, ExecutionID: executionID}
	var prior sql.NullString
	var reportedStart sql.NullTime
	err := tx.QueryRowContext(ctx, `
        SELECT s.start_time, s.state, s.duration_ms, s.request_count, s.tokens_in, s.tokens_out, s.tokens_cached,
               o.start_time, o.result, o.recorded_at,
               CASE WHEN COALESCE(s.failover, '')='' THEN 0
                    WHEN NOT json_valid(s.failover) THEN 1
                    ELSE COALESCE(json_array_length(s.failover, '$.events'), 0)>0 END
        FROM sessions s LEFT JOIN session_outcomes o ON
            o.session_id=s.id AND o.evaluator=?
        WHERE s.id=? AND json_extract(s.metadata, '$.client')=?
          AND COALESCE(json_extract(s.metadata, '$.resumed'), '') <> 'true'
          AND s.state IN ('completed','timeout','killed')`, evaluator, id, client).
		Scan(&v.StartTime, &v.State, &v.DurationMS, &v.RequestCount, &v.TokensIn, &v.TokensOut, &v.TokensCached, &reportedStart, &prior, &v.RecordedAt, &v.HasFailover)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if s.live != nil {
		current, liveErr := s.live(ctx, id)
		if liveErr != nil {
			return nil, false, liveErr
		}
		if current != nil && !current.MatchesOutcome(v.StartTime) {
			return nil, false, nil
		}
	}
	if report != nil && !start.Equal(v.StartTime) {
		return nil, false, ErrOutcomeStale
	}
	// Older binaries can also save sessions in this additive schema.
	// Never expose or count a verdict belonging to a previous instance.
	if prior.Valid && !reportedStart.Time.Equal(v.StartTime) {
		prior.Valid = false
		v.RecordedAt = nil
	}
	if prior.Valid {
		if err = json.Unmarshal([]byte(prior.String), &v.Outcome); err != nil {
			return nil, false, err
		}
		if report != nil && (v.Outcome == nil || !reflect.DeepEqual(report.forRetry(), v.Outcome.forRetry())) {
			return nil, false, ErrOutcomeConflict
		}
	}
	if report == nil || prior.Valid {
		return v, false, nil
	}

	if err = s.verifyDiagnosticEvidence(ctx, tx, v, report); err != nil {
		return nil, false, err
	}
	data, err := json.Marshal(report)
	if err != nil {
		return nil, false, err
	}
	now := time.Now().UTC()
	// Only a stale instance can still have a row after the checks above.
	_, err = tx.ExecContext(ctx, `
        INSERT OR REPLACE INTO session_outcomes(session_id,start_time,evaluator,result,recorded_at)
        SELECT id,start_time,?,?,? FROM sessions WHERE id=?`, evaluator, string(data), now, id)
	if err != nil {
		return nil, false, err
	}
	v.Outcome, v.RecordedAt = report, &now
	return v, true, nil
}

// MarkResumed invalidates a saved ending before the live session resumes.
// Without this write a restart before the next end could expose an old kill.
// A session with no saved ending has no outcome to invalidate.
func (s *SQLiteStore) MarkResumed(ctx context.Context, id string, start time.Time) error {
	// An ending replayed after resume could make stale evidence eligible.
	s.history.mu.Lock()
	defer s.history.mu.Unlock()
	if s.history.pendingFor(id) {
		return errHistoryPending
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var saved time.Time
	err = tx.QueryRowContext(ctx, "SELECT start_time FROM sessions WHERE id=?", id).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || !saved.Equal(start) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sessions SET metadata=json_set(metadata, '$.resumed', 'true') WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}
