package session

import "time"

// ToolFacts is an immutable copy made under the registry, session and
// policy locks. It never goes on the wire. Index zero is the acting node.
type ToolFacts struct {
	Initiator             AgentInitiator
	Profile               ProfileID
	Depth                 int
	Chain                 [maxDepth + 1]ToolAncestor
	Turn                  ToolTurnRequest
	Backend, SchemaDigest string
	Revision              uint64
	ExpiresAt             time.Time
}

type ToolAncestor struct {
	Node                       NodeID
	Incarnation, AgreementHash string
	Version                    int
	Epoch, Resumes             uint64
	Scope                      capabilities
}

func (r *AgentRuns) toolFacts(j *agentJob, n *agentNode, t *ToolTurn) ToolFacts {
	f := ToolFacts{
		Initiator: j.initiator, Profile: n.profile, Depth: n.depth,
		Turn: t.req, Backend: t.backend, Revision: t.revision,
		ExpiresAt: t.grant.ExpiresAt, SchemaDigest: catalogFingerprint,
	}
	if t.tool == "draft.create" {
		f.SchemaDigest = draftFingerprint
	}
	for i, a := 0, n; a != nil; i, a = i+1, a.parent {
		f.Chain[i] = ToolAncestor{
			Node: a.nodeID, Incarnation: a.incarnation, Resumes: r.store.sessions[a.sessionID].resumeCount,
			AgreementHash: a.agreementHash, Version: a.agreementVersion, Epoch: a.epoch, Scope: a.scope,
		}
	}
	return f
}

// ToolGate callbacks are short queue transitions only. External decisions
// have already finished and are part of Binding.
type ToolGate struct {
	ID       string
	Binding  [32]byte
	Required bool
	Denied   bool
	Open     func() (string, error)
	Approved func(consume bool) bool
	Cancel   func(string)
}

type ReviewRequired struct{ ID string }

func (*ReviewRequired) Error() string { return "approval_required" }

func (t *ToolTurn) retire() {
	t.spent = true
	if t.cancelReview != nil {
		t.cancelReview(t.reviewID)
		t.cancelReview = nil
	}
}

func (t *ToolTurn) checkReview(g ToolGate) error {
	if g.Denied {
		t.retire()
		return ErrToolDenied
	}
	if t.reviewID != "" {
		if g.Binding != t.reviewBinding || !g.Required {
			// Changing policy cannot turn a reviewed operation into a direct read.
			t.retire()
			return ErrToolDenied
		}
		if g.ID == "" {
			return nil
		}
		if g.ID != t.reviewID || g.Approved == nil || !g.Approved(false) {
			return ErrToolDenied
		}
		return nil
	}
	if g.ID != "" || !g.Required && t.tool == "draft.create" {
		return ErrToolDenied
	}
	if !g.Required {
		return nil
	}
	if g.Open == nil || g.Approved == nil || g.Cancel == nil {
		return ErrToolUnavailable
	}
	id, err := g.Open()
	if err != nil {
		return err
	}
	if id == "" {
		return ErrToolUnavailable
	}
	t.reviewID, t.reviewBinding, t.cancelReview = id, g.Binding, g.Cancel
	return nil
}
