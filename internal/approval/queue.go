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
	"strings"
	"sync"
	"time"
)

const Header = "X-Elida-Approval-ID"

type Config struct {
	Enabled bool          `yaml:"enabled"`
	Actions []string      `yaml:"actions"`
	TTL     time.Duration `yaml:"ttl"`
}

func (c Config) EffectiveTTL() time.Duration {
	if c.TTL == 0 {
		return 5 * time.Minute
	}
	return c.TTL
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
		case "inference", "session.resume", "settings.write", "fleet.write", ToolAction:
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
	ID          string      `json:"id"`
	AuditID     string      `json:"audit_id,omitempty"`
	Method      string      `json:"method"`
	Path        string      `json:"path"`
	BodySHA256  string      `json:"body_sha256"`
	Expires     time.Time   `json:"expires_at"`
	State       string      `json:"state"`
	Reviewer    string      `json:"reviewer,omitempty"`
	Runner      string      `json:"runner,omitempty"`
	Client      string      `json:"client,omitempty"`
	Profile     string      `json:"profile,omitempty"`
	Tool        string      `json:"tool,omitempty"`
	Resource    string      `json:"resource,omitempty"`
	OperationID string      `json:"operation_id,omitempty"`
	ToolContext ToolContext `json:"tool_context,omitzero"`
	issuer      string
	binding     [32]byte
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
	return &Queue{entries: make(map[string]Record), ttl: cfg.EffectiveTTL(), limit: 1024, now: time.Now}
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

// ReviewAs receives an issuer only from the authenticated control handler.
// The pilot has one issuer. An unverified or differently scoped reviewer
// cannot decide a tool request, even if their subject string differs.
func (q *Queue) ReviewAs(id, issuer, reviewer string, approve bool) bool {
	q.mu.Lock()
	q.sweep()
	item, ok := q.entries[id]
	if !ok || item.State != "pending" || reviewer == "" || reviewer == item.Subject {
		q.mu.Unlock()
		return false
	}
	if item.Action == ToolAction && (issuer == "" || issuer != item.issuer || !strings.HasPrefix(reviewer, "oidc:") || reviewer == "oidc:") {
		q.mu.Unlock()
		return false
	}
	item.Reviewer = reviewer
	item.State = "denied"
	if approve {
		item.State = "approved"
	}
	q.entries[id] = item
	q.mu.Unlock()
	log := slog.Default()
	approvalID := item.ID
	if item.Action == ToolAction {
		// The tool ID authorizes retries. Only its independent audit reference
		// and the operation shared with the receipt may enter the log.
		approvalID = item.AuditID
		log = log.With("operation_id", item.OperationID)
	}
	log.Info("human approval reviewed", "approval_id", approvalID, "reviewer", reviewer, "decision", item.State, "action", item.Action)
	return true
}

// Require binds the authorization to the authenticated principal, operation,
// exact payload and caller-supplied context (e.g. session incarnation).
func (q *Queue) Require(w http.ResponseWriter, r *http.Request, req Request, body []byte, contextKey string) bool {
	if q == nil || req.Action == ToolAction || req.Subject == "" || len(req.Subject) > 512 || len(req.SessionID) > 512 || len(req.Model) > 256 || len(req.Target) > 256 || len(r.URL.Path) > 1024 || len(r.Header.Values(Header)) > 1 {
		http.Error(w, "approval unavailable", http.StatusForbidden)
		return false
	}
	sum := sha256.Sum256(body)
	item := Record{Request: req, Method: r.Method, Path: r.URL.Path, BodySHA256: hex.EncodeToString(sum[:])}
	data, _ := json.Marshal([]any{item, r.URL.RawQuery, contextKey})
	item.binding = sha256.Sum256(data)
	id := r.Header.Get(Header)
	if id != "" {
		if !q.consume(id, item.Action, item.binding, true) {
			http.Error(w, "approval invalid, pending, denied or expired", http.StatusForbidden)
			return false
		}
		slog.Info("human approval consumed", "approval_id", id, "action", item.Action, "subject", item.Subject)
		return true
	}
	item, err := q.open(item, time.Time{})
	if err != nil {
		http.Error(w, "approval queue full", http.StatusTooManyRequests)
		return false
	}
	slog.Info("human approval requested", "approval_id", item.ID, "action", item.Action, "subject", item.Subject)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "approval_required", "approval_id": item.ID})
	return false
}

const ToolAction = "tool.execute"

var ErrFull = errors.New("approval queue full")

// ToolContext shows the bounded root-to-worker path and policy versions.
type ToolContext struct {
	A2AAgent         string `json:"a2a_agent,omitempty"`
	A2APolicySHA256  string `json:"a2a_policy_sha256,omitempty"`
	MCPServer        string `json:"mcp_server,omitempty"`
	MCPRevision      uint64 `json:"mcp_revision,omitzero"`
	NodePath         string `json:"node_path"`
	LocalRevision    uint64 `json:"local_revision"`
	ExternalRevision string `json:"external_revision,omitempty"`
}

// ToolReview contains only authenticated identities, opaque references and
// fixed catalog labels. The raw operation and its private binding stay local.
type ToolReview struct {
	Context                                                                       ToolContext
	Issuer, Subject, Runner, Client, Profile, Tool, Target, Resource, OperationID string
}

func (q *Queue) OpenTool(v ToolReview, binding [32]byte, until time.Time) (string, error) {
	if q == nil || v.Issuer == "" || v.Subject == "" || v.Runner == "" || v.Client == "" || v.OperationID == "" || until.IsZero() {
		return "", errors.New("tool review unavailable")
	}
	item, err := q.open(Record{Request: Request{Action: ToolAction, Subject: "oidc:" + v.Subject, Target: v.Target}, issuer: v.Issuer,
		Runner: v.Runner, Client: v.Client, Profile: v.Profile, Tool: v.Tool, Resource: v.Resource, OperationID: v.OperationID, ToolContext: v.Context, binding: binding}, until)
	return item.ID, err
}

func (q *Queue) open(item Record, until time.Time) (Record, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	if len(q.entries) >= q.limit {
		return Record{}, ErrFull
	}
	now := q.now().UTC()
	item.Expires = now.Add(q.ttl)
	if !until.IsZero() && until.Before(item.Expires) {
		item.Expires = until
	}
	if !now.Before(item.Expires) {
		return Record{}, errors.New("review expired")
	}
	item.ID = rand.Text()
	if item.Action == ToolAction {
		item.AuditID = "audit_" + rand.Text()
	}
	item.State = "pending"
	q.entries[item.ID] = item
	return item, nil
}

// Check before persisting an intent, then consume at the final live reservation.
func (q *Queue) ToolApproved(id string, binding [32]byte) bool {
	return q.consume(id, ToolAction, binding, false)
}
func (q *Queue) ConsumeTool(id string, binding [32]byte) bool {
	return q.consume(id, ToolAction, binding, true)
}

// CancelTool frees capacity when supersession or revocation retires a turn.
func (q *Queue) CancelTool(id string, binding [32]byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if v, ok := q.entries[id]; ok && v.Action == ToolAction && v.binding == binding {
		delete(q.entries, id)
	}
}

func (q *Queue) consume(id, action string, binding [32]byte, remove bool) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	v, ok := q.entries[id]
	if !ok || v.Action != action || v.State != "approved" || v.binding != binding || !q.now().Before(v.Expires) {
		return false
	}
	if remove {
		delete(q.entries, id)
	}
	return true
}
