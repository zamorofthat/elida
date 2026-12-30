package storage

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"elida/internal/session"
	"elida/internal/toolauth"
)

// A run has its own identity across process restarts and session ID reuse.
// No foreign key to the merged session history or to the integrity event log.
const agentEventSchema = `
CREATE TABLE IF NOT EXISTS agent_events (
	job_id TEXT NOT NULL,
	sequence INTEGER NOT NULL,
	node_id TEXT NOT NULL,
	root_id TEXT NOT NULL,
	parent_id TEXT NOT NULL,
	profile TEXT NOT NULL,
	kind TEXT NOT NULL,
	reason TEXT NOT NULL,
	revision INTEGER NOT NULL,
	occurred_at DATETIME NOT NULL,
	PRIMARY KEY (job_id, sequence)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS agent_events_by_job_time ON agent_events(job_id, occurred_at);
CREATE INDEX IF NOT EXISTS agent_events_by_time ON agent_events(occurred_at, job_id);
`

// DurableAgentHistory checks the database SQLite actually opened. URI
// parameters can make an apparently ordinary filename temporary.
func (s *SQLiteStore) DurableAgentHistory() bool {
	var file string
	var syncMode int
	return s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file) == nil &&
		file != "" && s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode) == nil && syncMode >= 2
}

// AppendAgentEvents writes the transitions from one registry operation together.
// Read by job and sequence, since the writer runs outside the registry lock.
func (s *SQLiteStore) AppendAgentEvents(events []session.AgentEvent) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO agent_events
		(job_id, sequence, node_id, root_id, parent_id, profile, kind, reason, revision, occurred_at, operation_id, runner_ref,
		 mcp_server, mcp_revision, delivery_withheld, a2a_agent, a2a_policy_sha256,
		 a2a_task_ref, a2a_context_ref, a2a_update, a2a_budget_limit, a2a_budget_used)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, ev := range events {
		// Registration revisions span uint64, beyond SQLite's signed INTEGER.
		var revision string
		if ev.MCPRevision != 0 {
			revision = strconv.FormatUint(ev.MCPRevision, 10)
		}
		result, writeErr := stmt.Exec(ev.JobID, ev.Sequence, ev.NodeID, ev.RootID, ev.ParentID,
			ev.Profile, ev.Kind, ev.Reason, ev.Revision, ev.At.UTC(), ev.OperationID, ev.RunnerRef, ev.MCPServer, revision, ev.DeliveryWithheld,
			ev.A2AAgent, ev.A2APolicySHA256, ev.A2ATaskRef, ev.A2AContextRef, ev.A2AUpdate, ev.A2ABudget.Limit, ev.A2ABudget.Used)
		if writeErr != nil {
			return writeErr
		}
		if n, countErr := result.RowsAffected(); countErr != nil || n != 1 {
			return session.ErrToolUnavailable
		}
	}
	return tx.Commit()
}

type draftReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func latestDraft(ctx context.Context, db draftReader, scope, id string) (toolauth.Receipt, string, error) {
	var kind string
	rec := toolauth.Receipt{OperationID: id, Outcome: "unknown"}
	if !toolauth.ValidOperationID(id) || scope == "" {
		return toolauth.Receipt{}, "", session.ErrToolDenied
	}
	job, _, _ := strings.Cut(id, ".")
	err := db.QueryRowContext(ctx, `SELECT kind,record_ref FROM agent_events
		WHERE job_id=? AND operation_id=? AND runner_ref=? AND reason='draft.create'
		ORDER BY sequence DESC LIMIT 1`, job, id, scope).Scan(&kind, &rec.RecordRef)
	if errors.Is(err, sql.ErrNoRows) {
		return toolauth.Receipt{}, "", session.ErrToolDenied
	}
	if err != nil {
		return toolauth.Receipt{}, "", err
	}
	switch kind {
	case "draft_intent", "draft_authorized", "draft_denied":
		if kind == "draft_denied" {
			rec.Outcome = "denied"
		}
		if rec.RecordRef != "" {
			return toolauth.Receipt{}, "", session.ErrToolUnavailable
		}
	default:
		rec.Outcome = strings.TrimPrefix(kind, "draft_")
		if !strings.HasPrefix(kind, "draft_") || !rec.ValidDraft() {
			return toolauth.Receipt{}, "", session.ErrToolUnavailable
		}
	}
	return rec, kind, nil
}

func (s *SQLiteStore) DraftStatus(ctx context.Context, scope, id string) (toolauth.Receipt, error) {
	rec, _, err := latestDraft(ctx, s.db, scope, id)
	return rec, err
}

// RecordDraft adds evidence only. Never mint new authority from history.
// Single-writer transactions and a unique terminal index protect retries.
func (s *SQLiteStore) RecordDraft(ctx context.Context, scope string, rec toolauth.Receipt, seq uint64) error {
	if !rec.ValidDraft() {
		return session.ErrToolDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	prior, kind, err := latestDraft(ctx, tx, scope, rec.OperationID)
	if err != nil || prior == rec {
		return err
	}
	if kind != "draft_authorized" {
		return session.ErrToolConflict
	}
	job, _, _ := strings.Cut(rec.OperationID, ".")
	if seq == 0 {
		// After expiry or restart, stay above the bounded live registry's
		// sequence range, including any final lifecycle writes in flight.
		if err = tx.QueryRowContext(ctx, `SELECT max(4294967296,max(sequence)+1) FROM agent_events WHERE job_id=?`, job).Scan(&seq); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO agent_events
		(job_id, sequence, node_id, root_id, parent_id, profile, kind, reason, revision, occurred_at, operation_id, runner_ref, record_ref)
		SELECT job_id, ?, node_id, root_id, parent_id, profile, ?, reason, revision, ?, operation_id, runner_ref, ?
		FROM agent_events WHERE job_id=? AND operation_id=? AND runner_ref=? AND kind='draft_authorized'`,
		seq, "draft_"+rec.Outcome, time.Now().UTC(), rec.RecordRef, job, rec.OperationID, scope)
	if err != nil {
		return err
	}
	if n, countErr := result.RowsAffected(); countErr != nil || n != 1 {
		return session.ErrToolUnavailable
	}
	return tx.Commit()
}
