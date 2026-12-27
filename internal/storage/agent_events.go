package storage

import (
	"context"

	"elida/internal/session"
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
`

// AppendAgentEvents writes the transitions from one registry operation together.
// Read by job and sequence, since the writer runs outside the registry lock.
func (s *SQLiteStore) AppendAgentEvents(events []session.AgentEvent) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO agent_events
		(job_id, sequence, node_id, root_id, parent_id, profile, kind, reason, revision, occurred_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, ev := range events {
		if _, err = stmt.Exec(ev.JobID, ev.Sequence, ev.NodeID, ev.RootID, ev.ParentID,
			ev.Profile, ev.Kind, ev.Reason, ev.Revision, ev.At.UTC()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteAgentRun removes a whole historical run without affecting live sessions.
func (s *SQLiteStore) DeleteAgentRun(ctx context.Context, jobID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM agent_events WHERE job_id = ?", jobID)
	return err
}
