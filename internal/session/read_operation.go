package session

import (
	"context"
	"strings"
	"time"
)

// ReadBinding refers to a single catalog.read v1 proposal. The adapter,
// schema and destination are fixed for this pilot.
type ReadBinding struct {
	JobID       string `json:"job_id"`
	NodeID      NodeID `json:"node_id"`
	TurnID      string `json:"turn_id"`
	CallID      string `json:"call_id"`
	OperationID string `json:"operation_id"`
}

type readOperation struct {
	node    *agentNode
	state   string
	writing *receiptWrite
}

func (r *AgentRuns) readEvent(j *agentJob, n *agentNode, id, kind string) AgentEvent {
	e := r.newEvent(j, n, kind, "catalog.read")
	e.OperationID = id
	return e
}

// Claim the operation ID and proposal together, then drop all locks before
// recording intent. A failed or uncertain attempt burns both identifiers.
func (r *AgentRuns) beginRead(ctx context.Context, p RunnerPrincipal, q ReadBinding) (*ToolTurn, AgentEvent, error) {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j == nil || !r.ToolsEnabled() || !strings.HasPrefix(q.OperationID, j.id+".") {
		return nil, AgentEvent{}, ErrToolDenied
	}
	if j.operations[q.OperationID] != nil {
		return nil, AgentEvent{}, ErrToolConflict
	}
	n, _ := j.find(q.NodeID, "")
	if n == nil || n.turn == nil {
		return nil, AgentEvent{}, ErrToolDenied
	}
	t := n.turn
	var intent AgentEvent
	err := r.commitIfLive(ctx, j, n, false, func(rev uint64, now time.Time) error {
		if t.grant.TurnID != q.TurnID || !t.finished || t.backend == "" || t.callID == "" || t.callID != q.CallID || rev != t.revision || !now.Before(t.grant.ExpiresAt) {
			return ErrToolDenied
		}
		if t.spent {
			return ErrToolConflict
		}
		if len(j.operations) >= 1024 || r.operationCount >= 16384 {
			return ErrToolUnavailable
		}
		if j.operations == nil {
			j.operations = make(map[string]*readOperation)
		}
		t.spent = true
		j.operations[q.OperationID] = &readOperation{node: n, state: "pending"}
		r.operationCount++
		intent = r.readEvent(j, n, q.OperationID, "read_intent")
		return nil
	})
	return t, intent, err
}

// An HTTP client can receive the final bytes before ServeHTTP returns.
// Wait outside the registry only for this runner's exact in-flight turn.
func (r *AgentRuns) delivering(p RunnerPrincipal, q ReadBinding) <-chan struct{} {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j != nil {
		n, _ := j.find(q.NodeID, "")
		if n != nil && n.turn != nil && n.turn.grant.TurnID == q.TurnID {
			return n.turn.ready
		}
	}
	return nil
}

func (r *AgentRuns) ReserveRead(ctx context.Context, p RunnerPrincipal, q ReadBinding) (time.Time, error) {
	deadline := r.now().Add(2 * time.Second)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if ready := r.delivering(p, q); ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
			return time.Time{}, ErrToolUnavailable
		}
	}
	t, intent, err := r.beginRead(ctx, p, q)
	if err != nil {
		return time.Time{}, err
	}
	if r.sink([]AgentEvent{intent}) != nil {
		err = ErrToolUnavailable
	}
	r.mu.Lock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j == nil || j.operations[q.OperationID] == nil {
		r.unlock()
		return time.Time{}, ErrToolDenied
	}
	op := j.operations[q.OperationID]
	if err == nil {
		err = r.commitIfLive(ctx, j, op.node, true, func(rev uint64, now time.Time) error {
			if op.node.turn != t || t.revision != rev || !now.Before(t.grant.ExpiresAt) || !now.Before(deadline) {
				return ErrToolDenied
			}
			if t.grant.ExpiresAt.Before(deadline) {
				deadline = t.grant.ExpiresAt
			}
			op.state = "committing"
			return nil
		})
	}
	if err != nil {
		op.state = "denied"
		r.events = append(r.events, r.readEvent(j, op.node, q.OperationID, "read_denied"))
		r.unlock()
		return time.Time{}, err
	}
	// The local reservation won. Withhold the reply until the audit write
	// succeeds. Never let a receipt race an unconfirmed reservation.
	event := r.readEvent(j, op.node, q.OperationID, "read_authorized")
	r.unlock()
	err = r.sink([]AgentEvent{event})
	r.mu.Lock()
	defer r.unlock()
	if err != nil || ctx.Err() != nil || !r.now().Before(deadline) {
		op.state = "denied"
		return time.Time{}, ErrToolUnavailable
	}
	op.state = "authorized"
	return deadline, nil
}

func (r *AgentRuns) readOperation(p RunnerPrincipal, id string) (*agentJob, *readOperation) {
	jobID, _, _ := strings.Cut(id, ".")
	j := r.runnerJobLocked(p.Runner, jobID)
	if j == nil {
		return nil, nil
	}
	return j, j.operations[id]
}

// ReadState never returns authority. Without a terminal receipt the actual
// result remains unknown, including after a lost authorization response.
func (r *AgentRuns) ReadState(p RunnerPrincipal, id string) (string, bool) {
	r.mu.Lock()
	defer r.unlock()
	_, op := r.readOperation(p, id)
	if op == nil {
		return "", false
	}
	if op.state == "authorized" || op.state == "pending" || op.state == "committing" {
		return "unknown", true
	}
	return op.state, true
}

type receiptWrite struct {
	outcome string
	done    chan struct{}
	err     error
}

// RecordRead accepts a late receipt after a kill. Only the original runner
// can complete an already authorized operation.
func (r *AgentRuns) RecordRead(p RunnerPrincipal, id, outcome string) error {
	if outcome != "succeeded" && outcome != "failed" {
		return ErrToolDenied
	}
	r.mu.Lock()
	j, op := r.readOperation(p, id)
	if op == nil {
		r.unlock()
		return ErrToolDenied
	}
	if op.state == outcome {
		r.unlock()
		return nil
	}
	if op.state != "authorized" {
		r.unlock()
		return ErrToolConflict
	}
	if pending := op.writing; pending != nil {
		r.unlock()
		if pending.outcome != outcome {
			return ErrToolConflict
		}
		<-pending.done
		return pending.err
	}
	pending := &receiptWrite{outcome: outcome, done: make(chan struct{})}
	op.writing = pending
	e := r.readEvent(j, op.node, id, "read_"+outcome)
	r.unlock()
	err := r.sink([]AgentEvent{e})
	r.mu.Lock()
	defer r.unlock()
	op.writing = nil
	defer close(pending.done)
	if err != nil {
		pending.err = ErrToolUnavailable
		return pending.err
	}
	op.state = outcome
	return nil
}
