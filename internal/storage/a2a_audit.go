package storage

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"elida/internal/a2a"
	"elida/internal/session"
	"elida/internal/toolauth"
)

var (
	ErrA2AHistoryUnavailable = errors.New("managed A2A history unavailable")
	ErrA2AHistoryInvalid     = errors.New("invalid managed A2A history")
	auditID                  = regexp.MustCompile("^[A-Z2-7]{26}$")
	auditDigest              = regexp.MustCompile("^[0-9a-f]{64}$")
)

// A2AAudit is one ordered snapshot. Sequence gaps can close when concurrent
// writers finish. A contiguous prefix cannot prove the final event arrived.
type A2AAudit struct {
	MissingSequences uint64          `json:"missing_sequences"`
	Events           []A2AAuditEvent `json:"events"`
}

type A2AAuditEvent struct {
	Sequence         uint64            `json:"sequence"`
	At               time.Time         `json:"at"`
	Link             session.A2ALink   `json:"link"`
	Revision         uint64            `json:"revision"`
	Kind             string            `json:"kind"`
	Reason           string            `json:"reason,omitempty"`
	Budget           session.A2ABudget `json:"budget"`
	OperationRef     string            `json:"operation_ref,omitempty"`
	DeliveryWithheld bool              `json:"delivery_withheld,omitempty"`
	TaskRef          string            `json:"task_ref,omitempty"`
	ContextRef       string            `json:"context_ref,omitempty"`
	Update           uint32            `json:"update,omitempty"`
}

// 128 lifecycle rows, at most two decisions for each of 1024 proposals,
// and up to 16 dispatches with transport and 64 task observations each.
// Failed receipt writes can consume sequence numbers without adding rows.
const maxAuditRows = 4096

// A2AAudit is for a local history operator. Knowledge of a job identifier
// does not authorize a network caller to read it.
func (s *SQLiteStore) A2AAudit(ctx context.Context, job string) (A2AAudit, error) {
	return readA2AAudit(ctx, s.db, job)
}

// ReadA2AAuditFile opens an existing local database without running the
// server's schema setup or recovery queue. Treat the path as a filename.
func ReadA2AAuditFile(ctx context.Context, path, job string) (A2AAudit, error) {
	name, err := filepath.Abs(path)
	if err != nil {
		return A2AAudit{}, ErrA2AHistoryUnavailable
	}
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return A2AAudit{}, ErrA2AHistoryUnavailable
	}
	name = filepath.ToSlash(name)
	if runtime.GOOS == "windows" {
		name = "/" + name
	}
	options := url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "trusted_schema(0)"}}
	uri := url.URL{Scheme: "file", Path: name, RawQuery: options.Encode()}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return A2AAudit{}, ErrA2AHistoryUnavailable
	}
	defer func() { _ = db.Close() }()
	return readA2AAudit(ctx, db, job)
}

func readA2AAudit(ctx context.Context, db *sql.DB, job string) (A2AAudit, error) {
	id, ok := strings.CutPrefix(job, session.AgentJobPrefix)
	if !ok || !auditID.MatchString(id) {
		return A2AAudit{}, ErrA2AHistoryUnavailable
	}
	// A missing or oversized text value scans as an error. Keep invalid
	// rows in the result so they cannot silently disappear.
	rows, err := db.QueryContext(ctx, `SELECT sequence, occurred_at,
		CASE WHEN length(CAST(node_id AS BLOB)) <= 26 THEN node_id END,
		CASE WHEN length(CAST(root_id AS BLOB)) <= 26 THEN root_id END,
		CASE WHEN length(CAST(parent_id AS BLOB)) <= 26 THEN parent_id END,
		CASE WHEN length(CAST(kind AS BLOB)) <= 31 THEN kind END,
		CASE WHEN length(CAST(reason AS BLOB)) <= 47 THEN reason END,
		revision,
		CASE WHEN length(CAST(operation_id AS BLOB)) <= 56 THEN operation_id END,
		delivery_withheld,
		CASE WHEN length(CAST(a2a_agent AS BLOB)) <= 128 THEN a2a_agent END,
		CASE WHEN length(CAST(a2a_policy_sha256 AS BLOB)) <= 64 THEN a2a_policy_sha256 END,
		CASE WHEN length(CAST(a2a_task_ref AS BLOB)) <= 64 THEN a2a_task_ref END,
		CASE WHEN length(CAST(a2a_context_ref AS BLOB)) <= 64 THEN a2a_context_ref END,
		a2a_update, a2a_budget_limit, a2a_budget_used
		FROM agent_events WHERE job_id=? ORDER BY sequence LIMIT ?`, job, maxAuditRows+1)
	if err != nil {
		return A2AAudit{}, ErrA2AHistoryUnavailable
	}
	defer func() { _ = rows.Close() }()
	var audit A2AAudit
	var prior session.AgentEvent
	parents := make(map[session.NodeID]session.NodeID)
	operations := make(map[string]session.AgentEvent)
	for rows.Next() {
		if len(audit.Events) >= maxAuditRows {
			return A2AAudit{}, ErrA2AHistoryInvalid
		}
		e := session.AgentEvent{JobID: job}
		if err = rows.Scan(&e.Sequence, &e.At, &e.NodeID, &e.RootID, &e.ParentID, &e.Kind, &e.Reason, &e.Revision, &e.OperationID,
			&e.DeliveryWithheld, &e.A2AAgent, &e.A2APolicySHA256, &e.A2ATaskRef, &e.A2AContextRef, &e.A2AUpdate, &e.A2ABudget.Limit, &e.A2ABudget.Used); err != nil {
			return A2AAudit{}, ErrA2AHistoryInvalid
		}
		if prior.Sequence == 0 && e.A2ABudget.Limit == 0 {
			return A2AAudit{}, ErrA2AHistoryUnavailable
		}
		link := e.A2ALink()
		if e.Sequence <= prior.Sequence || link == nil || !validAuditBinding(e, prior) || !validAuditLabel(e) {
			return A2AAudit{}, ErrA2AHistoryInvalid
		}
		if parent, seen := parents[e.NodeID]; seen && parent != e.ParentID {
			return A2AAudit{}, ErrA2AHistoryInvalid
		}
		parents[e.NodeID] = e.ParentID
		row := A2AAuditEvent{Sequence: e.Sequence, At: e.At.UTC(), Link: *link, Revision: e.Revision, Kind: e.Kind, Reason: e.Reason,
			Budget: e.A2ABudget, DeliveryWithheld: e.DeliveryWithheld, TaskRef: e.A2ATaskRef, ContextRef: e.A2AContextRef, Update: e.A2AUpdate}
		if e.OperationID != "" {
			if previous, seen := operations[e.OperationID]; seen && !sameAuditOperation(e, previous) {
				return A2AAudit{}, ErrA2AHistoryInvalid
			}
			operations[e.OperationID] = e
			row.OperationRef = session.A2AOperationRef(e.OperationID)
		}
		audit.MissingSequences += e.Sequence - prior.Sequence - 1
		prior = e
		audit.Events = append(audit.Events, row)
	}
	if rows.Err() != nil || prior.Sequence == 0 {
		return A2AAudit{}, ErrA2AHistoryUnavailable
	}
	return audit, nil
}

func validAuditBinding(e, prior session.AgentEvent) bool {
	if e.At.IsZero() || e.At.Year() > 9999 || e.At.Year() < 1 || e.A2AAgent == "" || len(e.A2AAgent) > 128 || !e.A2ABudget.Valid() {
		return false
	}
	if !auditID.MatchString(string(e.NodeID)) || !auditID.MatchString(string(e.RootID)) || (e.NodeID == e.RootID) != (e.ParentID == "") {
		return false
	}
	if e.ParentID != "" && !auditID.MatchString(string(e.ParentID)) {
		return false
	}
	if prior.Sequence == 0 {
		return true
	}
	return e.RootID == prior.RootID && e.A2AAgent == prior.A2AAgent && e.A2APolicySHA256 == prior.A2APolicySHA256 && e.A2ABudget.Used >= prior.A2ABudget.Used
}

func sameAuditOperation(e, previous session.AgentEvent) bool {
	if e.NodeID != previous.NodeID || e.Revision != previous.Revision {
		return false
	}
	switch previous.Kind {
	case "read_denied", "read_succeeded", "read_failed":
		return false
	case "a2a_task":
		return e.Kind == "a2a_task" && !a2a.TaskState(previous.Reason).Terminal() &&
			(e.Reason != string(a2a.Submitted) || previous.Reason == e.Reason) &&
			e.A2AUpdate > previous.A2AUpdate && e.A2ATaskRef == previous.A2ATaskRef &&
			(previous.A2AContextRef == "" || e.A2AContextRef == previous.A2AContextRef)
	}
	// Out-of-order commits may leave gaps. Never accept a repeated or
	// reversed decision even when some earlier evidence is unavailable.
	switch e.Kind {
	case "read_intent":
		return false
	case "read_authorized", "read_denied":
		return previous.Kind == "read_intent" && e.Reason != session.A2APolicyDenied
	case "a2a_dispatch_intent":
		return previous.Kind == "read_authorized" || previous.Kind == "read_intent"
	case "a2a_transport":
		return previous.Kind != "a2a_transport"
	}
	return true
}

func validAuditLabel(e session.AgentEvent) bool {
	if e.DeliveryWithheld && e.Kind != "read_succeeded" {
		return false
	}
	if e.Kind != "a2a_task" && (e.A2AUpdate != 0 || e.A2ATaskRef != "" || e.A2AContextRef != "") {
		return false
	}
	switch e.Kind {
	case "registered":
		return e.OperationID == "" && e.Reason == ""
	case "closed":
		if e.OperationID != "" {
			return false
		}
		switch e.Reason {
		case "killed", "terminated", "expired", "timeout", "completed", "deleted", "replaced", "ancestor_closed", "policy_downgrade", "binding_invalid", "client_changed", "agreement_revoked", "websocket":
			return true
		}
		return false
	}
	if !toolauth.BelongsTo(e.OperationID, e.JobID) {
		return false
	}
	switch e.Kind {
	case "read_intent", "read_authorized", "read_succeeded", "read_failed", "a2a_dispatch_intent":
		return e.Reason == "catalog.read"
	case "read_denied":
		return e.Reason == "catalog.read" || e.Reason == session.A2ABudgetDenied || e.Reason == session.A2APolicyDenied
	case "a2a_transport":
		return e.Reason == session.A2AHTTPResponse || e.Reason == session.A2ARequestWritten || e.Reason == session.A2AWriteUnknown
	case "a2a_task":
		return a2a.TaskState(e.Reason).Valid() && e.A2AUpdate > 0 && e.A2AUpdate <= session.MaxA2ATaskUpdates && auditDigest.MatchString(e.A2ATaskRef) && (e.A2AContextRef == "" || auditDigest.MatchString(e.A2AContextRef))
	}
	return false
}
