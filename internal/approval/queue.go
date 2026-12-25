// Package approval implements single-use human authorization. Callers must
// re-run authentication and policy on every retry. The queue never executes
// a request or retains its body, query string, credentials or headers.
package approval

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"
)

const Header = "X-Elida-Approval-ID"

type Config struct {
	Enabled bool          `yaml:"enabled"`
	Actions []string      `yaml:"actions"`
	TTL     time.Duration `yaml:"ttl"`
}

func (c Config) Validate() error {
	if c.TTL < 0 || c.TTL > time.Hour || (c.TTL > 0 && c.TTL < time.Second) {
		return errors.New("approval ttl must be between 1s and 1h")
	}
	if !c.Enabled && len(c.Actions) > 0 {
		return errors.New("approval actions require approvals.enabled")
	}
	for _, a := range c.Actions {
		switch a {
		case "inference", "session.resume", "settings.write", "fleet.write":
		default:
			return errors.New("unknown approval action")
		}
	}
	return nil
}

func (c Config) Requires(action string) bool { return c.Enabled && slices.Contains(c.Actions, action) }

type Request struct {
	Action    string `json:"action"`
	Subject   string `json:"subject"`
	SessionID string `json:"session_id,omitempty"`
	Model     string `json:"model,omitempty"`
	Target    string `json:"target,omitempty"`
}
type Record struct {
	Request
	ID         string    `json:"id"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	BodySHA256 string    `json:"body_sha256"`
	Expires    time.Time `json:"expires_at"`
	State      string    `json:"state"`
	Reviewer   string    `json:"reviewer,omitempty"`
	binding    [32]byte
}

type Queue struct {
	mu      sync.Mutex
	entries map[string]Record
	ttl     time.Duration
	limit   int
	now     func() time.Time
}

func New(cfg Config) *Queue {
	if !cfg.Enabled {
		return nil
	}
	if cfg.TTL == 0 {
		cfg.TTL = 5 * time.Minute
	}
	return &Queue{entries: make(map[string]Record), ttl: cfg.TTL, limit: 1024, now: time.Now}
}

// All reads check expiry under the same lock as transitions. The background
// sweep also discards records on idle servers.
func (q *Queue) sweep() {
	now := q.now()
	for id, item := range q.entries {
		if !now.Before(item.Expires) {
			delete(q.entries, id)
		}
	}
}

func (q *Queue) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			q.mu.Lock()
			q.sweep()
			q.mu.Unlock()
		}
	}
}

func (q *Queue) List() []Record {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	items := make([]Record, 0, len(q.entries))
	for _, v := range q.entries {
		items = append(items, v)
	}
	slices.SortFunc(items, func(a, b Record) int { return a.Expires.Compare(b.Expires) })
	return items
}

func (q *Queue) Review(id, reviewer string, approve bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	item, ok := q.entries[id]
	if !ok || item.State != "pending" || reviewer == "" || reviewer == item.Subject {
		return false
	}
	item.Reviewer = reviewer
	item.State = "denied"
	if approve {
		item.State = "approved"
	}
	q.entries[id] = item
	slog.Info("human approval reviewed", "approval_id", id, "reviewer", reviewer, "decision", item.State, "action", item.Action)
	return true
}

// Require binds the authorization to the authenticated principal, operation,
// exact payload and caller-supplied context (e.g. session incarnation).
func (q *Queue) Require(w http.ResponseWriter, r *http.Request, req Request, body []byte, contextKey string) bool {
	if q == nil || req.Subject == "" || len(req.Subject) > 512 || len(req.SessionID) > 512 || len(req.Model) > 256 || len(req.Target) > 256 || len(r.URL.Path) > 1024 || len(r.Header.Values(Header)) > 1 {
		http.Error(w, "approval unavailable", http.StatusForbidden)
		return false
	}
	sum := sha256.Sum256(body)
	item := Record{Request: req, Method: r.Method, Path: r.URL.Path, BodySHA256: hex.EncodeToString(sum[:])}
	data, _ := json.Marshal([]any{item, r.URL.RawQuery, contextKey})
	item.binding = sha256.Sum256(data)
	id := r.Header.Get(Header)
	q.mu.Lock()
	q.sweep()
	if id != "" {
		existing, ok := q.entries[id]
		granted := ok && existing.State == "approved" && existing.binding == item.binding
		if granted {
			delete(q.entries, id)
		}
		q.mu.Unlock()
		if !granted {
			http.Error(w, "approval invalid, pending, denied or expired", http.StatusForbidden)
			return false
		}
		slog.Info("human approval consumed", "approval_id", id, "action", item.Action, "subject", item.Subject)
		return true
	}
	if len(q.entries) >= q.limit {
		q.mu.Unlock()
		http.Error(w, "approval queue full", http.StatusTooManyRequests)
		return false
	}
	item.ID = rand.Text()
	item.State = "pending"
	item.Expires = q.now().UTC().Add(q.ttl)
	q.entries[item.ID] = item
	q.mu.Unlock()
	slog.Info("human approval requested", "approval_id", item.ID, "action", item.Action, "subject", item.Subject)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "approval_required", "approval_id": item.ID})
	return false
}
