package session

import (
	"errors"
	"log/slog"
	"time"
)

var errInactiveBinding = errors.New("agent binding unavailable")

// Binding is an opaque snapshot for a local policy check. A snapshot alone
// never authorizes a side effect. Done is a cancellation hint for waiters.
type Binding struct {
	process, jobID, incarnation string
	nodeID                      NodeID
	resumes, epoch, revision    uint64
	scope                       capabilities
	done                        <-chan struct{}
}

func (b Binding) Done() <-chan struct{}         { return b.done }
func (b Binding) Permissions() []NodePermission { return b.scope.permissions() }

// AgentBinding returns only the authenticated runner's live, enforced scope.
func (m *Manager) AgentBinding(p RunnerPrincipal, jobID string, nodeID NodeID) (Binding, error) {
	if m.agentRuns == nil || p.Runner == "" {
		return Binding{}, errInactiveBinding
	}
	var binding Binding
	err := m.agentRuns.withLive(jobID, nodeID, p.Runner, func(b Binding) error {
		binding = b
		return nil
	})
	return binding, err
}

// CommitIfLive rechecks the snapshot while holding every relevant lifetime
// stable. commit must only update local memory. Never wait, perform I/O,
// call policy or reenter the session manager inside commit.
func (m *Manager) CommitIfLive(binding Binding, commit func() error) error {
	r := m.agentRuns
	if r == nil || binding.process != r.process || binding.done == nil || commit == nil {
		return errInactiveBinding
	}
	return r.withLive(binding.jobID, binding.nodeID, "", func(current Binding) error {
		if binding != current {
			return errInactiveBinding
		}
		return commit()
	})
}

// Registration and final reservations take locks in this order: registry,
// store, leaf through root, policy. A concurrent transition either wins
// before the check or observes a completed reservation.
func (r *AgentRuns) withLive(jobID string, id NodeID, runner string, visit func(Binding) error) error {
	r.mu.Lock()
	defer r.unlock()
	j := r.jobs[jobID]
	if j == nil || runner != "" && runner != j.initiator.Runner || r.expireIfDue(j) {
		return errInactiveBinding
	}
	n, _ := j.find(id, "")
	if n == nil || n.closed || n.scope == 0 {
		return errInactiveBinding
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	for a := n; a != nil; a = a.parent {
		s := r.store.sessions[a.sessionID]
		if s == nil {
			return errInactiveBinding
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	return r.guard(func(epoch, revision uint64) error {
		if r.expireIfDue(j) || epoch == 0 {
			return errInactiveBinding
		}
		for a := n; a != nil; a = a.parent {
			if !a.valid(r.store.sessions[a.sessionID], j.initiator.Client, epoch) || a.scope&n.scope != n.scope {
				return errInactiveBinding
			}
		}
		r.updateRevision(n, revision)
		if n.done == nil {
			n.done = make(chan struct{})
		}
		return visit(Binding{
			process: r.process, jobID: j.id, nodeID: id, incarnation: n.incarnation,
			resumes: r.store.sessions[n.sessionID].resumeCount, epoch: epoch,
			revision: revision, scope: n.scope, done: n.done,
		})
	})
}

// TrackPolicy is installed before listeners start. The engine calls the
// listener after publishing the revision and releasing its write lock.
func (r *AgentRuns) TrackPolicy(engine interface {
	EnforcementEpoch() uint64
	WithAgentPolicy(func(uint64, uint64) error) error
	SetAgentPolicyListener(func())
}) {
	r.epoch = engine.EnforcementEpoch
	r.withPolicy = engine.WithAgentPolicy
	engine.SetAgentPolicyListener(func() {
		r.mu.Lock()
		defer r.unlock()
		for _, j := range r.jobs {
			if !r.expireIfDue(j) {
				r.refresh(j)
			}
		}
	})
}

func (r *AgentRuns) guard(visit func(uint64, uint64) error) error {
	if r.withPolicy != nil {
		return r.withPolicy(visit)
	}
	return visit(r.epoch(), 1)
}

func (r *AgentRuns) policySnapshot() (epoch, revision uint64) {
	_ = r.guard(func(e, v uint64) error {
		epoch, revision = e, v
		return nil
	})
	return epoch, revision
}

// Clearing the process-local incarnation is irreversible. The attachment
// marker survives resume. Notify the registry only after dropping local locks.
func (s *Session) retireAgentLocked() func(string) {
	revoke := s.agentClose
	s.agentClose = nil
	s.agentIncarnation = ""
	return revoke
}

func (s *Session) unlockLifecycle(reason string) {
	var revoke func(string)
	if s.State != Active {
		revoke = s.retireAgentLocked()
	}
	s.mu.Unlock()
	if revoke != nil {
		revoke(reason)
	}
}

func (r *AgentRuns) closeBranch(jobID string, id NodeID, reason string) {
	r.mu.Lock()
	defer r.unlock()
	if j := r.jobs[jobID]; j != nil {
		for _, n := range j.nodes {
			switch {
			case n.nodeID == id:
				r.retireNode(j, n, reason)
			case n.parent != nil && n.parent.closed:
				r.retireNode(j, n, "ancestor_closed")
			}
		}
	}
}

func (r *AgentRuns) updateRevision(n *agentNode, revision uint64) {
	if n.revision != revision {
		r.cancel(n)
		n.revision = revision
	}
}

func (r *AgentRuns) cancel(n *agentNode) {
	if n.done != nil {
		r.notices = append(r.notices, n.done)
		n.done = nil
	}
}

func (r *AgentRuns) retireNode(j *agentJob, n *agentNode, reason string) {
	if !n.closed {
		n.closed = true
		r.cancel(n)
		r.record(j, n, "closed", reason)
	}
}

func (r *AgentRuns) expireLocked(j *agentJob) {
	for _, n := range j.nodes {
		r.retireNode(j, n, "expired")
	}
	delete(r.jobs, j.id)
}

func (r *AgentRuns) expireIfDue(j *agentJob) bool {
	if !j.expired(r.now()) {
		return false
	}
	// Unredeemed tickets have no bindings. Leave their removal to the
	// normal sweep, as a delivery waiter may still be unwinding.
	if j.nodeID != "" {
		r.expireLocked(j)
	}
	return true
}

func (r *AgentRuns) expireJobs() {
	r.mu.Lock()
	defer r.unlock()
	now := r.now()
	for _, j := range r.jobs {
		if j.expired(now) {
			r.expireLocked(j)
		}
	}
}

// MaxAgentEventsPerRun bounds registration and closure evidence.
const MaxAgentEventsPerRun = maxTreeNodes * 2

// AgentEvent contains only server-generated references and bounded labels.
// Sequence orders transitions even when concurrent writes finish out of order.
type AgentEvent struct {
	JobID                    string
	RootID, NodeID, ParentID NodeID
	Profile                  ProfileID
	Sequence, Revision       uint64
	At                       time.Time
	Kind, Reason             string
}

// SetEventSink installs the optional history writer before startup.
func (r *AgentRuns) SetEventSink(sink func([]AgentEvent) error) { r.sink = sink }

func (r *AgentRuns) record(j *agentJob, n *agentNode, kind, reason string) {
	if r.sink == nil {
		return
	}
	j.sequence++
	event := AgentEvent{
		JobID: j.id, RootID: j.nodeID, NodeID: n.nodeID, Profile: n.profile,
		Sequence: j.sequence, Revision: n.revision, At: r.now().UTC(), Kind: kind, Reason: reason,
	}
	if profileScope(n.profile) == 0 {
		event.Profile = "custom"
	}
	if n.parent != nil {
		event.ParentID = n.parent.nodeID
	}
	r.events = append(r.events, event)
}

// Release the registry before notifying waiters or touching history. A failed
// history write cannot undo a revocation or recreate authority.
func (r *AgentRuns) unlock() {
	notices, events := r.notices, r.events
	r.notices, r.events = nil, nil
	r.mu.Unlock()
	for _, done := range notices {
		close(done)
	}
	if len(events) > 0 {
		if err := r.sink(events); err != nil {
			slog.Error("agent lineage history write failed", "event_count", len(events))
		}
	}
}
