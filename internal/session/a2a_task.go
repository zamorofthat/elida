package session

import "elida/internal/a2a"

// A2ATaskUpdate carries one trusted runner observation. Number is assigned
// by the runner, never taken from the remote response.
type A2ATaskUpdate struct {
	OperationID string           `json:"operation_id"`
	NodeID      NodeID           `json:"node_id"`
	Route       a2a.CatalogRoute `json:"a2a"`
	TaskID      string           `json:"task_id"`
	ContextID   string           `json:"context_id,omitempty"`
	State       a2a.TaskState    `json:"state"`
	Number      uint32           `json:"number"`
}

// A2ATaskStatus contains only operation-scoped references. Neither raw
// remote identifier is retained in the registry or written to history.
type A2ATaskStatus struct {
	TaskRef    string        `json:"task_ref"`
	ContextRef string        `json:"context_ref,omitempty"`
	State      a2a.TaskState `json:"state"`
	Number     uint32        `json:"number"`
}

// MaxA2ATaskUpdates bounds the live and stored observations for a read.
const MaxA2ATaskUpdates = 64

type taskObservationState struct {
	status    A2ATaskStatus
	committed A2ATaskStatus
	pending   *AgentEvent
	writing   bool
}

func (u A2ATaskUpdate) status() A2ATaskStatus {
	s := A2ATaskStatus{
		TaskRef: digest([]byte("task\x00" + u.OperationID + "\x00" + u.TaskID)),
		State:   u.State, Number: u.Number,
	}
	if u.ContextID != "" {
		s.ContextRef = digest([]byte("context\x00" + u.OperationID + "\x00" + u.ContextID))
	}
	return s
}

func (s A2ATaskStatus) follows(prev *taskObservationState) bool {
	if prev == nil {
		return s.Number == 1
	}
	last := prev.status
	return prev.pending == nil && !last.State.Terminal() &&
		s.Number == last.Number+1 && s.TaskRef == last.TaskRef &&
		(last.ContextRef == "" || last.ContextRef == s.ContextRef) &&
		(s.State != a2a.Submitted || last.State == a2a.Submitted)
}

// ObserveA2ATask accepts evidence after local revocation, just like a late
// read receipt. No update reopens the grant or proves delivery to the worker.
func (r *AgentRuns) ObserveA2ATask(p RunnerPrincipal, u A2ATaskUpdate) error {
	if !u.State.Valid() || !a2a.ValidRemoteID(u.TaskID) || u.ContextID != "" && !a2a.ValidRemoteID(u.ContextID) || u.Number == 0 || u.Number > MaxA2ATaskUpdates {
		return ErrToolDenied
	}
	r.mu.Lock()
	j, op := r.toolOperation(p, u.OperationID)
	if op == nil || op.node.nodeID != u.NodeID || op.tool != "catalog.read" || u.Route.IsZero() || j.initiator.A2ACatalog != u.Route {
		r.unlock()
		return ErrToolDenied
	}
	if op.state != "authorized" || op.writing != nil || op.a2a.dispatchBlocked() || op.a2a != nil && op.a2a.deliveryClaimed {
		r.unlock()
		return ErrToolConflict
	}
	status := u.status()
	if op.task == nil || op.task.status != status {
		if !status.follows(op.task) {
			r.unlock()
			return ErrToolConflict
		}
		event := r.operationEvent(j, op, u.OperationID, "a2a_task", string(status.State))
		event.A2ATaskRef, event.A2AContextRef = status.TaskRef, status.ContextRef
		event.A2AUpdate = status.Number
		if op.task == nil {
			op.task = &taskObservationState{}
		}
		op.task.status = status
		op.task.pending = &event
	}

	// Reserve the exact observation and sequence across failed writes.
	// Only an identical retry can finish a pending observation.
	task := op.task
	if task.pending == nil {
		r.unlock()
		return nil
	}
	if task.writing {
		r.unlock()
		return ErrToolUnavailable
	}
	task.writing = true
	event := *task.pending
	r.unlock()
	err := r.sink([]AgentEvent{event})
	r.mu.Lock()
	defer r.unlock()
	task.writing = false
	if err != nil {
		return ErrToolUnavailable
	}
	task.committed = task.status
	task.pending = nil
	return nil
}

// A2ATaskStatus returns an acknowledged observation only for the runner
// that owns the live job. A restart discards all live bindings.
func (r *AgentRuns) A2ATaskStatus(p RunnerPrincipal, id string) (A2ATaskStatus, error) {
	r.mu.Lock()
	defer r.unlock()
	_, op := r.toolOperation(p, id)
	if op == nil || op.task == nil {
		return A2ATaskStatus{}, ErrToolDenied
	}
	if op.task.pending != nil {
		return A2ATaskStatus{}, ErrToolUnavailable
	}
	return op.task.status, nil
}
