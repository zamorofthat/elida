package control

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"

	"elida/internal/config"
	"elida/internal/session"
)

type agentRegistration struct {
	runs    *session.AgentRuns
	issuer  string
	runners []config.AgentRunner
}

func WithAgentRuns(runs *session.AgentRuns, issuer string, runners []config.AgentRunner) Option {
	return func(h *Handler) {
		h.authEnabled = true
		h.agentRuns = &agentRegistration{runs, issuer, runners}
	}
}

func (a *agentRegistration) start(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := principal(r)
	subject, ok := strings.CutPrefix(p.Subject, "oidc:")
	if !ok || subject == "" || p.Role != "operator" || r.Method != http.MethodPost {
		http.Error(w, "operator required", http.StatusForbidden)
		return
	}
	var req struct {
		Runner  string `json:"runner"`
		Profile string `json:"profile"`
	}
	body := http.MaxBytesReader(w, r.Body, 4096)
	if r.URL.RawQuery != "" || json.UnmarshalRead(body, &req, json.RejectUnknownMembers(true)) != nil || req.Runner == "" || req.Profile == "" {
		http.Error(w, "invalid registration", http.StatusBadRequest)
		return
	}
	for _, runner := range a.runners {
		if runner.Name != req.Runner || !slices.Contains(runner.Operators, subject) || !slices.Contains(runner.Profiles, req.Profile) {
			continue
		}
		operator := session.AgentInitiator{
			Issuer: a.issuer, Subject: subject, Client: runner.Client, Runner: runner.Name, Profile: req.Profile,
		}
		if route := runner.A2ACatalog; route != nil {
			if !route.Valid() || len(runner.BackendsAfterCatalogRead) == 0 || runner.MCPCatalog != nil {
				continue
			}
			operator.A2ACatalog = *route
		}
		if runner.MCPCatalog != nil {
			if !runner.MCPCatalog.Valid() {
				continue
			}
			operator.MCPCatalog = *runner.MCPCatalog
		}
		grant, err := a.runs.Start(operator, p.ExpiresAt)
		if errors.Is(err, session.ErrAgentCapacity) {
			http.Error(w, "registration capacity reached", http.StatusTooManyRequests)
			return
		}
		if err != nil {
			http.Error(w, "registration denied", http.StatusForbidden)
			return
		}
		writeJSON(w, http.StatusCreated, grant)
		return
	}
	http.Error(w, "registration denied", http.StatusForbidden)
}

func (a *agentRegistration) inspect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := principal(r)
	subject, oidc := strings.CutPrefix(p.Subject, "oidc:")
	// Static control keys also have role admin. Only explicit OIDC roles
	// may inspect this site, even through the administrator fast path.
	if !oidc || subject == "" || p.Role != "operator" && p.Role != "admin" || r.Method != http.MethodGet {
		http.Error(w, "OIDC operator or administrator required", http.StatusForbidden)
		return
	}
	tree, ok := a.runs.Inspect(r.PathValue("id"), a.issuer, subject, p.Role == "admin")
	if !ok || r.URL.RawQuery != "" || r.Context().Err() != nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, tree)
}
