package toolrunner

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"elida/internal/a2a"
	"elida/internal/session"
	"elida/internal/toolauth"
)

type remoteTask struct {
	id, contextID string
	state         a2a.TaskState
}

type remoteStatus struct {
	State     a2a.TaskState  `json:"state"`
	Message   jsontext.Value `json:"message"`
	Timestamp jsontext.Value `json:"timestamp"`
}

// Project a bounded Task onto its identifiers and state. Never deliver or
// retain status messages, artifacts, history or metadata.
func parseTask(raw jsontext.Value) (*remoteTask, error) {
	var t struct {
		ID        string         `json:"id"`
		Context   jsontext.Value `json:"contextId"`
		Status    remoteStatus   `json:"status"`
		History   jsontext.Value `json:"history"`
		Metadata  jsontext.Value `json:"metadata"`
		Artifacts jsontext.Value `json:"artifacts"`
	}
	if json.Unmarshal(raw, &t, json.RejectUnknownMembers(true)) != nil || !a2a.ValidRemoteID(t.ID) || !t.Status.State.Valid() {
		return nil, ErrA2AUnknown
	}
	task := &remoteTask{id: t.ID, state: t.Status.State}
	if t.Context != nil && (json.Unmarshal(t.Context, &task.contextID) != nil || !a2a.ValidRemoteID(task.contextID)) {
		return nil, ErrA2AUnknown
	}
	return task, nil
}

// PendingA2AObservation lets the trusted host retry only the local evidence
// write. Keep the original identifiers in the closure, out of error output.
type PendingA2AObservation struct {
	report func(context.Context) error
}

func (*PendingA2AObservation) Error() string { return ErrA2ATaskUnconfirmed.Error() }
func (*PendingA2AObservation) Unwrap() error { return ErrA2ATaskUnconfirmed }

// Retry confirms the same observation on the original runner socket. It
// neither contacts the agent nor changes the catalog delivery outcome.
func (p *PendingA2AObservation) Retry(ctx context.Context) error {
	if p == nil || p.report == nil {
		return ErrA2ATaskUnconfirmed
	}
	report, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if report.Err() != nil || p.report(report) != nil {
		return p
	}
	return nil
}

// A Task is evidence of delegation even if the caller has disconnected.
// Report it on the private socket without retrying the remote operation.
func (r *Runner) reportA2ATask(ctx context.Context, op toolauth.Operation, task remoteTask, number uint32) error {
	update := session.A2ATaskUpdate{
		OperationID: op.OperationID, NodeID: op.NodeID, Route: op.A2A,
		TaskID: task.id, ContextID: task.contextID, State: task.state, Number: number,
	}
	pending := &PendingA2AObservation{report: func(report context.Context) error {
		return r.request(report, "/v1/tool-operations/a2a-task", update, nil, "")
	}}
	return pending.Retry(context.WithoutCancel(ctx))
}
