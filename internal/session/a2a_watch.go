package session

import (
	"context"
	"time"

	"elida/internal/a2a"
)

// A2ADispatch identifies an already authorized read. No remote identifier
// or caller-supplied deadline can select or extend it.
type A2ADispatch struct {
	OperationID string           `json:"operation_id"`
	NodeID      NodeID           `json:"node_id"`
	Route       a2a.CatalogRoute `json:"a2a"`
}

type a2aGrant struct {
	until              time.Time
	dispatchClaimed    bool
	disconnected       <-chan struct{}
	deliveryClaimed    bool
	receiptUnconfirmed bool
	transport          string
	transportPending   *AgentEvent
	transportWriting   bool
}

func (g *a2aGrant) dispatchBlocked() bool {
	return g != nil && g.dispatchClaimed && g.disconnected == nil
}

func (r *AgentRuns) visitA2AGrant(ctx context.Context, p RunnerPrincipal, q A2ADispatch, visit func(*agentJob, *toolOperation) error) error {
	r.mu.Lock()
	defer r.unlock()
	j, op := r.toolOperation(p, q.OperationID)
	if op == nil || op.a2a == nil || op.node.nodeID != q.NodeID || op.state != "authorized" || op.writing != nil || op.task != nil || j.initiator.A2ACatalog != q.Route {
		return ErrToolDenied
	}
	return r.commitIfLive(ctx, j, op.node, "catalog.read", func(revision uint64, now time.Time) error {
		if revision != op.revision || !now.Before(op.a2a.until) {
			return ErrToolDenied
		}
		return visit(j, op)
	})
}

// WatchA2A claims one dispatch after discovery. The watch ends with the
// original grant or the worker's branch. A lost connection cannot be retried.
func (r *AgentRuns) WatchA2A(ctx context.Context, p RunnerPrincipal, q A2ADispatch) (<-chan struct{}, time.Time, error) {
	if ctx.Done() == nil {
		return nil, time.Time{}, ErrToolDenied
	}
	var event AgentEvent
	err := r.visitA2AGrant(ctx, p, q, func(j *agentJob, op *toolOperation) error {
		if op.a2a.dispatchClaimed {
			return ErrToolConflict
		}
		op.a2a.dispatchClaimed = true
		event = r.operationEvent(j, op, q.OperationID, "a2a_dispatch_intent", op.tool)
		return nil
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	// The claim stays spent even if storage cannot confirm it. Recheck the
	// entire branch after I/O before releasing the watch to the runner.
	if err = r.sink([]AgentEvent{event}); err != nil {
		return nil, time.Time{}, ErrToolUnavailable
	}
	var done <-chan struct{}
	var deadline time.Time
	err = r.visitA2AGrant(ctx, p, q, func(_ *agentJob, op *toolOperation) error {
		n, g := op.node, op.a2a
		if n.done == nil {
			n.done = make(chan struct{})
		}
		g.disconnected = ctx.Done()
		done, deadline = n.done, g.until
		return nil
	})
	return done, deadline, err
}

// AllowA2ADelivery serializes the handoff decision with local revocation.
// A remote response can arrive before the host notices the watch closing.
func (r *AgentRuns) AllowA2ADelivery(ctx context.Context, p RunnerPrincipal, q A2ADispatch) error {
	return r.visitA2AGrant(ctx, p, q, func(_ *agentJob, op *toolOperation) error {
		g := op.a2a
		if g.disconnected == nil || g.transport != A2AHTTPResponse || g.deliveryClaimed {
			return ErrToolDenied
		}
		select {
		case <-g.disconnected:
			return ErrToolDenied
		default:
			g.deliveryClaimed = true
			return nil
		}
	})
}
