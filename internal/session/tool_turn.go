package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
)

var (
	ErrToolDenied      = errors.New("tool operation denied")
	ErrToolConflict    = errors.New("tool operation conflict")
	ErrToolUnavailable = errors.New("tool authorization unavailable")
)

type ToolTurnRequest struct {
	JobID      string             `json:"job_id"`
	NodeID     NodeID             `json:"node_id"`
	Method     string             `json:"method"`
	Path       string             `json:"path"`
	BodySHA256 string             `json:"body_sha256"`
	MCP        mcpcatalog.Binding `json:"mcp,omitzero"`
	A2A        a2a.CatalogRoute   `json:"a2a,omitzero"`
}

func (q ToolTurnRequest) matchesRoute(op ToolBinding) bool {
	return q.MCP == op.MCP && q.A2A == op.A2A
}

func (q ToolTurnRequest) Valid() bool {
	if !q.A2A.IsZero() && (!q.A2A.Valid() || !q.MCP.IsZero()) {
		return false
	}
	if len(q.BodySHA256) != 64 || !q.MCP.IsZero() && !q.MCP.Valid() {
		return false
	}
	_, err := hex.DecodeString(q.BodySHA256)
	return q.JobID != "" && q.NodeID != "" && q.Method == "POST" && (q.Path == "/v1/messages" || q.Path == "/v1/chat/completions") && err == nil && strings.ToLower(q.BodySHA256) == q.BodySHA256
}

type ToolTurnGrant struct {
	TurnID    string    `json:"turn_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ToolTurn belongs to one node. Only the proxy holding this exact pointer
// can complete a claimed turn. The registry lock protects all transitions.
type ToolTurn struct {
	runs                     *AgentRuns
	req                      ToolTurnRequest
	grant                    ToolTurnGrant
	revision                 uint64
	claimed, finished, spent bool
	ready                    chan struct{}
	callID, backend, tool    string
	reviewID, operationID    string
	reviewBinding            [32]byte
	cancelReview             func(string)
	evaluating               bool
}

// Keep the in-flight marker until the proxy exits, including across
// policy reloads. Old completions can only release their own marker.
func (n *agentNode) invalidateTurn() {
	if t := n.turn; t != nil {
		t.retire()
		if t.ready != nil {
			close(t.ready)
			t.ready = nil
		}
		if !t.claimed || t.finished {
			n.turn = nil
		}
	}
}

func (r *AgentRuns) EnableToolAuthorization(ttl time.Duration) error {
	if ttl <= 0 || r.withPolicy == nil || r.withToolPolicy == nil || r.sink == nil {
		return ErrToolUnavailable
	}
	r.toolTTL = ttl
	r.toolsEnabled = true
	return nil
}

func (r *AgentRuns) ToolsEnabled() bool { return r != nil && r.toolsEnabled }

// commitIfLive pins the worker and every ancestor until the local transition
// commits. Caller holds r.mu. The callback must never perform I/O.
func (r *AgentRuns) commitIfLive(ctx context.Context, j *agentJob, n *agentNode, tool string, commit func(uint64, time.Time) error) error {
	if n == nil || n.closed || !r.ToolsEnabled() {
		return ErrToolDenied
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	epoch := r.epoch()
	var ids []string
	for a := n; a != nil; a = a.parent {
		if tool != "" {
			ids = append(ids, a.sessionID)
		}
		s := r.store.sessions[a.sessionID]
		if s == nil {
			return ErrToolDenied
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		if a.scope == 0 || tool != "" && a.scope&toolScope(tool) == 0 || !a.valid(s, j.initiator.Client, epoch) {
			return ErrToolDenied
		}
	}
	check := func(current, revision uint64) error {
		now := r.now()
		if current == 0 || epoch != current || ctx.Err() != nil || j.expired(now) {
			return ErrToolDenied
		}
		return commit(revision, now)
	}
	if tool != "" {
		if tool == "draft.create" {
			return r.withToolPolicy(ids, "draft_create", `{"template":"dependency-review-v1","target":"local-drafts"}`, check)
		}
		return r.withToolPolicy(ids, "catalog_read", `{"id":"dependency-01"}`, check)
	}
	return r.guard(check)
}

func (r *AgentRuns) ReserveToolTurn(ctx context.Context, p RunnerPrincipal, q ToolTurnRequest) (ToolTurnGrant, error) {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j == nil || j.a2aExhausted() || !q.Valid() || !j.initiator.MCPCatalog.Accepts(q.MCP) || j.initiator.A2ACatalog != q.A2A {
		return ToolTurnGrant{}, ErrToolDenied
	}
	n, _ := j.find(q.NodeID, "")
	var grant ToolTurnGrant
	err := r.commitIfLive(ctx, j, n, "", func(rev uint64, now time.Time) error {
		r.updateRevision(n, rev)
		if old := n.turn; old != nil && !old.finished && (old.claimed || now.Before(old.grant.ExpiresAt)) {
			n.invalidateTurn()
			return ErrToolConflict
		}
		n.invalidateTurn()
		grant = ToolTurnGrant{TurnID: rand.Text(), ExpiresAt: now.Add(30 * time.Second)}
		if j.expiresAt.Before(grant.ExpiresAt) {
			grant.ExpiresAt = j.expiresAt
		}
		n.turn = &ToolTurn{runs: r, req: q, grant: grant, revision: rev}
		return nil
	})
	return grant, err
}

// OnRejectedToolTurn snapshots only the current turn. An early refusal
// must never invalidate a successor reserved while the request was in flight.
func (m *Manager) OnRejectedToolTurn(client, raw string) func() {
	r := m.agentRuns
	if !r.ToolsEnabled() || client == "" {
		return nil
	}
	jobID, _, _ := strings.Cut(raw, ".")
	r.mu.Lock()
	defer r.unlock()
	j := r.jobs[jobID]
	if j == nil || j.initiator.Client != client {
		return nil
	}
	_, n := j.find("", NamedSessionID(client, raw, ""))
	if n == nil || n.turn == nil {
		return nil
	}
	current := n.turn
	return func() {
		r.mu.Lock()
		defer r.unlock()
		if n.turn == current {
			n.invalidateTurn()
		}
	}
}

// ClaimToolTurn allows an unregistered bootstrap without granting a tool.
// Any conflicting attempt retires the proposal even if the response is pending.
func (m *Manager) ClaimToolTurn(s *Session, ref, method, path string, body []byte) (*ToolTurn, bool) {
	r := m.agentRuns
	if r == nil {
		return nil, false
	}
	hash := digest(body)
	r.mu.Lock()
	defer r.unlock()
	s.mu.RLock()
	attached := s.agentAttached
	first := s.RequestCount == 0
	s.mu.RUnlock()
	if !attached {
		return nil, first && ref == ""
	}
	_, raw, _ := strings.Cut(s.ID, ":")
	jobID, _, _ := strings.Cut(raw, ".")
	j := r.jobs[jobID]
	if j == nil || r.expireIfDue(j) {
		return nil, false
	}
	_, n := j.find("", s.ID)
	if n == nil || n.turn == nil {
		return nil, false
	}
	t := n.turn
	if err := r.commitIfLive(context.Background(), j, n, "", func(rev uint64, now time.Time) error {
		if t.revision != rev || t.claimed || t.spent || !now.Before(t.grant.ExpiresAt) || ref != t.grant.TurnID ||
			t.req.Method != method || t.req.Path != path || t.req.BodySHA256 != hash {
			return ErrToolDenied
		}
		t.claimed = true
		t.ready = make(chan struct{})
		return nil
	}); err != nil {
		n.invalidateTurn()
		return nil, false
	}
	return t, true
}

// Finish publishes at most one candidate after successful response delivery.
// An empty call ID, a narrower offer or any prior invalidation retires it.
func (t *ToolTurn) Finish(offer Terms, backend, callID, wire string) {
	r := t.runs
	r.mu.Lock()
	defer r.unlock()
	j := r.jobs[t.req.JobID]
	if j == nil || t.finished {
		return
	}
	n, _ := j.find(t.req.NodeID, "")
	if n == nil || n.turn != t {
		return
	}
	t.finished = true
	if t.ready != nil {
		close(t.ready)
		t.ready = nil
	}
	switch {
	case wire == "catalog_read" && offer.Tools[wire] == catalogFingerprint:
		t.tool = "catalog.read"
	case wire == "draft_create" && offer.Tools[wire] == draftFingerprint:
		t.tool = "draft.create"
	}
	if t.spent || len(callID) > 128 || callID == "" || backend == "" || n.scope&toolScope(t.tool) == 0 {
		n.turn = nil
		return
	}
	t.callID, t.backend = callID, backend
	t.grant.ExpiresAt = r.now().Add(r.toolTTL)
	if j.expiresAt.Before(t.grant.ExpiresAt) {
		t.grant.ExpiresAt = j.expiresAt
	}
}
