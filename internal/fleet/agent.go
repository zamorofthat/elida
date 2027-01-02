package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"
)

type agent struct {
	id, token, endpoint string
	interval, maxStale  time.Duration
	client              *http.Client

	mu      sync.RWMutex
	current policy
	expires time.Time
}

// Run polls immediately, then periodically until ctx is canceled. Start
// once in a goroutine. Managers and disabled fleets return immediately.
func (f *Fleet) Run(ctx context.Context) {
	a := f.agent
	if a == nil {
		return
	}
	defer a.invalidate()
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()

	healthy := true
	for ctx.Err() == nil {
		ok := a.poll(ctx)
		if ok != healthy && ctx.Err() == nil {
			// Avoid logging URLs, tokens or response bodies.
			if ok {
				slog.Info("fleet sync recovered", "id", a.id)
			} else {
				slog.Warn("fleet sync failed", "id", a.id)
			}
			healthy = ok
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Allow reports whether the fleet permits inference. An agent starts
// closed. A nonempty model list requires an exact match, including when
// the request omits a model. An empty list leaves selection to local policy.
func (f *Fleet) Allow(model string) bool {
	p, ok := f.activePolicy()
	return ok && (len(p.AllowedModels) == 0 || slices.Contains(p.AllowedModels, model))
}

// Active permits a discovery lookup. Each returned model still needs Allow.
func (f *Fleet) Active() bool {
	_, ok := f.activePolicy()
	return ok
}

func (f *Fleet) activePolicy() (policy, bool) {
	a := f.agent
	if a == nil {
		return policy{}, true
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	p := a.current // immutable after publication
	return p, p.Suspended != nil && !*p.Suspended && time.Now().Before(a.expires)
}

func (a *agent) invalidate() {
	a.mu.Lock()
	a.expires = time.Time{}
	a.mu.Unlock()
}

func (a *agent) poll(ctx context.Context) bool {
	a.mu.RLock()
	rev := a.current.Revision
	a.mu.RUnlock()
	body, _ := json.Marshal(heartbeat{ID: a.id, AppliedRevision: &rev})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.token)
	expires := time.Now().Add(a.maxStale)
	resp, err := a.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	// Transient failures never extend an existing policy's lifetime. An
	// explicit rejection or invalid response closes admission immediately.
	if resp.StatusCode >= 500 {
		return false
	}
	var p policy
	if resp.StatusCode != http.StatusOK || !decode(resp.Body, maxMessage, &p) || !p.valid() || p.ID != a.id {
		a.invalidate()
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.current
	if !time.Now().Before(expires) || p.Revision < old.Revision || (p.Revision == old.Revision &&
		(*p.Suspended != *old.Suspended || !slices.Equal(p.AllowedModels, old.AllowedModels))) {
		a.expires = time.Time{}
		return false
	}
	a.current, a.expires = p, expires
	return true
}
