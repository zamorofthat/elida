package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
)

// AgentJobPrefix marks runner-owned IDs for removal from provider headers.
const AgentJobPrefix = "ar_"

var (
	ErrAgentCapacity       = errors.New("agent run capacity reached")
	ErrInvalidRegistration = errors.New("invalid agent registration request")
	errRegistration        = errors.New("agent registration denied")
)

// AgentInitiator is supplied by the authenticated control plane only.
type AgentInitiator struct {
	Issuer, Subject, Runner, Client, Profile string
	MCPCatalog                               mcpcatalog.Registration `json:"-"`
	A2ACatalog                               a2a.CatalogRoute        `json:"-"`
}

type AgentTicket struct {
	JobID     string    `json:"job_id"`
	Ticket    string    `json:"ticket"`
	Deadline  time.Time `json:"deadline"`
	ExpiresAt time.Time `json:"expires_at"`
}

type AgentRoot struct {
	JobID  string `json:"job_id"`
	NodeID string `json:"node_id"`
}

const (
	maxDepth     = 4
	maxChildren  = 16
	maxTreeNodes = 64
	maxLiveNodes = 4096
)

type NodeID string
type ProfileID string

// RunnerPrincipal comes only from the local runner authenticator.
type RunnerPrincipal struct{ Runner string }

type RegisterRequest struct {
	JobID     string    `json:"job_id"`
	SessionID string    `json:"session_id"`
	Profile   ProfileID `json:"profile,omitempty"`
	Ticket    string    `json:"ticket,omitempty"`
	ParentID  NodeID    `json:"parent_id,omitempty"`
}

type NodePermission struct {
	Tool           string `json:"tool"`
	Target         string `json:"target"`
	ReviewRequired bool   `json:"review_required"`
}

// NodeView is a detached snapshot. Counts describe child registrations,
// never tool executions. Session identity and agreement evidence stay private.
type NodeView struct {
	JobID       string           `json:"job_id"`
	NodeID      NodeID           `json:"node_id"`
	RootID      NodeID           `json:"root_id"`
	ParentID    NodeID           `json:"parent_id,omitempty"`
	Profile     ProfileID        `json:"profile"`
	Depth       int              `json:"depth"`
	Lifecycle   string           `json:"lifecycle"`
	Permissions []NodePermission `json:"permissions"`
	Allowed     int              `json:"children_allowed"`
	Denied      uint64           `json:"children_denied"`
}

// A2ABudget counts local reservations across a managed job, including
// grants whose final audit or delivery could not be confirmed.
type A2ABudget struct {
	Limit int `json:"limit"`
	Used  int `json:"used"`
}

const maxA2AReservations = 16

func (b A2ABudget) Valid() bool {
	return b.Limit == maxA2AReservations && b.Used >= 0 && b.Used <= b.Limit
}

type RunView struct {
	A2AOperations []A2AOperationView `json:"a2a_operations,omitempty"`
	A2ABudget     *A2ABudget         `json:"a2a_budget,omitempty"`
	JobID         string             `json:"job_id"`
	ExpiresAt     time.Time          `json:"expires_at"`
	Nodes         []NodeView         `json:"nodes"`
}

type agentJob struct {
	id                  string
	sequence            uint64
	initiator           AgentInitiator
	ticket              [32]byte
	deadline, expiresAt time.Time
	agentNode
	nodes                 []*agentNode
	operations            map[string]*toolOperation
	catalogReadAuthorized bool
	a2aReservations       int
}

func (j *agentJob) a2aExhausted() bool {
	return j.a2aReservations >= maxA2AReservations
}

// AgentRuns is process-local. No job, ticket or incarnation comes from history.
// Hold mu before pinning the store entry, then take the session lock.
type AgentRuns struct {
	mu             sync.Mutex
	store          *MemoryStore
	now            func() time.Time
	jobs           map[string]*agentJob
	slots          int
	operationCount int
	toolsEnabled   bool
	toolTTL        time.Duration
	withToolPolicy func([]string, string, string, func(uint64, uint64) error) error
	epoch          func() uint64
	withPolicy     func(func(uint64, uint64) error) error
	sink           func([]AgentEvent) error
	events         []AgentEvent
	notices        []chan struct{}
}

// EnableAgentRuns runs once before starting the listeners.
func (m *Manager) EnableAgentRuns() (*AgentRuns, error) {
	store, ok := m.store.(*MemoryStore)
	if !ok || m.agentRuns != nil {
		return nil, errors.New("agent registration requires a fresh memory manager")
	}
	m.agentRuns = &AgentRuns{
		store: store, now: time.Now,
		epoch: func() uint64 { return 1 }, jobs: make(map[string]*agentJob),
	}
	return m.agentRuns, nil
}

func (r *AgentRuns) Start(op AgentInitiator, expiry time.Time) (AgentTicket, error) {
	r.mu.Lock()
	defer r.unlock()
	now := r.now()
	if op.Subject == "" || op.Issuer == "" || op.Client == "" || op.Runner == "" || op.Profile == "" || !now.Before(expiry) {
		return AgentTicket{}, errors.New("invalid agent initiator")
	}
	if op.MCPCatalog != (mcpcatalog.Registration{}) && (!r.ToolsEnabled() || op.Profile != "reader" || !op.MCPCatalog.Valid()) {
		return AgentTicket{}, ErrToolDenied
	}
	if !op.A2ACatalog.IsZero() {
		limit, ok := op.A2ACatalog.Deadline()
		if !r.ToolsEnabled() || op.Profile != "reader" || op.MCPCatalog != (mcpcatalog.Registration{}) || !ok || !now.Before(limit) {
			return AgentTicket{}, ErrToolDenied
		}
		if expiry.After(limit) {
			expiry = limit
		}
	}
	pending := 0
	for _, j := range r.jobs {
		if j.expired(now) {
			r.expireLocked(j)
			continue
		}
		if j.nodeID == "" {
			pending++
		}
	}
	if pending >= 256 || !r.hasSpace(now) {
		return AgentTicket{}, ErrAgentCapacity
	}
	if limit := now.Add(time.Hour); expiry.After(limit) {
		expiry = limit
	}
	deadline := now.Add(time.Minute)
	if expiry.Before(deadline) {
		deadline = expiry
	}
	grant := AgentTicket{JobID: AgentJobPrefix + rand.Text(), Ticket: rand.Text(), Deadline: deadline, ExpiresAt: expiry}
	r.slots++
	r.jobs[grant.JobID] = &agentJob{id: grant.JobID, initiator: op, ticket: sha256.Sum256([]byte(grant.Ticket)), deadline: deadline, expiresAt: expiry}
	return grant, nil
}

// Reserve the first named incarnation for the root. Only sessions created
// after the root attaches can participate as children.
func (r *AgentRuns) created(s *Session, client string) {
	raw, ok := strings.CutPrefix(s.ID, client+":")
	if !ok || client == "" || !strings.HasPrefix(raw, AgentJobPrefix) || !SafeID(raw) {
		return
	}
	id, suffix, ok := strings.Cut(raw, ".")
	if !ok || suffix == "" {
		return
	}
	r.mu.Lock()
	defer r.unlock()
	j := r.jobs[id]
	if j == nil || j.initiator.Client != client || j.expired(r.now()) || j.nodeID == "" && j.incarnation != "" {
		return
	}
	s.agentIncarnation = rand.Text()
	s.agentEpoch = r.epoch()
	// The runner must register the parent before the child's first turn.
	s.agentPriorNodes = len(j.nodes)
	if j.nodeID == "" {
		j.incarnation, j.sessionID = s.agentIncarnation, s.ID
	}
}

// A waiter must follow this delivery, even if the same explicit ID is reused.
type agentDelivery struct {
	done        chan struct{}
	incarnation string
	revoked     <-chan struct{}
	revision    uint64
}

// BeginAgentChat marks the first explicit chat response as in flight.
// Call the returned function on every exit, including failed writes.
func (s *Session) BeginAgentChat() func(bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agentIncarnation == "" || s.RequestCount != 1 || s.agentPending != nil || s.agentChat {
		return nil
	}
	s.agentPending = &agentDelivery{done: make(chan struct{}), incarnation: s.agentIncarnation}
	return func(delivered bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.agentChat = delivered && s.RequestCount == 1 && s.State == Active && s.resumeCount == 0
		close(s.agentPending.done)
		s.agentPending = nil
	}
}

func (m *Manager) RegisterNode(ctx context.Context, principal RunnerPrincipal, request RegisterRequest) (NodeView, error) {
	if m.agentRuns == nil {
		return NodeView{}, errRegistration
	}
	return m.agentRuns.RegisterNode(ctx, principal, request)
}

// RegisterNode waits for an in-flight final write without holding locks.
// Recheck all identities, limits and lifetimes when the write finishes.
func (r *AgentRuns) RegisterNode(ctx context.Context, p RunnerPrincipal, q RegisterRequest) (NodeView, error) {
	if q.JobID == "" || q.SessionID == "" || (q.Ticket == "") == (q.ParentID == "") ||
		(q.ParentID != "" && q.Profile == "") {
		return NodeView{}, ErrInvalidRegistration
	}
	if !SafeID(q.SessionID) || !strings.HasPrefix(q.SessionID, q.JobID+".") {
		return NodeView{}, errRegistration
	}
	v, pending, err := r.tryRegister(ctx, p, q, nil)
	if pending != nil {
		select {
		case <-pending.revoked:
			err = errRegistration
		case <-pending.done:
			v, _, err = r.tryRegister(ctx, p, q, pending)
		case <-ctx.Done():
			return NodeView{}, ctx.Err()
		case <-time.After(5 * time.Second):
			err = errRegistration
		}
	}
	// Count the final refusal once, including a delivery timeout. A wait
	// followed by a successful attachment is not a denial.
	if err != nil && q.ParentID != "" {
		r.mu.Lock()
		if j := r.runnerJobLocked(p.Runner, q.JobID); j != nil {
			if parent, _ := j.find(q.ParentID, ""); parent != nil {
				parent.denied++
			}
		}
		r.unlock()
	}
	return v, err
}

func (r *AgentRuns) runnerJobLocked(runner, id string) *agentJob {
	j := r.jobs[id]
	if j == nil || j.initiator.Runner != runner || r.expireIfDue(j) {
		return nil
	}
	return j
}

// A job contains at most 64 nodes. Registration order is also the stable
// order for inspection. A spent session ID cannot be rebound after deletion.
func (j *agentJob) find(parentID NodeID, sid string) (parent, bound *agentNode) {
	for _, n := range j.nodes {
		if n.nodeID == parentID {
			parent = n
		}
		if n.sessionID == sid {
			bound = n
		}
	}
	return parent, bound
}

func (r *AgentRuns) tryRegister(ctx context.Context, p RunnerPrincipal, q RegisterRequest, expected *agentDelivery) (NodeView, *agentDelivery, error) {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(p.Runner, q.JobID)
	if j == nil {
		return NodeView{}, nil, errRegistration
	}
	sid := NamedSessionID(j.initiator.Client, q.SessionID, "")
	parent, bound := j.find(q.ParentID, sid)
	if q.ParentID == "" {
		if j.nodeID != "" || j.ticket != sha256.Sum256([]byte(q.Ticket)) || j.sessionID != sid ||
			q.Profile != "" && string(q.Profile) != j.initiator.Profile {
			return NodeView{}, nil, errRegistration
		}
		q.Profile = ProfileID(j.initiator.Profile)
	} else {
		if parent == nil {
			return NodeView{}, nil, errRegistration
		}
		if bound != nil {
			if bound.parent != parent || bound.profile != q.Profile {
				return NodeView{}, nil, errRegistration
			}
		} else {
			if parent.depth >= maxDepth || parent.children >= maxChildren || len(j.nodes) >= maxTreeNodes {
				return NodeView{}, nil, errRegistration
			}
			if !r.hasSpace(r.now()) {
				return NodeView{}, nil, ErrAgentCapacity
			}
		}
	}

	return r.bindLocked(ctx, j, q, sid, parent, bound, expected)
}

// bindLocked pins the entire chain through attachment. The registry serializes
// multi-session locking. An existing binding can only retry its exact
// parent, so the candidate cannot also appear in this ancestor walk.
func (r *AgentRuns) bindLocked(ctx context.Context, j *agentJob, q RegisterRequest, sid string, parent, bound *agentNode, expected *agentDelivery) (NodeView, *agentDelivery, error) {
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	s := r.store.sessions[sid]
	if s == nil {
		return NodeView{}, nil, errRegistration
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if expected != nil && expected.incarnation != s.agentIncarnation {
		return NodeView{}, nil, errRegistration
	}
	if parent != nil && parent.index >= s.agentPriorNodes {
		return NodeView{}, nil, errRegistration
	}
	epoch := r.epoch()
	requested := profileScope(q.Profile)
	for a := parent; a != nil; a = a.parent {
		ancestor := r.store.sessions[a.sessionID]
		if ancestor == nil {
			return NodeView{}, nil, errRegistration
		}
		ancestor.mu.RLock()
		defer ancestor.mu.RUnlock()
		if !a.valid(ancestor, j.initiator.Client, epoch) || requested == 0 || requested&a.scope != requested {
			return NodeView{}, nil, errRegistration
		}
	}
	var result NodeView
	var pending *agentDelivery
	// A reload can publish a new revision before its cancellation callback
	// reaches the registry. Check it again under the policy read lock and
	// hold that lock until the attachment commits.
	err := r.guard(func(current, revision uint64) error {
		if ctx.Err() != nil || j.expired(r.now()) || epoch != current || !matchesWorker(s, j.initiator.Client) {
			return errRegistration
		}
		if expected != nil && expected.revision != revision {
			return errRegistration
		}
		if bound != nil {
			if !bound.valid(s, j.initiator.Client, epoch) {
				return errRegistration
			}
			result = bound.view(q.JobID, j.nodeID)
			return nil
		}
		if s.RequestCount != 1 || s.agentAttached || parent == nil && j.incarnation != s.agentIncarnation {
			return errRegistration
		}
		if !s.agentChat {
			if s.agentPending != nil {
				// Concurrent submissions for this delivery can name different parents.
				wait := *s.agentPending
				wait.revision = revision
				if parent != nil {
					r.updateRevision(parent, revision)
					if parent.done == nil {
						parent.done = make(chan struct{})
					}
					wait.revoked = parent.done
				}
				pending = &wait
			}
			return errRegistration
		}
		var attachErr error
		result, attachErr = r.attachLocked(j, q, s, parent, requested, epoch, revision)
		return attachErr
	})
	return result, pending, err
}

func (r *AgentRuns) attachLocked(j *agentJob, q RegisterRequest, s *Session, parent *agentNode, requested capabilities, epoch, revision uint64) (NodeView, error) {
	n := agentNode{
		nodeID: NodeID(rand.Text()), index: len(j.nodes), sessionID: s.ID, incarnation: s.agentIncarnation,
		profile: q.Profile, parent: parent, revision: revision,
	}
	if hash := s.agentAgreementHashLocked(); hash != "" && epoch != 0 && s.agentEpoch == epoch {
		n.epoch, n.agreementVersion, n.agreementHash = epoch, s.Agreement.Version, hash
		n.scope = requested & agreementScope(s.Agreement)
	}
	if parent != nil {
		if n.scope != requested {
			return NodeView{}, errRegistration
		}
		n.depth = parent.depth + 1
		parent.children++
		r.slots++
		j.nodes = append(j.nodes, &n)
	} else {
		j.ticket = [32]byte{}
		j.agentNode = n
		j.nodes = []*agentNode{&j.agentNode}
	}
	s.agentAttached = true
	jobID, nodeID := j.id, n.nodeID
	s.agentClose = func(reason string) { r.closeBranch(jobID, nodeID, reason) }
	view := n.view(q.JobID, j.nodeID)
	s.a2aLink = newA2ALink(jobID, nodeID, view.ParentID, j.initiator.A2ACatalog.PolicySHA256)
	r.record(j, &n, "registered", "")
	return view, nil
}

// Root recovers a lost registration reply. A reference is never a grant.
func (r *AgentRuns) Root(runner, id string) (AgentRoot, bool) {
	r.mu.Lock()
	defer r.unlock()
	j := r.runnerJobLocked(runner, id)
	if j == nil || j.nodeID == "" || r.refresh(j) == 0 {
		return AgentRoot{}, false
	}
	return AgentRoot{JobID: id, NodeID: string(j.nodeID)}, true
}
