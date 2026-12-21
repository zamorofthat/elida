package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sync"
)

// Terms describe the client's chat capabilities, independent of provider
// rewrites. Tools maps names to schema digests. No schema or arguments persist.
type Terms struct {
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

func (m *Manager) ObserveTerms(s *Session, offer, permitted Terms) {
	lock := m.termsLock(s.ID)
	lock.Lock()
	defer lock.Unlock()
	a := s.agreement()
	if a == nil {
		cur, ok := m.store.Get(s.ID)
		if !ok || !cur.StartTime.Equal(s.StartTime) {
			return
		}
		a = cur.agreement()
		fresh := a == nil
		if fresh {
			a = &Agreement{Version: 1, Terms: permitted}
			a.Tools = maps.Clone(permitted.Tools)
			b, _ := json.Marshal(a)
			a.Hash = digest(b)
		}
		s.mu.Lock()
		s.Agreement = a
		s.mu.Unlock()
		if fresh {
			if cur != s {
				sd := sessionToData(cur)
				sd.Agreement = a.clone()
				if dp, ok := m.store.(dataPutter); ok {
					dp.putData(sd)
				}
			}
			m.live.Load().publish(s.ID, LiveEvent{Type: "terms_agreed", AgreementHash: a.Hash})
		}
	}
	finding := func(reason, tool string) {
		ev := LiveEvent{Type: "out_of_terms_call", AgreementHash: a.Hash, Finding: reason}
		if tool != "" {
			ev.ToolRef = digest([]byte(tool))
		}
		m.live.Load().publish(s.ID, ev)
	}
	if offer.Model != a.Model {
		finding("model_changed", "")
	}
	if offer.Stream && !a.Stream {
		finding("streaming_added", "")
	}
	if a.MaxOutput > 0 && (offer.MaxOutput == 0 || offer.MaxOutput > a.MaxOutput) {
		finding("output_limit_exceeded", "")
	}
	for _, name := range slices.Sorted(maps.Keys(offer.Tools)) {
		hash, ok := a.Tools[name]
		if !ok {
			finding("tool_added", name)
		} else if hash != offer.Tools[name] {
			finding("schema_changed", name)
		}
	}
}
