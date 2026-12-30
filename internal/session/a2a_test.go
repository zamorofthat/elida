package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/mcpcatalog"
)

func catalogActor(expiry time.Time) AgentInitiator {
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: expiry.UTC().Format(time.RFC3339Nano)}
	return AgentInitiator{Issuer: "issuer", Subject: "operator", Runner: localRunner.Runner, Client: "dev", Profile: "reader", A2ACatalog: route}
}

func TestA2AAgentRegistration(t *testing.T) {
	_, off, now := newTestRuns(t)
	actor := catalogActor(now.Add(time.Minute))
	if _, err := off.Start(actor, now.Add(time.Hour)); !errors.Is(err, ErrToolDenied) {
		t.Fatal("started without tool authorization", err)
	}
	m, r, _, _, now := setupRead(t)
	_, reg := managedReader(t, m)
	for _, alter := range []func(*AgentInitiator){
		func(a *AgentInitiator) { a.Profile = "review" },
		func(a *AgentInitiator) { a.MCPCatalog = reg },
		func(a *AgentInitiator) { a.A2ACatalog.PolicySHA256 = "" },
		func(a *AgentInitiator) { a.A2ACatalog.ExpiresAt = now.UTC().Format(time.RFC3339Nano) },
	} {
		bad := actor
		alter(&bad)
		if _, err := r.Start(bad, now.Add(time.Hour)); !errors.Is(err, ErrToolDenied) {
			t.Fatal("accepted invalid authority", bad, err)
		}
	}
}

func a2aReader(t *testing.T, m *Manager, expiry time.Time) (NodeView, ToolTurnRequest) {
	t.Helper()
	r := m.agentRuns
	actor := catalogActor(expiry)
	ticket, err := r.Start(actor, r.now().Add(time.Hour))
	if err != nil || !ticket.ExpiresAt.Equal(expiry) || !ticket.Deadline.Equal(expiry) {
		t.Fatal("ticket not capped by policy", ticket.Deadline, ticket.ExpiresAt, err)
	}
	raw := ticket.JobID + ".stock"
	workerChat(t, m, raw, "dev", workerTerms(), "enforce")
	n := attachWorker(t, m, RegisterRequest{JobID: ticket.JobID, SessionID: raw, Ticket: ticket.Ticket})
	req := catalogTurn(n, mcpcatalog.Binding{})
	req.A2A = actor.A2ACatalog
	return n, req
}

func TestA2APolicyDenial(t *testing.T) {
	m, r, _, local, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	managed, reg := managedReader(t, m)
	q := proposeCatalogRead(t, m, root, "stock", req)
	plain := proposeRead(t, m, local, "root")
	mcp := proposeReadOnRoute(t, m, managed, "catalog", reg.NewBinding())
	var events []AgentEvent
	r.SetEventSink(func(batch []AgentEvent) error {
		events = append(events, batch...)
		return nil
	})
	deny := func(context.Context, ToolFacts) (ToolGate, error) { return ToolGate{Denied: true}, nil }
	wrong := q
	wrong.CallID = "different"
	for _, proposal := range []ToolBinding{wrong, plain, mcp} {
		if _, err := r.ReserveTool(t.Context(), localRunner, proposal, "catalog.read", deny); !errors.Is(err, ErrToolDenied) {
			t.Fatal("unexpected decision", err)
		}
		if _, ok := r.ToolState(localRunner, proposal.OperationID); ok {
			t.Fatal("bound an invalid or non-A2A denial")
		}
	}
	if _, err := r.ReserveTool(t.Context(), localRunner, q, "catalog.read", func(context.Context, ToolFacts) (ToolGate, error) {
		return ToolGate{}, ErrToolUnavailable
	}); !errors.Is(err, ErrToolUnavailable) || len(events) != 0 {
		t.Fatal("reported a refusal without a policy decision", err)
	}
	if _, err := r.ReserveTool(t.Context(), localRunner, q, "catalog.read", deny); !errors.Is(err, ErrToolDenied) {
		t.Fatal("policy refusal", err)
	}
	if _, err := r.reserveRead(t.Context(), localRunner, q); !errors.Is(err, ErrToolConflict) {
		t.Fatal("replayed a denied proposal", err)
	}
	checkA2ABudget(t, r, root, 0)
	if len(events) != 1 || events[0].OperationID != q.OperationID || events[0].NodeID != q.NodeID ||
		events[0].A2APolicySHA256 != q.A2A.PolicySHA256 || events[0].Kind != "read_denied" || events[0].Reason != "a2a_policy_denied" {
		t.Fatal("missing or duplicate policy refusal")
	}
}

func TestA2APolicyDenialDuringReview(t *testing.T) {
	m, r, _, _, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	q := proposeCatalogRead(t, m, root, "stock", req)
	var canceled bool
	gate := ToolGate{Required: true, Open: func() (string, error) { return "review", nil },
		Approved: func(bool) bool { t.Fatal("used revoked approval"); return false },
		Cancel:   func(id string) { canceled = id == "review" },
	}
	evaluate := func(context.Context, ToolFacts) (ToolGate, error) { return gate, nil }
	var pending *ReviewRequired
	if _, err := r.ReserveTool(t.Context(), localRunner, q, "catalog.read", evaluate); !errors.As(err, &pending) {
		t.Fatal("expected review", err)
	}
	var attempted bool
	r.SetEventSink(func(batch []AgentEvent) error {
		attempted = len(batch) == 1 && batch[0].Kind == "read_denied" && batch[0].OperationID == q.OperationID
		return errors.New("offline")
	})
	gate = ToolGate{Denied: true}
	if _, err := r.ReserveTool(t.Context(), localRunner, q, "catalog.read", evaluate); !errors.Is(err, ErrToolDenied) || !canceled || !attempted {
		t.Fatal("missing cancellation or refusal write", err)
	}
	if err := r.RecordRead(localRunner, q.OperationID, ToolResult{Outcome: "succeeded"}); !errors.Is(err, ErrToolConflict) {
		t.Fatal("accepted a receipt without a grant", err)
	}
	if state, ok := r.ToolState(localRunner, q.OperationID); !ok || state.Outcome != "denied" {
		t.Fatal("review left pending after explicit refusal")
	}
	checkA2ABudget(t, r, root, 0)
}

func TestA2ABoundRead(t *testing.T) {
	m, r, _, local, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(30*time.Second))
	_, reg := managedReader(t, m)
	wrong := req.A2A
	wrong.PolicySHA256 = strings.Repeat("b", 64)
	for _, alter := range []func(*ToolTurnRequest){
		func(q *ToolTurnRequest) { q.A2A = a2a.CatalogRoute{} },
		func(q *ToolTurnRequest) { q.A2A = wrong },
		func(q *ToolTurnRequest) { q.A2A.AgentID = "other" },
		func(q *ToolTurnRequest) { q.A2A.ExpiresAt = now.Add(time.Hour).UTC().Format(time.RFC3339Nano) },
		func(q *ToolTurnRequest) { q.JobID = local.JobID; q.NodeID = local.NodeID },
		func(q *ToolTurnRequest) { q.MCP = reg.NewBinding() },
	} {
		bad := req
		alter(&bad)
		if _, err := r.ReserveToolTurn(t.Context(), localRunner, bad); !errors.Is(err, ErrToolDenied) {
			t.Fatal("accepted different route", bad, err)
		}
	}
	if _, err := r.ReserveToolTurn(t.Context(), RunnerPrincipal{Runner: "other"}, req); !errors.Is(err, ErrToolDenied) {
		t.Fatal("cross-runner request", err)
	}
	q := proposeCatalogRead(t, m, root, "stock", req)
	for _, route := range []a2a.CatalogRoute{{}, wrong} {
		bad := q
		bad.A2A = route
		if _, err := r.reserveRead(t.Context(), localRunner, bad); !errors.Is(err, ErrToolDenied) {
			t.Fatal("substituted another destination", err)
		}
	}
	if _, err := r.ReserveTool(t.Context(), localRunner, q, "draft.create", nil); !errors.Is(err, ErrToolDenied) {
		t.Fatal("authorized a draft", err)
	}
	s, _ := m.store.Get(NamedSessionID("dev", root.JobID+".stock", ""))
	if exposed, ok := m.CatalogExposure(s, "dev", "local"); !ok || exposed {
		t.Fatal("premature exposure")
	}
	var events []AgentEvent
	r.SetEventSink(func(b []AgentEvent) error { events = append(events, b...); return nil })
	if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reserveRead(t.Context(), localRunner, q); !errors.Is(err, ErrToolConflict) {
		t.Fatal("replayed read", err)
	}
	if exposed, ok := m.CatalogExposure(s, "dev", "local"); !ok || !exposed {
		t.Fatal("missing exposure")
	}
	if err := r.RecordRead(localRunner, q.OperationID, ToolResult{Outcome: "succeeded", DeliveryWithheld: true}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || !events[2].DeliveryWithheld {
		t.Fatal("missing A2A receipt", events)
	}
	for _, e := range events {
		if e.A2AAgent != req.A2A.AgentID || e.A2APolicySHA256 != req.A2A.PolicySHA256 || e.OperationID != q.OperationID || e.MCPServer != "" {
			t.Fatal("incorrect route evidence", e)
		}
	}
}

func TestA2ALiveAuthority(t *testing.T) {
	for _, mode := range []string{"expiry", "kill", "short-grant"} {
		t.Run(mode, func(t *testing.T) {
			m, r, _, _, now := setupRead(t)
			expiry := now.Add(time.Second)
			root, req := a2aReader(t, m, expiry)
			q := proposeCatalogRead(t, m, root, "stock", req)
			called := false
			until, err := r.ReserveTool(t.Context(), localRunner, q, "catalog.read", func(_ context.Context, f ToolFacts) (ToolGate, error) {
				called = true
				if f.Turn.A2A != req.A2A || f.Initiator.A2ACatalog != req.A2A {
					t.Fatal("lost reviewed pin")
				}
				switch mode {
				case "expiry":
					*now = expiry
				case "kill":
					if !m.Kill(NamedSessionID("dev", root.JobID+".stock", "")) {
						t.Fatal("kill")
					}
				}
				return ToolGate{}, nil
			})
			if !called {
				t.Fatal("did not reach policy")
			}
			if mode == "short-grant" {
				if err != nil || !until.Equal(expiry) {
					t.Fatal("grant exceeded policy", until, err)
				}
			} else if !errors.Is(err, ErrToolDenied) {
				t.Fatal("stale authorization", err)
			}
		})
	}
}
