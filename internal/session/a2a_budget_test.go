package session

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func checkA2ABudget(t *testing.T, r *AgentRuns, root NodeView, used int) {
	t.Helper()
	view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
	if !ok || view.A2ABudget == nil || view.A2ABudget.Limit != 16 || view.A2ABudget.Used != used {
		t.Fatalf("expected %d A2A reservations, got %+v", used, view.A2ABudget)
	}
	view.A2ABudget.Used = 999
}

func TestA2ABudgetSharedByBranches(t *testing.T) {
	m, r, _, local, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	checkA2ABudget(t, r, root, 0)
	left := attachWorker(t, m, childRequest(t, m, root, "left", "reader"))
	leaf := attachWorker(t, m, childRequest(t, m, left, "leaf", "reader"))
	right := attachWorker(t, m, childRequest(t, m, root, "right", "reader"))
	prepare := func(node NodeView, suffix string) ToolBinding {
		t.Helper()
		turn := req
		turn.NodeID = node.NodeID
		return proposeCatalogRead(t, m, node, suffix, turn)
	}
	for i := 0; i < 15; i++ {
		q := prepare(left, "left")
		if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := r.RecordRead(localRunner, q.OperationID, ToolResult{Outcome: "failed"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	checkA2ABudget(t, r, root, 15)
	a, b, stale := prepare(leaf, "leaf"), prepare(right, "right"), prepare(root, "stock")
	var grants, denials atomic.Int32
	ready, release := make(chan struct{}, 2), make(chan struct{})
	r.SetEventSink(func(events []AgentEvent) error {
		for _, e := range events {
			switch e.Kind {
			case "read_intent":
				ready <- struct{}{}
				<-release
			case "read_authorized":
				grants.Add(1)
			case "read_denied":
				if e.Reason == "a2a_budget_exhausted" && e.JobID == root.JobID {
					denials.Add(1)
				}
			}
		}
		return nil
	})
	done := make(chan error, 2)
	for _, q := range []ToolBinding{a, b} {
		go func() { _, err := r.reserveRead(t.Context(), localRunner, q); done <- err }()
	}
	for range 2 {
		select {
		case <-ready:
		case err := <-done:
			close(release)
			t.Fatal("unexpected preflight result", err)
		}
	}
	close(release)
	first, second := <-done, <-done
	if first == nil {
		first, second = second, first
	}
	if !errors.Is(first, ErrToolDenied) || second != nil || grants.Load() != 1 || denials.Load() != 1 {
		t.Fatal("concurrent grants exceeded remaining slot", first, second, grants.Load(), denials.Load())
	}
	if _, err := r.ReserveTool(t.Context(), localRunner, stale, "catalog.read", func(context.Context, ToolFacts) (ToolGate, error) {
		t.Fatal("consulted external policy after exhaustion")
		return ToolGate{}, nil
	}); !errors.Is(err, ErrToolDenied) {
		t.Fatal("stale proposal", err)
	}
	if result, ok := r.ToolState(localRunner, stale.OperationID); !ok || result.Outcome != "denied" || denials.Load() != 2 {
		t.Fatal("missing stale budget denial")
	}
	if _, err := r.ReserveToolTurn(t.Context(), localRunner, req); !errors.Is(err, ErrToolDenied) {
		t.Fatal("new turn after exhaustion", err)
	}
	if !m.Kill(NamedSessionID("dev", root.JobID+".left", "")) {
		t.Fatal("kill")
	}
	checkA2ABudget(t, r, root, 16)
	r.SetEventSink(func([]AgentEvent) error { return nil })
	other, _ := authorizedTask(t, m)
	checkA2ABudget(t, r, other, 1)
	if _, err := r.reserveRead(t.Context(), localRunner, proposeRead(t, m, local, "root")); err != nil {
		t.Fatal("local tool affected", err)
	}
	if view, ok := r.Inspect(local.JobID, "issuer", "operator", true); !ok || view.A2ABudget != nil {
		t.Fatal("local job has A2A budget")
	}
}

func TestA2ABudgetRetiresPendingApproval(t *testing.T) {
	m, r, _, _, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	child := attachWorker(t, m, childRequest(t, m, root, "child", "reader"))
	proposal := proposeCatalogRead(t, m, root, "stock", req)
	var consumed, canceled bool
	gate := ToolGate{Required: true, Open: func() (string, error) { return "review", nil },
		Approved: func(consume bool) bool { consumed = consume; return true },
		Cancel:   func(id string) { canceled = id == "review" },
	}
	evaluate := func(context.Context, ToolFacts) (ToolGate, error) { return gate, nil }
	var pending *ReviewRequired
	if _, err := r.ReserveTool(t.Context(), localRunner, proposal, "catalog.read", evaluate); !errors.As(err, &pending) {
		t.Fatal("expected review", err)
	}
	checkA2ABudget(t, r, root, 0)
	req.NodeID = child.NodeID
	for range maxA2AReservations {
		q := proposeCatalogRead(t, m, child, "child", req)
		if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
			t.Fatal(err)
		}
	}
	gate.ID = pending.ID
	if _, err := r.ReserveTool(t.Context(), localRunner, proposal, "catalog.read", evaluate); !errors.Is(err, ErrToolDenied) || !canceled || consumed {
		t.Fatal("exhausted approval", err, canceled, consumed)
	}
	if result, ok := r.ToolState(localRunner, proposal.OperationID); !ok || result.Outcome != "denied" {
		t.Fatal("review still pending")
	}
}

func TestA2ABudgetReservationBoundary(t *testing.T) {
	for _, failure := range []string{"read_intent", "read_authorized"} {
		t.Run(failure, func(t *testing.T) {
			m, r, _, _, now := setupRead(t)
			root, req := a2aReader(t, m, now.Add(time.Minute))
			q := proposeCatalogRead(t, m, root, "stock", req)
			r.SetEventSink(func(batch []AgentEvent) error {
				if batch[0].Kind == failure {
					return errors.New("offline")
				}
				return nil
			})
			if _, err := r.reserveRead(t.Context(), localRunner, q); !errors.Is(err, ErrToolUnavailable) {
				t.Fatal("missing evidence allowed", err)
			}
			used := 0
			if failure == "read_authorized" {
				used = 1
			}
			checkA2ABudget(t, r, root, used)
		})
	}
}
