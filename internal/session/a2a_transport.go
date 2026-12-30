package session

// A2ATransport is the trusted host's observation of its single POST.
// A completed local write cannot establish receipt or remote execution.
type A2ATransport struct {
	A2ADispatch
	Observation string `json:"observation"`
}

const (
	A2AWriteUnknown   = "unknown"
	A2ARequestWritten = "request_written"
	A2AHTTPResponse   = "http_response"
)

// ObserveA2ATransport accepts late evidence from the original runner even
// after revocation. The observation cannot reopen or extend the watch.
func (r *AgentRuns) ObserveA2ATransport(p RunnerPrincipal, q A2ATransport) error {
	switch q.Observation {
	case A2AWriteUnknown, A2ARequestWritten, A2AHTTPResponse:
	default:
		return ErrToolDenied
	}
	r.mu.Lock()
	j, op := r.toolOperation(p, q.OperationID)
	if op == nil || op.node.nodeID != q.NodeID || j.initiator.A2ACatalog != q.Route || op.a2a == nil || op.a2a.disconnected == nil {
		r.unlock()
		return ErrToolDenied
	}
	g := op.a2a
	if previous := g.transport; previous != "" {
		r.unlock()
		if previous != q.Observation {
			return ErrToolConflict
		}
		return nil
	}
	if g.transportPending != nil && g.transportPending.Reason != q.Observation {
		r.unlock()
		return ErrToolConflict
	}
	if g.transportWriting {
		r.unlock()
		return ErrToolUnavailable
	}
	if g.transportPending == nil {
		event := r.operationEvent(j, op, q.OperationID, "a2a_transport", q.Observation)
		g.transportPending = &event
	}
	event := *g.transportPending
	g.transportWriting = true
	r.unlock()
	err := r.sink([]AgentEvent{event})
	r.mu.Lock()
	defer r.unlock()
	g.transportWriting = false
	if err != nil {
		return ErrToolUnavailable
	}
	g.transport = event.Reason
	g.transportPending = nil
	return nil
}
