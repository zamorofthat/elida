package session

import "regexp"

// A2ALink joins one session ending to its node in managed history.
// Use digests in SDRs and spans to avoid exposing raw job and node IDs.
// Never authorize a runner operation from these correlation fields.
type A2ALink struct {
	RunRef       string `json:"run_ref"`
	NodeRef      string `json:"node_ref"`
	ParentRef    string `json:"parent_ref,omitempty"`
	PolicySHA256 string `json:"policy_sha256"`
}

var linkDigest = regexp.MustCompile("^[0-9a-f]{64}$")

func (l *A2ALink) Valid() bool {
	return l != nil && linkDigest.MatchString(l.RunRef) && linkDigest.MatchString(l.NodeRef) &&
		(l.ParentRef == "" || linkDigest.MatchString(l.ParentRef) && l.ParentRef != l.NodeRef) && linkDigest.MatchString(l.PolicySHA256)
}

func newA2ALink(job string, node, parent NodeID, pin string) *A2ALink {
	if job == "" || node == "" || pin == "" {
		return nil
	}
	nodeRef := func(id NodeID) string { return digest([]byte("a2a-node\x00" + job + "\x00" + string(id))) }
	l := &A2ALink{RunRef: digest([]byte("a2a-run\x00" + job)), NodeRef: nodeRef(node), PolicySHA256: pin}
	if parent != "" {
		l.ParentRef = nodeRef(parent)
	}
	if !l.Valid() {
		return nil
	}
	return l
}

func (e AgentEvent) A2ALink() *A2ALink {
	return newA2ALink(e.JobID, e.NodeID, e.ParentID, e.A2APolicySHA256)
}

// A2ALink returns a detached copy. A session ID or client metadata alone
// cannot attach an unmanaged session to a job.
func (s *Session) A2ALink() *A2ALink {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.a2aLink == nil {
		return nil
	}
	link := *s.a2aLink
	return &link
}
