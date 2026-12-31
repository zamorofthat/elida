package storage

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
)

func auditRun() []session.AgentEvent {
	root, leaf := session.NodeID(rand.Text()), session.NodeID(rand.Text())
	e := session.AgentEvent{JobID: "ar_" + rand.Text(), NodeID: root, RootID: root, Sequence: 1, Revision: 1, At: time.Now().UTC(), Kind: "registered", A2AAgent: "private-alias", A2APolicySHA256: strings.Repeat("c", 64), A2ABudget: session.A2ABudget{Limit: 16}}
	rows := []session.AgentEvent{e}
	e.NodeID, e.ParentID = leaf, root
	for _, kind := range []string{"registered", "read_intent", "read_authorized", "a2a_dispatch_intent", "a2a_transport", "closed", "a2a_task"} {
		e.Sequence++
		e.Kind = kind
		switch kind {
		case "read_intent":
			e.OperationID = e.JobID + "." + rand.Text()
			e.Reason = "catalog.read"
		case "read_authorized":
			e.A2ABudget.Used = 1
		case "a2a_transport":
			e.Reason = session.A2AHTTPResponse
		case "closed":
			e.OperationID = ""
			e.Reason = "killed"
		case "a2a_task":
			e.OperationID = rows[2].OperationID
			e.Reason = "TASK_STATE_CANCELED"
			e.A2ATaskRef = strings.Repeat("d", 64)
			e.A2AUpdate = 1
		}
		rows = append(rows, e)
	}
	return rows
}

func TestA2AAuditAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	a, b := auditRun(), auditRun()
	// The dispatch audit record is missing. The late observation is still useful.
	if err = db.AppendAgentEvents(append(append(b, a[5:]...), a[:4]...)); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	view, err := db.A2AAudit(t.Context(), a[0].JobID)
	if err != nil || view.MissingSequences != 1 || len(view.Events) != 7 {
		t.Fatal("lost gap or late rows", err)
	}
	closed, late := view.Events[5], view.Events[6]
	if closed.Kind != "closed" || closed.Reason != "killed" || late.Reason != "TASK_STATE_CANCELED" || late.TaskRef != a[7].A2ATaskRef || late.Update != 1 || late.Budget.Used != 1 {
		t.Fatal("local and remote status")
	}
	if late.Link != *a[7].A2ALink() || late.OperationRef != session.A2AOperationRef(a[7].OperationID) || late.Sequence != 8 {
		t.Fatal("event binding")
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{a[0].JobID, a[0].A2AAgent, string(a[0].NodeID), string(a[2].NodeID), a[2].OperationID, b[0].A2ALink().RunRef} {
		if strings.Contains(string(raw), private) {
			t.Fatal("private or unrelated identifier")
		}
	}
	if err = db.AppendAgentEvents(a[4:5]); err != nil {
		t.Fatal(err)
	}
	view, err = db.A2AAudit(t.Context(), a[0].JobID)
	if err != nil || view.MissingSequences != 0 || len(view.Events) != 8 || view.Events[4].Kind != "a2a_dispatch_intent" {
		t.Fatal("late insert not reconciled", err)
	}
}

func TestA2AAuditStreamBinding(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, mode := range []string{"valid", "changed", "duplicate", "terminal", "different-owner", "oversized", "revision"} {
		rows := auditRun()
		last := rows[7]
		rows[7].Reason = "TASK_STATE_WORKING"
		last.Sequence++
		last.A2AUpdate = 2
		switch mode {
		case "changed":
			last.A2ATaskRef = strings.Repeat("a", 64)
		case "duplicate":
			last.A2AUpdate = 1
		case "terminal":
			rows[7].Reason = "TASK_STATE_COMPLETED"
		case "different-owner":
			last.NodeID = session.NodeID(rand.Text())
		case "oversized":
			last.Reason = strings.Repeat("x", 1<<16)
		case "revision":
			last.Revision++
		}
		if err = db.AppendAgentEvents(append(rows, last)); err != nil {
			t.Fatal(err)
		}
		view, readErr := db.A2AAudit(t.Context(), last.JobID)
		if mode == "valid" {
			if readErr != nil || len(view.Events) != 9 || view.Events[8].Update != 2 {
				t.Fatal("stream", readErr)
			}
		} else if !errors.Is(readErr, ErrA2AHistoryInvalid) || len(view.Events) > 0 {
			t.Fatal("published invalid stream", mode, readErr)
		}
	}
}

func TestA2AAuditClosureAndReceipt(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, mode := range []string{"foreign-operation", "private-reason", "unknown-kind", "after-result", "policy-after-intent"} {
		rows := auditRun()
		switch mode {
		case "foreign-operation":
			rows[6].OperationID = rows[2].OperationID
		case "private-reason":
			rows[6].Reason = "private"
		case "unknown-kind":
			rows[2].Kind = "private"
		case "policy-after-intent":
			rows = rows[:4]
			rows[3].Kind = "read_denied"
			rows[3].Reason = "a2a_policy_denied"
			rows[3].A2ABudget.Used = 0
		case "after-result":
			rows[5].Kind = "read_succeeded"
			rows[5].Reason = "catalog.read"
		}
		if err = db.AppendAgentEvents(rows); err != nil {
			t.Fatal(err)
		}
		if _, err = db.A2AAudit(t.Context(), rows[0].JobID); !errors.Is(err, ErrA2AHistoryInvalid) {
			t.Fatal(mode, err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.A2AAudit(t.Context(), auditRun()[0].JobID); !errors.Is(err, ErrA2AHistoryUnavailable) {
		t.Fatal("closed history", err)
	}
}

func TestA2AAuditDecisionHistory(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, kind := range []string{"read_succeeded", "read_failed", "read_denied", "read_authorized", "read_intent"} {
		rows := auditRun()
		result := rows[3]
		result.Kind = kind
		result.Sequence = 7
		rows = rows[:6]
		if kind == "read_denied" {
			rows = rows[:3]
			result.Sequence = 4
			result.A2ABudget.Used = 0
		}
		if err = db.AppendAgentEvents(append(rows, result)); err != nil {
			t.Fatal(err)
		}
		view, readErr := db.A2AAudit(t.Context(), result.JobID)
		if kind == "read_authorized" || kind == "read_intent" {
			if !errors.Is(readErr, ErrA2AHistoryInvalid) {
				t.Fatal("repeated decision", kind, readErr)
			}
		} else if readErr != nil || len(view.Events) != len(rows)+1 {
			t.Fatal("lost decision", kind, readErr)
		}
	}
}

func TestA2AAuditSparseReceipt(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows := auditRun()[:6]
	receipt := rows[3]
	receipt.Kind, receipt.Sequence = "read_succeeded", 99999
	if err = db.AppendAgentEvents(append(rows, receipt)); err != nil {
		t.Fatal(err)
	}
	view, err := db.A2AAudit(t.Context(), receipt.JobID)
	if err != nil || len(view.Events) != 7 || view.MissingSequences != 99992 {
		t.Fatal("lost sparse history or incorrect gap count", err, view.MissingSequences)
	}
	if last := view.Events[6]; last.Kind != receipt.Kind || last.Sequence != receipt.Sequence {
		t.Fatal("lost the confirmed receipt")
	}
}

func TestA2AAuditRowLimit(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	root := auditRun()[0]
	rows := make([]session.AgentEvent, maxAuditRows+1)
	for i := range rows {
		rows[i] = root
		rows[i].Sequence = uint64(i + 1)
	}
	if err = db.AppendAgentEvents(rows[:maxAuditRows]); err != nil {
		t.Fatal(err)
	}
	view, err := db.A2AAudit(t.Context(), root.JobID)
	if err != nil || len(view.Events) != maxAuditRows {
		t.Fatal("truncated history at the limit", err)
	}
	if err = db.AppendAgentEvents(rows[maxAuditRows:]); err != nil {
		t.Fatal(err)
	}
	view, err = db.A2AAudit(t.Context(), root.JobID)
	if !errors.Is(err, ErrA2AHistoryInvalid) || len(view.Events) != 0 {
		t.Fatal("exposed a partial oversized history", err)
	}
}

func TestA2AAuditRejectsInvalidRows(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, job := range []string{"invalid", auditRun()[0].JobID} {
		if _, err = db.A2AAudit(t.Context(), job); !errors.Is(err, ErrA2AHistoryUnavailable) {
			t.Fatal("missing history", err)
		}
	}
	legacy := auditRun()[0]
	legacy.A2APolicySHA256 = ""
	legacy.A2AAgent = ""
	legacy.A2ABudget = session.A2ABudget{}
	if err = db.AppendAgentEvents([]session.AgentEvent{legacy}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.A2AAudit(t.Context(), legacy.JobID); !errors.Is(err, ErrA2AHistoryUnavailable) {
		t.Fatal("treated legacy registration as A2A")
	}
	for _, alter := range []func(*session.AgentEvent){
		func(e *session.AgentEvent) { e.Reason = "private" },
		func(e *session.AgentEvent) { e.Kind = "private" },
		func(e *session.AgentEvent) { e.A2APolicySHA256 = strings.Repeat("f", 64) },
		func(e *session.AgentEvent) { e.A2AAgent = "other" },
		func(e *session.AgentEvent) { e.RootID = session.NodeID(rand.Text()) },
		func(e *session.AgentEvent) { e.ParentID = "" },
		func(e *session.AgentEvent) { e.ParentID = "private" },
		func(e *session.AgentEvent) { e.ParentID = session.NodeID(rand.Text()) },
		func(e *session.AgentEvent) { e.NodeID = e.RootID },
		func(e *session.AgentEvent) { e.OperationID = auditRun()[2].OperationID },
		func(e *session.AgentEvent) { e.A2ABudget.Used = 17 },
		func(e *session.AgentEvent) { e.A2ABudget.Used = 0 },
		func(e *session.AgentEvent) { e.A2ATaskRef = "private" },
		func(e *session.AgentEvent) { e.A2AContextRef = "private" },
		func(e *session.AgentEvent) { e.A2AUpdate = 0 },
		func(e *session.AgentEvent) { e.DeliveryWithheld = true },
		func(e *session.AgentEvent) { e.Sequence = 0 },
	} {
		rows := auditRun()
		alter(&rows[7])
		if err = db.AppendAgentEvents(rows); err != nil {
			t.Fatal(err)
		}
		view, err := db.A2AAudit(t.Context(), rows[0].JobID)
		if !errors.Is(err, ErrA2AHistoryInvalid) || len(view.Events) != 0 {
			t.Fatal("exposed partial or invalid history", err)
		}
	}
}
