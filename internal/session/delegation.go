package session

import (
	"time"

	"elida/internal/mcpcatalog"
)

// A capability represents a whole operation, including its fixed destination,
// schema and review requirement. No combination can remove a review.
type capabilities uint8

const (
	readCatalog capabilities = 1 << iota
	reviewDraft
)

func profileScope(profile ProfileID) capabilities {
	switch profile {
	case "supervisor":
		return readCatalog | reviewDraft
	case "researcher", "reader":
		return readCatalog
	case "writer":
		return reviewDraft
	default:
		return 0
	}
}

// These are the canonical JSON encodings used by the proxy's schema digest.
// The catalog item, draft template and target are part of the contract.
var (
	catalogFingerprint = mcpcatalog.SchemaDigest()
	draftFingerprint   = digest([]byte(`{"additionalProperties":false,"properties":{"target":{"enum":["local-drafts"],"type":"string"},"template":{"enum":["dependency-review-v1"],"type":"string"}},"required":["template","target"],"type":"object"}`))
)

func agreementScope(a *Agreement) capabilities {
	var scope capabilities
	if a.Tools[mcpcatalog.Tool] == catalogFingerprint {
		scope |= readCatalog
	}
	if a.Tools["draft_create"] == draftFingerprint {
		scope |= reviewDraft
	}
	return scope
}

type agentNode struct {
	nodeID                 NodeID
	sessionID, incarnation string
	epoch                  uint64
	agreementHash          string
	agreementVersion       int
	parent                 *agentNode
	profile                ProfileID
	scope                  capabilities
	index, depth, children int
	denied                 uint64
	closed                 bool
	revision               uint64
	done                   chan struct{}
	turn                   *ToolTurn
}

func (n *agentNode) view(job string, root NodeID) NodeView {
	v := NodeView{
		JobID: job, NodeID: n.nodeID, RootID: root, Profile: n.profile,
		Depth: n.depth, Lifecycle: "active", Allowed: n.children, Denied: n.denied,
		Permissions: []NodePermission{},
	}
	if n.parent != nil {
		v.ParentID = n.parent.nodeID
	}
	if n.closed {
		v.Lifecycle = "closed"
		return v
	}
	v.Permissions = n.scope.permissions()
	return v
}

func (scope capabilities) permissions() []NodePermission {
	permissions := []NodePermission{}
	if scope&readCatalog != 0 {
		permissions = append(permissions, NodePermission{Tool: "catalog.read", Target: "dependency-01"})
	}
	if scope&reviewDraft != 0 {
		permissions = append(permissions, NodePermission{Tool: "draft.create", Target: "local-drafts", ReviewRequired: true})
	}
	return permissions
}

// Only fresh, unresumed sessions qualify. The incarnation is never persisted.
func matchesWorker(s *Session, client string) bool {
	return s.agentIncarnation != "" && s.State == Active && s.resumeCount == 0 && !s.IsWebSocket && s.Metadata["client"] == client
}

// Caller pins the store entry and holds the session and registry locks.
// Observation-only roots can be recovered but never gain scope later.
func (n *agentNode) valid(s *Session, client string, epoch uint64) bool {
	if n.closed || s == nil || !s.agentAttached || s.agentIncarnation != n.incarnation || !matchesWorker(s, client) {
		return false
	}
	if n.agreementHash == "" {
		return n.parent == nil && n.scope == 0
	}
	return n.epoch == epoch && s.agentAgreementHashLocked() == n.agreementHash &&
		s.Agreement.Version == n.agreementVersion && agreementScope(s.Agreement)&n.scope == n.scope
}

// refresh walks registration order, so a closed ancestor retires its entire
// subtree before it is counted or shown. Historical slots stay spent.
func (r *AgentRuns) refresh(j *agentJob) int {
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	epoch, revision := r.policySnapshot()
	live := 0
	for _, n := range j.nodes {
		s := r.store.sessions[n.sessionID]
		if n.closed {
			continue
		}
		if n.parent != nil && n.parent.closed {
			r.retireNode(j, n, "ancestor_closed")
			continue
		}
		if n.epoch != 0 && n.epoch != epoch {
			r.retireNode(j, n, "policy_downgrade")
			continue
		}
		valid := false
		if s != nil {
			s.mu.RLock()
			valid = n.valid(s, j.initiator.Client, epoch)
			s.mu.RUnlock()
		}
		if !valid {
			r.retireNode(j, n, "binding_invalid")
			continue
		}
		r.updateRevision(n, revision)
		live++
	}
	return live
}

// slots is an upper bound between sweeps. Only take unrelated session locks
// at the process limit. Pending tickets already reserve their root slot.
func (r *AgentRuns) hasSpace(now time.Time) bool {
	if r.slots < maxLiveNodes {
		return true
	}
	r.slots = 0
	for _, j := range r.jobs {
		if j.expired(now) {
			r.expireLocked(j)
			continue
		}
		if j.nodeID == "" {
			r.slots++
			continue
		}
		if count := r.refresh(j); count > 0 {
			r.slots += count
		} else {
			r.forgetJob(j)
		}
	}
	return r.slots < maxLiveNodes
}

func (j *agentJob) expired(now time.Time) bool {
	return !now.Before(j.expiresAt) || j.nodeID == "" && !now.Before(j.deadline)
}

// Inspect returns a bounded, parent-first snapshot to the verified operator
// or an explicitly authorized administrator of this issuer.
func (r *AgentRuns) Inspect(id, issuer, subject string, admin bool) (RunView, bool) {
	r.mu.Lock()
	defer r.unlock()
	j := r.jobs[id]
	if j == nil || j.initiator.Issuer != issuer || subject == "" || (!admin && j.initiator.Subject != subject) || r.expireIfDue(j) {
		return RunView{}, false
	}
	r.refresh(j)
	view := RunView{JobID: id, ExpiresAt: j.expiresAt, Nodes: make([]NodeView, 0, len(j.nodes))}
	if !j.initiator.A2ACatalog.IsZero() {
		view.A2AOperations = j.a2aOperations()
		view.A2ABudget = &A2ABudget{Limit: maxA2AReservations, Used: j.a2aReservations}
	}
	for _, n := range j.nodes {
		view.Nodes = append(view.Nodes, n.view(id, j.nodeID))
	}
	return view, true
}
