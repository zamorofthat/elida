package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/config"
	"elida/internal/identity"
	"elida/internal/mcpcatalog"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/toolauth"
)

type jobLogin struct{ fakeLogin }

func (v jobLogin) Verify(ctx context.Context, token string) (identity.Principal, error) {
	if token == "expired" {
		return identity.Principal{Role: "operator", Subject: "person-operator", ExpiresAt: time.Now().Add(-time.Hour)}, nil
	}
	if token == "unassigned" {
		return identity.Principal{Role: "operator", Subject: "someone", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return v.fakeLogin.Verify(ctx, token)
}

func TestAgentRunIdentity(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	runners := []config.AgentRunner{{Name: "local", Client: "dev", Operators: []string{"person-operator"}, Profiles: []string{"supervisor"}}}
	h := New(store, m, WithAuth("admin-key"), WithOIDC(jobLogin{}), WithAgentRuns(runs, "https://issuer.example", runners))
	defer h.StopStreams()
	const body = `{"runner":"local","profile":"supervisor"}`
	for _, token := range []string{"", "viewer", "approver", "admin", "admin-key", "runner-key", "unassigned", "expired"} {
		w := opRequest(h, token, "POST", "agent-runs", body, "")
		if w.Code != 401 && w.Code != 403 {
			t.Errorf("accepted %q: %d", token, w.Code)
		}
	}
	for _, bad := range []string{
		`{"runner":"local","profile":"supervisor","subject":"ops"}`,
		`{"runner":"local","runner":"local","profile":"supervisor"}`,
		body + body, strings.Repeat(" ", 4096) + body,
		strings.Replace(body, "local", "other", 1), strings.Replace(body, "supervisor", "owner", 1),
	} {
		if w := opRequest(h, "operator", "POST", "agent-runs", bad, ""); w.Code != 400 && w.Code != 403 {
			t.Errorf("bad body returned %d", w.Code)
		}
	}
	w := opRequest(h, "operator", "POST", "agent-runs", body, "")
	var grant session.AgentTicket
	if w.Code != 201 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &grant) != nil || grant.JobID == "" || grant.Ticket == "" || time.Until(grant.Deadline) <= 0 || time.Until(grant.Deadline) > time.Minute {
		t.Fatalf("invalid ticket response, status %d", w.Code)
	}
	for url, method := range map[string]string{"/v1/nodes": "POST", "/v1/jobs/" + grant.JobID + "/root": "GET"} {
		r := httptest.NewRequest(method, url, nil)
		r.Header.Set("Authorization", "Bearer runner-key")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if _, pattern := h.mux.Handler(r); pattern != "/{path...}" || rec.Code == 201 || strings.Contains(rec.Body.String(), grant.Ticket) {
			t.Fatal("runner API on control listener")
		}
	}
}

func TestAgentRunVisibility(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Hour)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	runners := []config.AgentRunner{{Name: "local", Client: "dev", Operators: []string{"person-operator", "someone"}, Profiles: []string{"supervisor"}}}
	h := New(store, m, WithAuth("admin-key"), WithOIDC(jobLogin{}), WithAgentRuns(runs, "issuer", runners))
	defer h.StopStreams()
	start := opRequest(h, "operator", "POST", "agent-runs", `{"runner":"local","profile":"supervisor"}`, "")
	var grant session.AgentTicket
	if start.Code != 201 || json.Unmarshal(start.Body.Bytes(), &grant) != nil {
		t.Fatal("start", start.Code)
	}
	path := "agent-runs/" + grant.JobID
	raw := grant.JobID + ".sensitive"
	s, err := m.AcquireWithClient(session.NamedSessionID("dev", raw, ""), "test", "", "dev")
	if err != nil {
		t.Fatal(err)
	}
	s.TouchAndRecord(1, "test")
	s.BeginAgentChat()(true)
	root, err := runs.RegisterNode(t.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{
		JobID: grant.JobID, Ticket: grant.Ticket, SessionID: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"unassigned", "viewer", "approver", "admin-key", "expired", ""} {
		w := opRequest(h, token, "GET", path, "", "")
		missing := opRequest(h, token, "GET", "agent-runs/missing", "", "")
		if w.Code < 400 || w.Code != missing.Code || w.Body.String() != missing.Body.String() {
			t.Errorf("job existence leaked to %q, %d/%d", token, w.Code, missing.Code)
		}
	}
	for _, token := range []string{"operator", "admin"} {
		w := opRequest(h, token, "GET", path, "", "")
		body := w.Body.String()
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(body, string(root.NodeID)) || !strings.Contains(body, "supervisor") {
			t.Errorf("no tree for %s: %d", token, w.Code)
		}
		for _, sensitive := range []string{grant.Ticket, raw, "session_id", "agreement", "arguments", "person-operator", "sensitive"} {
			if strings.Contains(body, sensitive) {
				t.Fatal("private details in tree")
			}
		}
		if opRequest(h, token, "POST", path, "", "").Code != 403 {
			t.Fatal("accepted write")
		}
	}
	if !m.Kill(s.ID) {
		t.Fatal("kill root")
	}
	closed := opRequest(h, "operator", "GET", path, "", "")
	var tree session.RunView
	if closed.Code != 200 || json.Unmarshal(closed.Body.Bytes(), &tree) != nil || len(tree.Nodes) != 1 || tree.Nodes[0].Lifecycle != "closed" {
		t.Fatal("missing closed node")
	}
	if permissions := tree.Nodes[0].Permissions; permissions == nil || len(permissions) != 0 {
		t.Fatal("closed node must return an empty permissions array")
	}
	otherIssuer := New(store, m, WithOIDC(jobLogin{}), WithAgentRuns(runs, "other", runners))
	defer otherIssuer.StopStreams()
	if w := opRequest(otherIssuer, "operator", "GET", path, "", ""); w.Code != 404 {
		t.Fatal("issuer mismatch", w.Code)
	}
}

func catalogControl(t *testing.T, managed config.AgentRunner) (*Handler, *session.Manager, *session.AgentRuns) {
	t.Helper()
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	runs.TrackPolicy(policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"}))
	runs.SetEventSink(func([]session.AgentEvent) error { return nil })
	if err = runs.EnableToolAuthorization(time.Minute); err != nil {
		t.Fatal(err)
	}
	h := New(store, m, WithAuth("admin-key"), WithOIDC(jobLogin{}), WithAgentRuns(runs, "https://issuer.example", []config.AgentRunner{managed}))
	t.Cleanup(h.StopStreams)
	return h, m, runs
}

func configuredCatalogTurn(t *testing.T, managed config.AgentRunner, pin string, h *Handler, m *session.Manager, runs *session.AgentRuns) (session.RunnerPrincipal, session.ToolTurnRequest) {
	t.Helper()
	for body, want := range map[string]int{
		`{"runner":"managed","profile":"reader","a2a":{}}`:         400,
		`{"runner":"managed","profile":"reader","a2a_catalog":{}}`: 400,
		`{"runner":"managed","profile":"writer"}`:                  403,
		`{"runner":"managed","profile":"reader","mcp":{}}`:         400,
		`{"runner":"managed","profile":"reader","client":"other"}`: 400,
	} {
		w := opRequest(h, "operator", "POST", "agent-runs", body, "")
		if w.Code != want {
			t.Errorf("registration got %d, want %d", w.Code, want)
		}
	}
	w := opRequest(h, "operator", "POST", "agent-runs", `{"runner":"managed","profile":"reader"}`, "")
	var ticket session.AgentTicket
	if w.Code != 201 || strings.Contains(w.Body.String(), pin) || json.Unmarshal(w.Body.Bytes(), &ticket) != nil {
		t.Fatal("expected a private ticket without registration pins")
	}
	if managed.A2ACatalog != nil {
		limit, ok := managed.A2ACatalog.Deadline()
		if !ok || strings.Contains(w.Body.String(), managed.A2ACatalog.PolicySHA256) || ticket.ExpiresAt.After(limit) || time.Until(ticket.ExpiresAt) > time.Minute {
			t.Fatal("leaked route or exceeded policy deadline")
		}
	}
	raw := ticket.JobID + ".root"
	s, err := m.AcquireWithClient(session.NamedSessionID(managed.Client, raw, ""), "model", "", managed.Client)
	if err != nil {
		t.Fatal(err)
	}
	terms := session.Terms{Model: "model", Tools: map[string]string{mcpcatalog.Tool: mcpcatalog.SchemaDigest()}}
	s.TouchAndRecord(1, terms.Model)
	m.CheckTerms(s, terms, terms, true)
	s.BeginAgentChat()(true)
	runner := session.RunnerPrincipal{Runner: managed.Name}
	node, err := m.RegisterNode(t.Context(), runner, session.RegisterRequest{JobID: ticket.JobID, Ticket: ticket.Ticket, SessionID: raw})
	if err != nil {
		t.Fatal(err)
	}
	turn := session.ToolTurnRequest{JobID: ticket.JobID, NodeID: node.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: strings.Repeat("0", 64)}
	if _, err = runs.ReserveToolTurn(t.Context(), runner, turn); err == nil {
		t.Fatal("control job silently selected local adapter")
	}
	return runner, turn
}

func TestA2ARegisteredRunner(t *testing.T) {
	route := a2a.CatalogRoute{AgentID: "stock-private", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339Nano)}
	managed := config.AgentRunner{Name: "managed", Client: "catalog", Operators: []string{"person-operator"}, Profiles: []string{"reader"}, A2ACatalog: &route, BackendsAfterCatalogRead: []string{"private"}}
	h, m, runs := catalogControl(t, managed)
	runner, turn := configuredCatalogTurn(t, managed, route.AgentID, h, m, runs)
	turn.A2A = route
	changed := turn
	changed.A2A.PolicySHA256 = strings.Repeat("b", 64)
	if _, err := runs.ReserveToolTurn(t.Context(), runner, changed); !errors.Is(err, session.ErrToolDenied) {
		t.Fatal("substituted agent", err)
	}
	if _, err := runs.ReserveToolTurn(t.Context(), runner, turn); err != nil {
		t.Fatal("lost configured A2A route", err)
	}
}

func TestA2AInspectOperationAccess(t *testing.T) {
	route := a2a.CatalogRoute{AgentID: "stock-private", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)}
	managed := config.AgentRunner{Name: "managed", Client: "catalog", Operators: []string{"person-operator"}, Profiles: []string{"reader"}, A2ACatalog: &route, BackendsAfterCatalogRead: []string{"private"}}
	h, m, runs := catalogControl(t, managed)
	runner, turn := configuredCatalogTurn(t, managed, route.AgentID, h, m, runs)
	turn.A2A = route
	body := []byte("private-input")
	turn.BodySHA256 = fmt.Sprintf("%x", sha256.Sum256(body))
	grant, err := runs.ReserveToolTurn(t.Context(), runner, turn)
	if err != nil {
		t.Fatal(err)
	}
	raw := turn.JobID + ".root"
	s, ok := m.Get(session.NamedSessionID(managed.Client, raw, ""))
	if !ok {
		t.Fatal("session")
	}
	proposal, ok := m.ClaimToolTurn(s, grant.TurnID, turn.Method, turn.Path, body)
	if !ok || proposal == nil {
		t.Fatal("claim")
	}
	terms := session.Terms{Model: "model", Tools: map[string]string{mcpcatalog.Tool: mcpcatalog.SchemaDigest()}}
	proposal.Finish(terms, "backend", "call", "catalog_read")
	op := toolauth.NewA2ARead(turn.JobID, turn.NodeID, grant.TurnID, "call", route)
	if _, err := runs.ReserveTool(t.Context(), runner, op.ToolBinding, op.Tool, nil); err != nil {
		t.Fatal(err)
	}
	u := session.A2ATaskUpdate{OperationID: op.OperationID, NodeID: turn.NodeID, Route: route, TaskID: "private-task", ContextID: "private-context", State: a2a.Submitted, Number: 1}
	if err := runs.ObserveA2ATask(runner, u); err != nil {
		t.Fatal(err)
	}
	if !m.Kill(s.ID) {
		t.Fatal("kill")
	}
	path := "agent-runs/" + turn.JobID
	for _, token := range []string{"unassigned", "viewer", "admin-key"} {
		w := opRequest(h, token, "GET", path, "", "")
		missing := opRequest(h, token, "GET", "agent-runs/missing", "", "")
		if w.Code < 400 || w.Code != missing.Code || w.Body.String() != missing.Body.String() {
			t.Fatal("operation existence leaked")
		}
	}
	for _, token := range []string{"operator", "admin"} {
		w := opRequest(h, token, "GET", path, "", "")
		var view session.RunView
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &view) != nil || len(view.A2AOperations) != 1 {
			t.Fatal("missing operation")
		}
		got := view.A2AOperations[0]
		if got.OperationRef != session.A2AOperationRef(op.OperationID) || !got.BranchClosed || got.Task == nil || got.Task.State != a2a.Submitted || got.CancelRequest != "unsupported" {
			t.Fatal("wrong remote status after kill")
		}
		for _, private := range []string{raw, string(body), "person-operator", u.TaskID, u.ContextID, op.OperationID, route.AgentID, route.PolicySHA256} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("private data in operation")
			}
		}
	}
}

func TestA2ACatalogCannotStartLocalJob(t *testing.T) {
	active := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)}
	expired := active
	expired.ExpiresAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		pin      *a2a.CatalogRoute
		backends []string
		want     int
	}{
		{&a2a.CatalogRoute{}, []string{"private"}, 403},
		{&expired, []string{"private"}, 403},
		{&active, nil, 403},
		{&active, []string{"private"}, 201},
	} {
		managed := config.AgentRunner{Name: "managed", Client: "catalog", Operators: []string{"person-operator"}, Profiles: []string{"reader"}, A2ACatalog: tc.pin, BackendsAfterCatalogRead: tc.backends}
		h, _, _ := catalogControl(t, managed)
		const body = `{"runner":"managed","profile":"reader"}`
		w := opRequest(h, "operator", "POST", "agent-runs", body, "")
		if w.Code != tc.want {
			t.Fatalf("expected %d got %d", tc.want, w.Code)
		}
		var ticket session.AgentTicket
		if w.Code == 201 && (json.Unmarshal(w.Body.Bytes(), &ticket) != nil || time.Until(ticket.ExpiresAt) > time.Minute) {
			t.Fatal("job outlived OIDC token")
		}
	}
}

func TestMCPRegisteredRunner(t *testing.T) {
	reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 2, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: strings.Repeat("a", 64), ResourceSHA256: strings.Repeat("b", 64)}
	managed := config.AgentRunner{Name: "managed", Client: "catalog", Operators: []string{"person-operator"}, Profiles: []string{"reader"}, MCPCatalog: &reg}
	h, m, runs := catalogControl(t, managed)
	runner, turn := configuredCatalogTurn(t, managed, reg.BinarySHA256, h, m, runs)
	turn.MCP = reg.NewBinding()
	stale := turn
	stale.MCP.Revision--
	if _, err := runs.ReserveToolTurn(t.Context(), runner, stale); !errors.Is(err, session.ErrToolDenied) {
		t.Fatalf("stale registration revision: got %v, want ErrToolDenied", err)
	}
	if _, err := runs.ReserveToolTurn(t.Context(), runner, turn); err != nil {
		t.Fatal("lost configured registration", err)
	}
}

func TestMCPCatalogCannotStartLocalJob(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	local := config.AgentRunner{Name: "local", Client: "dev", Operators: []string{"person-operator"}, Profiles: []string{"reader"}}
	managed := local
	managed.Name, managed.Client = "managed", "catalog"
	managed.MCPCatalog = &mcpcatalog.Registration{ServerID: mcpcatalog.ServerID}
	h := New(store, m, WithAuth("admin-key"), WithOIDC(jobLogin{}), WithAgentRuns(runs, "https://issuer.example", []config.AgentRunner{local, managed}))
	defer h.StopStreams()
	for runner, want := range map[string]int{"managed": 403, "local": 201} {
		w := opRequest(h, "operator", "POST", "agent-runs", `{"runner":"`+runner+`","profile":"reader"}`, "")
		if w.Code != want {
			t.Errorf("runner %s status %d, want %d", runner, w.Code, want)
		}
	}
}
