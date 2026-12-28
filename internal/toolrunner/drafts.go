package toolrunner

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/url"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"elida/internal/session"
	"elida/internal/toolauth"
)

// DraftStore is the private destination, separate from ELIDA's event history.
// No API accepts a path, content, command or credentials from a worker.
type DraftStore struct {
	db       *sql.DB
	attempts atomic.Int64
}

// Attempts counts invocations of this adapter, including failed transactions.
// Reconciliation and receipt delivery never increment it.
func (s *DraftStore) Attempts() int64 { return s.attempts.Load() }

func OpenDrafts(path string) (*DraftStore, error) {
	if err := prepareDraftFile(path); err != nil {
		return nil, errUnavailable
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=synchronous(FULL)&_pragma=busy_timeout(250)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, errUnavailable
	}
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(context.Background(), `CREATE TABLE IF NOT EXISTS drafts (
		operation_id TEXT PRIMARY KEY,
		node_id TEXT NOT NULL,
		record_ref TEXT NOT NULL UNIQUE,
		template TEXT NOT NULL CHECK(template='dependency-review-v1'),
		body TEXT NOT NULL DEFAULT 'Dependency review: record dependency, version, owner and review decision.',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	) WITHOUT ROWID`)
	if err != nil {
		_ = db.Close()
		return nil, errUnavailable
	}
	return &DraftStore{db: db}, nil
}

func (s *DraftStore) Close() error { return s.db.Close() }

// NewWriter binds the fixed draft adapter to one trusted worker channel.
func NewWriter(socket, token, job string, node session.NodeID, db *DraftStore) *Runner {
	r := New(socket, token, job, node, nil)
	r.drafts = db
	return r
}

func (s *DraftStore) create(ctx context.Context, op toolauth.Operation, until time.Time) (toolauth.Receipt, error) {
	s.attempts.Add(1)
	rec := toolauth.Receipt{OperationID: op.OperationID, Outcome: "failed"}
	if !op.Valid() || op.Tool != "draft.create" {
		return rec, session.ErrToolDenied
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		ref := rand.Text()
		result, writeErr := tx.ExecContext(ctx, `INSERT INTO drafts(operation_id,node_id,record_ref,template) VALUES(?,?,?,?)`,
			op.OperationID, op.NodeID, ref, op.Arguments.Template)
		if writeErr == nil && ctx.Err() == nil && time.Now().Before(until) {
			if n, countErr := result.RowsAffected(); countErr != nil || n != 1 {
				return rec, errUnavailable
			}
			if tx.Commit() != nil {
				// Commit errors are ambiguous. Only reconciliation can settle them.
				rec.Outcome = "unknown"
				return rec, errUnavailable
			}
			rec.Outcome = "succeeded"
			rec.RecordRef = ref
			return rec, nil
		}
	}
	if ctx.Err() != nil || !time.Now().Before(until) {
		rec.Outcome = "canceled"
	}
	return rec, errUnavailable
}

func (r *Runner) createDraft(ctx context.Context, op toolauth.Operation, until time.Time) (toolauth.Receipt, error) {
	rec, err := r.drafts.create(ctx, op, until)
	if rec.Outcome == "unknown" {
		return rec, err
	}
	// A local cancellation cannot undo a commit or suppress its evidence.
	report, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return rec, errors.Join(err, r.Record(report, rec))
}

func (r *Runner) observed(ctx context.Context, id string) (toolauth.Receipt, error) {
	rec := toolauth.Receipt{OperationID: id, Outcome: "unknown"}
	var ref string
	err := r.drafts.db.QueryRowContext(ctx, `SELECT record_ref FROM drafts
		WHERE operation_id=? AND node_id=? AND template='dependency-review-v1'`, id, r.node).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	success := toolauth.Receipt{OperationID: id, Outcome: "succeeded", RecordRef: ref}
	if err != nil || !success.ValidDraft() {
		return rec, errUnavailable
	}
	return success, nil
}

// Reconcile only reads the destination and reports matching evidence. A
// missing row cannot prove failure while a dispatch might still be in flight.
func (r *Runner) Reconcile(ctx context.Context, id string) (toolauth.Receipt, error) {
	if r.drafts == nil || !toolauth.BelongsTo(id, r.job) {
		return toolauth.Receipt{}, session.ErrToolDenied
	}
	history, err := r.Lookup(ctx, id)
	if err != nil {
		return toolauth.Receipt{OperationID: id, Outcome: "unknown"}, err
	}
	observed, err := r.observed(ctx, id)
	if err != nil {
		return observed, err
	}
	if observed.Outcome == "unknown" {
		if history.Outcome == "failed" || history.Outcome == "canceled" || history.Outcome == "denied" {
			return history, nil
		}
		return observed, errUnavailable
	}
	if observed == history {
		return observed, nil
	}
	return observed, r.Record(ctx, observed)
}
