package session

import (
	"log/slog"
	"time"
)

// TrackPolicy is installed before listeners start. The engine calls the
// listener after publishing the revision and releasing its write lock.
func (r *AgentRuns) TrackPolicy(engine interface {
	EnforcementEpoch() uint64
	WithAgentPolicy(func(uint64, uint64) error) error
	WithAgentToolPolicy([]string, string, string, func(uint64, uint64) error) error
	SetAgentPolicyListener(func())
}) {
	r.epoch = engine.EnforcementEpoch
	r.withPolicy = engine.WithAgentPolicy
	r.withToolPolicy = engine.WithAgentToolPolicy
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
	n.invalidateTurn()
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
	r.forgetJob(j)
}

func (r *AgentRuns) forgetJob(j *agentJob) {
	r.operationCount -= len(j.operations)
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

// AgentEvent contains only server-generated references and bounded labels.
// Sequence orders transitions even when concurrent writes finish out of order.
type AgentEvent struct {
	JobID                    string
	RootID, NodeID, ParentID NodeID
	Profile                  ProfileID
	Sequence, Revision       uint64
	At                       time.Time
	Kind, Reason             string
	OperationID              string
	RunnerRef                string
	MCPServer                string
	MCPRevision              uint64
	A2AAgent                 string
	A2APolicySHA256          string
	A2ATaskRef               string
	A2AContextRef            string
	A2AUpdate                uint32
	A2ABudget                A2ABudget
	DeliveryWithheld         bool
}

// SetEventSink installs the optional history writer before startup.
func (r *AgentRuns) SetEventSink(sink func([]AgentEvent) error) { r.sink = sink }

func (r *AgentRuns) record(j *agentJob, n *agentNode, kind, reason string) {
	if r.sink == nil {
		return
	}
	r.events = append(r.events, r.newEvent(j, n, kind, reason))
}

func (r *AgentRuns) newEvent(j *agentJob, n *agentNode, kind, reason string) AgentEvent {
	j.sequence++
	event := AgentEvent{
		JobID: j.id, RootID: j.nodeID, NodeID: n.nodeID, Profile: n.profile,
		Sequence: j.sequence, Revision: n.revision, At: r.now().UTC(), Kind: kind, Reason: reason,
	}
	if route := j.initiator.A2ACatalog; !route.IsZero() {
		event.A2AAgent = route.AgentID
		event.A2APolicySHA256 = route.PolicySHA256
		event.A2ABudget = A2ABudget{Limit: maxA2AReservations, Used: j.a2aReservations}
	}
	if profileScope(n.profile) == 0 {
		event.Profile = "custom"
	}
	if n.parent != nil {
		event.ParentID = n.parent.nodeID
	}
	return event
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
