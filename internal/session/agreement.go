package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"sync"
)

// Terms describe the client's chat capabilities, independent of provider
// rewrites. Tools maps names to schema digests. No schema or arguments persist.
type Terms struct {
	Backend   string            `json:"backend,omitempty"`
	Model     string            `json:"model"`
	Stream    bool              `json:"stream"`
	MaxOutput int               `json:"max_output_tokens"`
	Tools     map[string]string `json:"tools"`
}

type Agreement struct {
	Version int    `json:"version"`
	Hash    string `json:"hash,omitempty"`
	Terms
}

func (a *Agreement) clone() *Agreement {
	if a == nil {
		return nil
	}
	copy := *a
	copy.Tools = maps.Clone(a.Tools)
	return &copy
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// EnableTermsObservation serializes first admission and copy-store writes.
func (m *Manager) EnableTermsObservation() { m.observeTerms.Store(true) }

// Shard by logical identity so independent Redis copies in this process
// agree on the first offer. No lock spans a provider call.
func (m *Manager) termsLock(id string) *sync.Mutex {
	h := sha256.Sum256([]byte(id))
	return &m.termsLocks[h[0]]
}

func (s *Session) agreement() *Agreement {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Agreement.clone()
}

// TermsFinding is the last decision for operators. Keeping it separate from
// the negotiated fields makes the agreement hash immutable.
type TermsFinding struct {
	Reason  string `json:"reason"`
	Action  string `json:"action"`
	ToolRef string `json:"tool_ref,omitempty"`
}

func (f *TermsFinding) clone() *TermsFinding {
	if f == nil {
		return nil
	}
	v := *f
	return &v
}

func (m *Manager) PublishTerms(s *Session, ev LiveEvent) {
	if ev.Type == "out_of_terms_call" {
		s.mu.Lock()
		s.LastTermsFinding = &TermsFinding{Reason: ev.Finding, Action: ev.Action, ToolRef: ev.ToolRef}
		s.mu.Unlock()
	}
	m.live.Load().publish(s.ID, ev)
}

func (m *Manager) ObserveTerms(s *Session, offer, permitted Terms) {
	m.CheckTerms(s, offer, permitted, false)
}

// CheckTerms binds at most one accepted offer to this session lifetime.
// The current limits may narrow the original terms, never expand them.
func (m *Manager) CheckTerms(s *Session, offer, permitted Terms, enforce bool) []LiveEvent {
	return m.checkTerms(s, offer, permitted, enforce, true)
}

// PreflightTerms reports enforce-mode denials before asking for external or
// human review. Success reserves nothing. CheckTerms must recheck under the
// same lock when admission completes, since another turn may have won.
func (m *Manager) PreflightTerms(s *Session, offer, permitted Terms) []LiveEvent {
	return m.checkTerms(s, offer, permitted, true, false)
}

func (m *Manager) checkTerms(s *Session, offer, permitted Terms, enforce, commit bool) []LiveEvent {
	lock := m.termsLock(s.ID)
	lock.Lock()
	var revoke func(string)
	defer func() {
		lock.Unlock()
		if revoke != nil {
			revoke("agreement_revoked")
		}
	}()
	cur, ok := m.store.Get(s.ID)
	if !ok || !cur.StartTime.Equal(s.StartTime) || !cur.IsActive() {
		ev := LiveEvent{Type: "out_of_terms_call", Finding: "session_unavailable", Action: "audit"}
		if enforce {
			ev.Action = "deny"
		}
		m.PublishTerms(s, ev)
		return []LiveEvent{ev}
	}
	a := cur.agreement()
	fresh := a == nil
	if fresh {
		a = &Agreement{Version: 1, Terms: permitted}
		a.Tools = maps.Clone(permitted.Tools)
		b, _ := json.Marshal(a)
		a.Hash = digest(b)
	}
	findings := compareTerms(offer, a.Terms)
	if !fresh && len(findings) == 0 {
		findings = compareTerms(offer, permitted)
	}
	if a.Version != 1 || a.Hash == "" {
		findings = []LiveEvent{{Finding: "unsupported_agreement"}}
	}
	var events []LiveEvent
	accepted := !enforce || len(findings) == 0
	if !commit && accepted {
		return nil
	}
	if !fresh || accepted {
		s.mu.Lock()
		// A preflight, copied store record or later mode switch cannot
		// establish provenance for an earlier offer.
		if fresh && commit && enforce && cur == s && s.State == Active && s.resumeCount == 0 && s.RequestCount <= 1 {
			s.enforcedAgreement = a.Hash
		} else if !enforce {
			if s.enforcedAgreement != "" {
				revoke = s.retireAgentLocked()
			}
			s.enforcedAgreement = ""
		}
		s.Agreement = a
		s.mu.Unlock()
	}
	if fresh && accepted {
		if dp, ok := m.store.(dataPutter); ok && cur != s {
			// A stale request must not overwrite accounting or a concurrent agreement.
			err := dp.update(s.ID, func(latest *sessionData) *sessionData {
				if latest == nil || !latest.StartTime.Equal(s.StartTime) || latest.Agreement != nil {
					return nil
				}
				latest.Agreement = a.clone()
				return latest
			})
			if err != nil {
				slog.Error("agreement save failed", "session_id", s.ID, "error", err)
			}
		}
		events = append(events, LiveEvent{Type: "terms_agreed", AgreementHash: a.Hash})
	}
	for _, ev := range findings {
		ev.Type = "out_of_terms_call"
		ev.Action = "audit"
		if enforce {
			ev.Action = "deny"
		}
		if !fresh || accepted {
			ev.AgreementHash = a.Hash
		}
		events = append(events, ev)
	}
	for _, ev := range events {
		m.PublishTerms(s, ev)
	}
	return events
}

func compareTerms(offer, limit Terms) []LiveEvent {
	var events []LiveEvent
	finding := func(reason, tool string) {
		ev := LiveEvent{Finding: reason}
		if tool != "" {
			ev.ToolRef = digest([]byte(tool))
		}
		events = append(events, ev)
	}
	if offer.Backend != limit.Backend {
		finding("backend_changed", "")
	}
	if offer.Model != limit.Model {
		finding("model_changed", "")
	}
	if offer.Stream && !limit.Stream {
		finding("streaming_added", "")
	}
	if limit.MaxOutput > 0 && (offer.MaxOutput == 0 || offer.MaxOutput > limit.MaxOutput) {
		finding("output_limit_exceeded", "")
	}
	for _, name := range slices.Sorted(maps.Keys(offer.Tools)) {
		hash, ok := limit.Tools[name]
		if !ok {
			finding("tool_added", name)
		} else if hash != offer.Tools[name] {
			finding("schema_changed", name)
		}
	}
	return events
}

func (s *Session) AgreementHash() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Agreement == nil {
		return ""
	}
	return s.Agreement.Hash
}

// A v1 agreement must have been committed under enforcement in this
// process. An empty result is observation-only. Caller holds the session lock.
func (s *Session) agentAgreementHashLocked() string {
	if s.State != Active || s.resumeCount != 0 || s.Agreement == nil || s.Agreement.Version != 1 || s.Agreement.Hash != s.enforcedAgreement {
		return ""
	}
	return s.enforcedAgreement
}
