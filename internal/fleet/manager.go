package fleet

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type status struct {
	policy
	AppliedRevision uint64     `json:"applied_revision"`
	LastSeen        *time.Time `json:"last_seen"`
}

// A single high-water mark lets us discard removed IDs and grants without
// ever reusing their revisions, even across multiple manager restarts.
type snapshot struct {
	RetiredRevision *uint64  `json:"retired_revision"`
	Policies        []policy `json:"policies"`
}

type manager struct {
	path            string
	ids             []string
	tokens          map[string]string
	retiredRevision uint64

	mu     sync.Mutex
	agents map[string]status
}

func loadManager(cfg Config, tokens map[string]string) (*manager, error) {
	m := &manager{path: cfg.StateFile, tokens: tokens, agents: make(map[string]status)}
	var stored snapshot
	file, err := os.Open(m.path)
	if err == nil {
		ok := decode(file, maxAgents*maxMessage, &stored)
		if !ok {
			// Legacy snapshots contain only the policy array.
			_, err = file.Seek(0, 0)
			stored.RetiredRevision = new(uint64)
			ok = err == nil && decode(file, maxAgents*maxMessage, &stored.Policies)
		}
		_ = file.Close()
		if !ok || stored.RetiredRevision == nil || len(stored.Policies) == 0 || len(stored.Policies) > maxAgents {
			return nil, errors.New("invalid fleet state file")
		}
		m.retiredRevision = *stored.RetiredRevision
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, p := range stored.Policies {
		if !p.valid() || m.agents[p.ID].Revision != 0 {
			return nil, errors.New("invalid policy or duplicate ID in fleet state file")
		}
		m.agents[p.ID] = status{policy: p}
	}
	for id, s := range m.agents {
		if _, enrolled := tokens[id]; !enrolled {
			m.retiredRevision = max(m.retiredRevision, s.Revision)
			delete(m.agents, id)
		}
	}
	for _, a := range cfg.Agents {
		m.ids = append(m.ids, a.ID)
		if _, ok := m.agents[a.ID]; !ok {
			if m.retiredRevision == ^uint64(0) {
				return nil, errors.New("fleet enrollment revision exhausted")
			}
			m.agents[a.ID] = status{policy: policy{
				ID: a.ID, Revision: m.retiredRevision + 1, Suspended: new(true), AllowedModels: []string{},
			}}
		}
	}
	return m, m.save()
}

// save atomically replaces the private snapshot. Tokens, agent check-ins
// and policies for removed agents are never serialized.
func (m *manager) save() error {
	policies := make([]policy, 0, len(m.ids))
	for _, id := range m.ids {
		policies = append(policies, m.agents[id].policy)
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.path), ".fleet-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = json.NewEncoder(tmp).Encode(snapshot{RetiredRevision: &m.retiredRevision, Policies: policies})
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.path)
}

// ServeAdmin must be behind the control API's operator authentication.
// PUT replaces an agent's policy only if its current revision matches.
func (f *Fleet) ServeAdmin(w http.ResponseWriter, r *http.Request) {
	m := f.manager
	if m == nil || r.URL.EscapedPath() != adminPath {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		m.mu.Lock()
		agents := make([]status, 0, len(m.ids))
		for _, id := range m.ids {
			agents = append(agents, m.agents[id])
		}
		m.mu.Unlock()
		writeJSON(w, map[string]any{"agents": agents})
	case http.MethodPut:
		var p policy
		if !decode(r.Body, maxMessage, &p) || !p.valid() {
			http.Error(w, "invalid fleet policy", http.StatusBadRequest)
			return
		}
		updated, code := m.update(p)
		if code != http.StatusOK {
			http.Error(w, http.StatusText(code), code)
			return
		}
		writeJSON(w, updated)
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (m *manager) update(p policy) (status, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.agents[p.ID]
	if !ok || m.tokens[p.ID] == "" {
		return status{}, http.StatusNotFound
	}
	if old.Revision != p.Revision || p.Revision == ^uint64(0) {
		return status{}, http.StatusConflict
	}
	p.Revision++
	updated := old
	updated.policy = p
	m.agents[p.ID] = updated
	if err := m.save(); err != nil {
		m.agents[p.ID] = old
		return status{}, http.StatusInternalServerError
	}
	return updated, http.StatusOK
}

// ServeSync authenticates a single enrolled agent, records its reported
// revision and returns only that agent's current policy.
func (f *Fleet) ServeSync(w http.ResponseWriter, r *http.Request) {
	m := f.manager
	if m == nil || r.URL.EscapedPath() != syncPath {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if len(r.Header.Values("Authorization")) != 1 || len(r.Header.Values("X-API-Key")) != 0 {
		unauthorized(w)
		return
	}
	var h heartbeat
	if !decode(r.Body, maxMessage, &h) || h.AppliedRevision == nil {
		http.Error(w, "invalid fleet heartbeat", http.StatusBadRequest)
		return
	}
	key, ok := m.tokens[h.ID]
	if !ok || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
		unauthorized(w)
		return
	}

	m.mu.Lock()
	s := m.agents[h.ID]
	s.LastSeen, s.AppliedRevision = new(time.Now().UTC()), *h.AppliedRevision
	m.agents[h.ID] = s
	m.mu.Unlock()
	writeJSON(w, s.policy)
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="ELIDA Fleet"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func writeJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}
