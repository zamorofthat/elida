package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"elida/internal/approval"
	"elida/internal/fleet"
	"elida/internal/identity"
)

type tokenVerifier interface {
	Verify(context.Context, string) (identity.Principal, error)
}

type access struct {
	agentRuns *agentRegistration
	oidc      tokenVerifier
	approvals *approval.Queue
	rules     approval.Config
	fleet     *fleet.Fleet
}

func WithOIDC(verifier tokenVerifier) Option {
	return func(h *Handler) { h.authEnabled = true; h.oidc = verifier }
}
func WithApprovals(cfg approval.Config, q *approval.Queue) Option {
	return func(h *Handler) { h.authEnabled = true; h.rules = cfg; h.approvals = q }
}
func WithFleetManager(f *fleet.Fleet) Option {
	return func(h *Handler) { h.authEnabled = true; h.fleet = f }
}

type principalKey struct{}

func principal(r *http.Request) identity.Principal {
	p, _ := r.Context().Value(principalKey{}).(identity.Principal)
	return p
}

func (h *Handler) authenticate(r *http.Request) (identity.Principal, error) {
	auth, key := r.Header.Values("Authorization"), r.Header.Values("X-API-Key")
	if len(auth)+len(key) != 1 {
		return identity.Principal{}, identity.ErrInvalidToken
	}
	if h.apiKey != "" && h.checkAuth(r) {
		return identity.Principal{Subject: "control:api-key", Role: "admin"}, nil
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if h.oidc == nil || !ok || raw == "" {
		return identity.Principal{}, identity.ErrInvalidToken
	}
	p, err := h.oidc.Verify(r.Context(), raw)
	if err != nil {
		return identity.Principal{}, err
	}
	if p.Subject == "" || !p.ExpiresAt.After(time.Now()) {
		return identity.Principal{}, identity.ErrInvalidToken
	}
	p.Subject = "oidc:" + p.Subject
	return p, nil
}

// Match the same route pattern as ServeMux. New endpoints grant no privileges
// to restricted roles until explicitly listed here.
func permitted(role, method, pattern, path string) bool {
	if pattern == "/control/agent-runs/{id}" {
		return method == http.MethodGet && (role == "operator" || role == "admin")
	}
	if pattern == "/control/agent-runs" {
		return role == "operator" && method == http.MethodPost
	}
	if pattern == "/control/approvals" || pattern == "/control/approvals/{id}/{decision}" || path == "/control/approvals" {
		return role == "approver"
	}
	if role == "admin" {
		return true
	}
	if role != "viewer" && role != "operator" {
		return false
	}
	if method == http.MethodGet {
		switch pattern {
		case "/control/stats", "/control/decision", "/control/history/stats", "/control/events/stats", "/control/flagged/stats":
			return true
		case "/control/sessions", "/control/sessions/events":
			return role == "operator"
		}
	}
	if role != "operator" {
		return false
	}
	if method == http.MethodDelete {
		return pattern == "/control/sessions/{id}"
	}
	if method == http.MethodPost && pattern == "/control/sessions/{id}/{action}" {
		switch path[strings.LastIndexByte(path, '/')+1:] {
		case "kill", "terminate", "resume", "unpin":
			return true
		}
	}
	return false
}

func (h *Handler) serveAuthorized(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r)
	if errors.Is(err, identity.ErrNoRole) {
		http.Error(w, "no mapped role", http.StatusForbidden)
		return
	}
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ELIDA Control API"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "Valid control credential required."})
		return
	}
	_, pattern := h.mux.Handler(r)
	if !permitted(p.Role, r.Method, pattern, r.URL.Path) {
		http.Error(w, "insufficient permissions", http.StatusForbidden)
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, p)
	if !p.ExpiresAt.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, p.ExpiresAt)
		defer cancel()
	}
	if r.Method != http.MethodGet && h.oidc != nil {
		slog.Info("control operation authorized", "subject", p.Subject, "role", p.Role, "method", r.Method, "route", pattern)
	}
	h.mux.ServeHTTP(w, r.WithContext(ctx))
}

func (h *Handler) handleApprovals(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := principal(r)
	if p.Role != "approver" || h.approvals == nil {
		http.Error(w, "reviewer required", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	if r.Method == http.MethodGet && id == "" {
		writeJSON(w, 200, h.approvals.List())
		return
	}
	decision := r.PathValue("decision")
	if r.Method != http.MethodPost || (decision != "approve" && decision != "deny") {
		http.Error(w, "expected approve or deny", http.StatusMethodNotAllowed)
		return
	}
	var issuer string
	if h.agentRuns != nil && h.oidc != nil {
		issuer = h.agentRuns.issuer
	}
	if !h.approvals.ReviewAs(id, issuer, p.Subject, decision == "approve") {
		http.Error(w, "approval unavailable", http.StatusConflict)
		return
	}
	writeJSON(w, 200, map[string]string{"id": id, "decision": decision})
}

// Both settings write routes and their reset methods use the same gate.
func (h *Handler) guardWrites(action string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.rules.Requires(action) && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			req := approval.Request{Action: action, Subject: principal(r).Subject}
			if action == "fleet.write" {
				var target struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(body, &target) != nil || target.ID == "" {
					http.Error(w, "invalid agent", http.StatusBadRequest)
					return
				}
				req.Target = target.ID
			}
			if !h.approvals.Require(w, r, req, body, "") {
				return
			}
		}
		next(w, r)
	}
}
