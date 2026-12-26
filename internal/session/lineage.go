package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"
)

// AgentJobPrefix marks runner-owned IDs for removal from provider headers.
const AgentJobPrefix = "ar_"

var ErrAgentCapacity = errors.New("agent run capacity reached")

// AgentInitiator is supplied by the authenticated control plane only.
type AgentInitiator struct {
	Issuer, Subject, Runner, Client, Profile string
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

type agentJob struct {
	initiator           AgentInitiator
	ticket              [32]byte
	deadline, expiresAt time.Time
	incarnation         string
	sessionID           string
	nodeID              string
	agreementHash       string
}

// AgentRuns is process-local. No job, ticket or incarnation comes from history.
// Hold mu before pinning the store entry, then take the session lock.
type AgentRuns struct {
	mu    sync.Mutex
	store *MemoryStore
	now   func() time.Time
	jobs  map[string]*agentJob
}

// EnableAgentRuns runs once before starting the listeners.
func (m *Manager) EnableAgentRuns() (*AgentRuns, error) {
	store, ok := m.store.(*MemoryStore)
	if !ok || m.agentRuns != nil {
		return nil, errors.New("agent registration requires a fresh memory manager")
	}
	m.agentRuns = &AgentRuns{store: store, now: time.Now, jobs: make(map[string]*agentJob)}
	return m.agentRuns, nil
}

func (r *AgentRuns) Start(op AgentInitiator, expiry time.Time) (AgentTicket, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if op.Subject == "" || op.Issuer == "" || op.Client == "" || op.Runner == "" || op.Profile == "" || !now.Before(expiry) {
		return AgentTicket{}, errors.New("invalid agent initiator")
	}
	pending := 0
	for id, j := range r.jobs {
		if !now.Before(j.expiresAt) || j.nodeID == "" && !now.Before(j.deadline) {
			delete(r.jobs, id)
			continue
		}
		if j.nodeID == "" {
			pending++
		}
	}
	// Check live sessions only at capacity so issuing a ticket normally
	// doesn't take locks on unrelated clients' sessions.
	if len(r.jobs) >= 4096 {
		for id, j := range r.jobs {
			if j.nodeID != "" && !r.live(j) {
				delete(r.jobs, id)
			}
		}
	}
	// Reserve space for each ticket's eventual root.
	if pending >= 256 || len(r.jobs) >= 4096 {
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
	r.jobs[grant.JobID] = &agentJob{initiator: op, ticket: sha256.Sum256([]byte(grant.Ticket)), deadline: deadline, expiresAt: expiry}
	return grant, nil
}

// The runner chooses <job>.<fresh suffix>. Remember only the first named
// incarnation, before publishing it to the store. This confers no authority.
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
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.initiator.Client != client || j.incarnation != "" || !r.now().Before(j.deadline) {
		return
	}
	s.agentIncarnation = rand.Text()
	j.incarnation, j.sessionID = s.agentIncarnation, s.ID
}

// BeginAgentChat marks the first explicit chat response as in flight.
// Call the returned function on every exit, including failed writes.
func (s *Session) BeginAgentChat() func(bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agentIncarnation == "" || s.RequestCount != 1 || s.agentPending != nil || s.agentChat {
		return nil
	}
	s.agentPending = make(chan struct{})
	return func(delivered bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.agentChat = delivered && s.RequestCount == 1 && s.State == Active && s.resumeCount == 0
		close(s.agentPending)
		s.agentPending = nil
	}
}

// Register consumes the ticket only when it can return a new root. A runner
// can receive the last bytes before the proxy's final write returns. Wait
// without holding any locks, then revalidate the ticket and session.
func (r *AgentRuns) Register(ctx context.Context, runner, id, ticket, raw string) (AgentRoot, bool) {
	if !SafeID(raw) {
		return AgentRoot{}, false
	}
	root, pending := r.tryRegister(ctx, runner, id, ticket, raw)
	if pending != nil {
		select {
		case <-pending:
			root, _ = r.tryRegister(ctx, runner, id, ticket, raw)
		case <-ctx.Done():
			return AgentRoot{}, false
		case <-time.After(5 * time.Second): // Stay below the runner server's write timeout.
			return AgentRoot{}, false
		}
	}
	return root, root.NodeID != ""
}

func (r *AgentRuns) tryRegister(ctx context.Context, runner, id, ticket, raw string) (AgentRoot, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.nodeID != "" || j.initiator.Runner != runner || j.ticket != sha256.Sum256([]byte(ticket)) || j.sessionID != NamedSessionID(j.initiator.Client, raw, "") {
		return AgentRoot{}, nil
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	s := r.store.sessions[j.sessionID]
	if s == nil {
		return AgentRoot{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || !r.now().Before(j.deadline) || s.RequestCount != 1 || s.agentAttached || !j.matches(s) {
		return AgentRoot{}, nil
	}
	if !s.agentChat {
		return AgentRoot{}, s.agentPending
	}
	s.agentAttached = true
	j.ticket = [32]byte{}
	j.nodeID = rand.Text()
	j.agreementHash = s.agentAgreementHashLocked()
	return AgentRoot{JobID: id, NodeID: j.nodeID}, nil
}

// Caller holds the session lock. A resume changes the generation even
// when both the session pointer and start time are unchanged.
func (j *agentJob) matches(s *Session) bool {
	return j.incarnation != "" && s.agentIncarnation == j.incarnation && s.State == Active && s.resumeCount == 0 && !s.IsWebSocket && s.Metadata["client"] == j.initiator.Client
}

// Caller holds the registry lock.
func (r *AgentRuns) live(j *agentJob) bool {
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	s := r.store.sessions[j.sessionID]
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return j.matches(s) && s.agentAttached
}

// Root recovers a lost registration reply. A reference is never a grant.
func (r *AgentRuns) Root(runner, id string) (AgentRoot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.initiator.Runner != runner || j.nodeID == "" || !r.now().Before(j.expiresAt) || !r.live(j) {
		return AgentRoot{}, false
	}
	return AgentRoot{JobID: id, NodeID: j.nodeID}, true
}
