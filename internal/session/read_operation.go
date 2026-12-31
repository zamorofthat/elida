package session

import (
	"context"
	"strings"
	"time"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
)

// ToolBinding identifies one proposal and its runner-assigned operation.
type ToolBinding struct {
	JobID       string             `json:"job_id"`
	NodeID      NodeID             `json:"node_id"`
	TurnID      string             `json:"turn_id"`
	CallID      string             `json:"call_id"`
	OperationID string             `json:"operation_id"`
	MCP         mcpcatalog.Binding `json:"mcp,omitzero"`
	A2A         a2a.CatalogRoute   `json:"a2a,omitzero"`
}

type toolOperation struct {
	revision    uint64
	tool        string
	node        *agentNode
	state       string
	writing     *receiptWrite
	task        *taskObservationState
	a2a         *a2aGrant
	mcpDelivery *mcpcatalog.Binding
	withheld    bool
}

func (r *AgentRuns) toolEvent(j *agentJob, op *toolOperation, id, kind string) AgentEvent {
	prefix := "read_"
	if op.tool == "draft.create" {
		prefix = "draft_"
	}
	return r.operationEvent(j, op, id, prefix+kind, op.tool)
}

func (r *AgentRuns) operationEvent(j *agentJob, op *toolOperation, id, kind, reason string) AgentEvent {
	e := r.newEvent(j, op.node, kind, reason)
	// Late receipts can arrive after the node has observed a policy reload.
	e.Revision = op.revision
	e.OperationID = id
	e.MCPServer = j.initiator.MCPCatalog.ServerID
	e.MCPRevision = j.initiator.MCPCatalog.Revision
	if op.tool == "draft.create" {
		e.RunnerRef = RunnerScope(j.initiator.Runner, j.initiator.Client)
	}
	return e
}

func toolScope(tool string) capabilities {
	switch tool {
	case "catalog.read":
		return readCatalog
	case "draft.create":
		return reviewDraft
	}
	return 0
}

const (
	A2ABudgetDenied = "a2a_budget_exhausted"
	A2APolicyDenied = "a2a_policy_denied"
)

// Called under the registry lock after visitTool checks identity and capacity.
func (r *AgentRuns) bindOperation(j *agentJob, n *agentNode, t *ToolTurn, id string) *toolOperation {
	if op := j.operations[id]; op != nil {
		return op
	}
	if j.operations == nil {
		j.operations = make(map[string]*toolOperation)
	}
	op := &toolOperation{node: n, tool: t.tool, revision: t.revision}
	j.operations[id] = op
	r.operationCount++
	t.operationID = id
	return op
}

// The turn is already retired. Bind its refusal once, without a read
// intent, a reservation or any permission to submit a receipt.
func (r *AgentRuns) recordA2ARefusal(j *agentJob, n *agentNode, t *ToolTurn, id, reason string) {
	op := r.bindOperation(j, n, t, id)
	op.state = "denied"
	r.events = append(r.events, r.operationEvent(j, op, id, "read_denied", reason))
}

// visitTool pins the exact proposal and its entire delegation chain. The
// callback is local only. Re-enter after remote policy and after the audit write.
func (r *AgentRuns) visitTool(ctx context.Context, p RunnerPrincipal, q ToolBinding, tool string, preflight bool, visit func(*agentJob, *agentNode, *ToolTurn) error) error {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j == nil || toolScope(tool) == 0 || !strings.HasPrefix(q.OperationID, j.id+".") {
		return ErrToolDenied
	}
	n, _ := j.find(q.NodeID, "")
	if n == nil || n.turn == nil {
		return ErrToolDenied
	}
	t := n.turn
	if !t.req.matchesRoute(q) || tool != "catalog.read" && (!q.MCP.IsZero() || !q.A2A.IsZero()) {
		return ErrToolDenied
	}
	// Plain reads record their intent before the existing final risk check.
	// Policy consultations and review requests must pass that check up front.
	policyTool := ""
	if preflight {
		policyTool = tool
	}
	return r.commitIfLive(ctx, j, n, policyTool, func(rev uint64, now time.Time) error {
		if t.grant.TurnID != q.TurnID || !t.finished || t.backend == "" || t.callID == "" || t.callID != q.CallID || t.tool != tool || rev != t.revision || !now.Before(t.grant.ExpiresAt) {
			return ErrToolDenied
		}
		if t.spent || t.operationID != "" && t.operationID != q.OperationID {
			return ErrToolConflict
		}
		if existing := j.operations[q.OperationID]; existing != nil {
			if t.operationID != q.OperationID || existing.state != "review" {
				return ErrToolConflict
			}
		} else if len(j.operations) >= 1024 || r.operationCount >= 16384 {
			return ErrToolUnavailable
		}
		if j.a2aExhausted() {
			// An older proposal can outlive the last available slot.
			t.retire()
			r.recordA2ARefusal(j, n, t, q.OperationID, A2ABudgetDenied)
			return ErrToolDenied
		}
		return visit(j, n, t)
	})
}

// Lock order is registry, store, sessions, policy, queue. Only the review
// check and consume touch the queue. No remote I/O runs under these locks.
func (r *AgentRuns) beginTool(ctx context.Context, p RunnerPrincipal, q ToolBinding, tool string, gate ToolGate) (*ToolTurn, AgentEvent, error) {
	var turn *ToolTurn
	var intent AgentEvent
	err := r.visitTool(ctx, p, q, tool, gate.Required, func(j *agentJob, n *agentNode, t *ToolTurn) error {
		if err := t.checkReview(gate); err != nil {
			if gate.Denied && !j.initiator.A2ACatalog.IsZero() {
				r.recordA2ARefusal(j, n, t, q.OperationID, A2APolicyDenied)
			}
			return err
		}
		op := r.bindOperation(j, n, t, q.OperationID)
		if t.reviewID != "" && gate.ID == "" {
			op.state = "review"
			return &ReviewRequired{ID: t.reviewID}
		}
		t.spent = true
		turn = t
		op.state = "pending"
		intent = r.toolEvent(j, op, q.OperationID, "intent")
		return nil
	})
	return turn, intent, err
}

// An HTTP client can receive the final bytes before ServeHTTP returns.
// Wait outside the registry only for this runner's exact in-flight turn.
func (r *AgentRuns) delivering(p RunnerPrincipal, q ToolBinding) <-chan struct{} {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j != nil {
		n, _ := j.find(q.NodeID, "")
		if n != nil && n.turn != nil && n.turn.grant.TurnID == q.TurnID && n.turn.req.matchesRoute(q) {
			return n.turn.ready
		}
	}
	return nil
}

func (r *AgentRuns) ReserveTool(ctx context.Context, p RunnerPrincipal, q ToolBinding, tool string, evaluate func(context.Context, ToolFacts) (ToolGate, error)) (time.Time, error) {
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
	var gate ToolGate
	if evaluate != nil {
		var facts ToolFacts
		var checking *ToolTurn
		if err := r.visitTool(ctx, p, q, tool, true, func(j *agentJob, n *agentNode, t *ToolTurn) error {
			// Only one policy evaluation can be in flight per proposal.
			// A conflicting reply cannot race another attempt's intent write.
			if t.evaluating {
				return ErrToolConflict
			}
			t.evaluating = true
			checking = t
			facts = r.toolFacts(j, n, t)
			return nil
		}); err != nil {
			return time.Time{}, err
		}
		defer func() {
			r.mu.Lock()
			checking.evaluating = false
			r.unlock()
		}()
		result, policyErr := evaluate(ctx, facts)
		if policyErr != nil {
			return time.Time{}, policyErr
		}
		gate = result
	}
	t, intent, err := r.beginTool(ctx, p, q, tool, gate)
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
	denialReason := op.tool
	if err == nil {
		err = r.commitIfLive(ctx, j, op.node, tool, func(rev uint64, now time.Time) error {
			if op.node.turn != t || t.revision != rev || !now.Before(t.grant.ExpiresAt) || !now.Before(deadline) {
				return ErrToolDenied
			}
			if t.grant.ExpiresAt.Before(deadline) {
				deadline = t.grant.ExpiresAt
			}
			// Concurrent branches can both pass preflight and write intent.
			// Check the last slot under the registry lock before consuming
			// approval, then charge it before the grant write starts.
			if j.a2aExhausted() {
				denialReason = A2ABudgetDenied
				return ErrToolDenied
			}
			if t.reviewID != "" && !gate.Approved(true) {
				return ErrToolDenied
			}
			if !j.initiator.A2ACatalog.IsZero() {
				j.a2aReservations++
			}
			t.cancelReview = nil
			op.state = "committing"
			return nil
		})
	}
	if err != nil {
		t.retire()
		op.state = "denied"
		denied := r.toolEvent(j, op, q.OperationID, "denied")
		denied.Reason = denialReason
		r.events = append(r.events, denied)
		r.unlock()
		return time.Time{}, err
	}
	// The local reservation won. Withhold the reply until the audit write
	// succeeds. Never let a receipt race an unconfirmed reservation.
	event := r.toolEvent(j, op, q.OperationID, "authorized")
	r.unlock()
	err = r.sink([]AgentEvent{event})
	r.mu.Lock()
	defer r.unlock()
	if err != nil || ctx.Err() != nil || !r.now().Before(deadline) {
		op.state = "denied"
		return time.Time{}, ErrToolUnavailable
	}
	op.state = "authorized"
	if !j.initiator.A2ACatalog.IsZero() {
		op.a2a = &a2aGrant{until: deadline}
	} else if !q.MCP.IsZero() {
		binding := q.MCP
		op.mcpDelivery = &binding
	}
	// The runner can read as soon as it receives this grant. A missing or
	// failed receipt cannot prove that no worker saw the resource.
	if op.tool == "catalog.read" {
		j.catalogReadAuthorized = true
	}
	return deadline, nil
}

// MCPDelivery binds the result to the process that received the read grant.
type MCPDelivery struct {
	OperationID string             `json:"operation_id"`
	NodeID      NodeID             `json:"node_id"`
	MCP         mcpcatalog.Binding `json:"mcp"`
}

// AllowMCPDelivery serializes one handoff with local revocation. The send
// deadline applies to starting the read. A later reply still needs a live
// branch and the same policy revision before it can reach the worker.
func (r *AgentRuns) AllowMCPDelivery(ctx context.Context, p RunnerPrincipal, q MCPDelivery) error {
	r.mu.Lock()
	defer r.unlock()
	j, op := r.toolOperation(p, q.OperationID)
	if op == nil || op.mcpDelivery == nil || *op.mcpDelivery != q.MCP ||
		op.node.nodeID != q.NodeID || op.state != "authorized" || op.writing != nil {
		return ErrToolDenied
	}
	return r.commitIfLive(ctx, j, op.node, "catalog.read", func(revision uint64, _ time.Time) error {
		if revision != op.revision {
			return ErrToolDenied
		}
		op.mcpDelivery = nil
		return nil
	})
}

// CatalogExposure returns the job-wide read marker and whether this live
// session belongs to the enrolled runner. Recheck on every outbound attempt,
// including a worker's first request before it can register a node.
func (m *Manager) CatalogExposure(s *Session, client, runner string) (exposed, valid bool) {
	r := m.agentRuns
	if !r.ToolsEnabled() || s == nil {
		return false, false
	}
	raw, ok := strings.CutPrefix(s.ID, client+":")
	if !ok {
		return false, false
	}
	id, _, _ := strings.Cut(raw, ".")
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.closed || j.initiator.Runner != runner || j.initiator.Client != client || j.expired(r.now()) {
		return false, false
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r.store.sessions[s.ID] != s || !matchesWorker(s, client) {
		return false, false
	}
	return j.catalogReadAuthorized, true
}

func (r *AgentRuns) toolOperation(p RunnerPrincipal, id string) (*agentJob, *toolOperation) {
	jobID, _, _ := strings.Cut(id, ".")
	j := r.runnerJobLocked(p.Runner, jobID)
	if j == nil {
		return nil, nil
	}
	return j, j.operations[id]
}

// RunnerScope binds durable receipts to a runner and its configured client
// without storing either name or the rotating socket credential.
func RunnerScope(runner, client string) string {
	return digest([]byte(runner + "\x00" + client))
}

// DraftSequence orders a late receipt with any live lifecycle events. The
// history writer must independently verify the persisted authorization.
// A forgotten job has no further live sequence allocations.
func (r *AgentRuns) DraftSequence(p RunnerPrincipal, id, scope string) (uint64, error) {
	r.mu.Lock()
	defer r.unlock()
	j, op := r.toolOperation(p, id)
	if j == nil {
		return 0, nil
	}
	if op == nil || op.tool != "draft.create" || scope != RunnerScope(p.Runner, j.initiator.Client) {
		return 0, ErrToolDenied
	}
	if op.state != "authorized" {
		return 0, ErrToolConflict
	}
	j.sequence++
	return j.sequence, nil
}

type ToolResult struct {
	Outcome          string
	DeliveryWithheld bool
}

// ToolState serves volatile reads and pending reviews. Once a draft
// leaves review, only durable history can attest to its outcome.
func (r *AgentRuns) ToolState(p RunnerPrincipal, id string) (ToolResult, bool) {
	r.mu.Lock()
	defer r.unlock()
	_, op := r.toolOperation(p, id)
	if op == nil || op.tool == "draft.create" && op.state != "review" {
		return ToolResult{}, false
	}
	if op.state == "review" || op.state == "authorized" || op.state == "pending" || op.state == "committing" {
		return ToolResult{Outcome: "unknown"}, true
	}
	return ToolResult{Outcome: op.state, DeliveryWithheld: op.withheld}, true
}

type receiptWrite struct {
	result ToolResult
	done   chan struct{}
	err    error
}

// RecordRead accepts a late receipt after a kill. Only the original runner
// can complete an already authorized operation.
func (r *AgentRuns) RecordRead(p RunnerPrincipal, id string, result ToolResult) error {
	outcome := result.Outcome
	if outcome != "succeeded" && (outcome != "failed" || result.DeliveryWithheld) {
		return ErrToolDenied
	}
	r.mu.Lock()
	j, op := r.toolOperation(p, id)
	if op == nil || op.tool != "catalog.read" || result.DeliveryWithheld && j.initiator.MCPCatalog.ServerID == "" && j.initiator.A2ACatalog.IsZero() {
		r.unlock()
		return ErrToolDenied
	}
	if op.task != nil || op.a2a.dispatchBlocked() {
		r.unlock()
		return ErrToolConflict
	}
	if op.state == outcome && op.withheld == result.DeliveryWithheld {
		r.unlock()
		return nil
	}
	if op.state != "authorized" {
		r.unlock()
		return ErrToolConflict
	}
	if pending := op.writing; pending != nil {
		r.unlock()
		if pending.result != result {
			return ErrToolConflict
		}
		<-pending.done
		return pending.err
	}
	pending := &receiptWrite{result: result, done: make(chan struct{})}
	op.writing = pending
	// Even an unconfirmed receipt ends the opportunity to release a reply.
	op.mcpDelivery = nil
	e := r.toolEvent(j, op, id, outcome)
	e.DeliveryWithheld = result.DeliveryWithheld
	r.unlock()
	err := r.sink([]AgentEvent{e})
	r.mu.Lock()
	defer r.unlock()
	op.writing = nil
	if op.a2a != nil {
		op.a2a.receiptUnconfirmed = err != nil
	}
	defer close(pending.done)
	if err != nil {
		pending.err = ErrToolUnavailable
		return pending.err
	}
	op.state = outcome
	op.withheld = result.DeliveryWithheld
	return nil
}
