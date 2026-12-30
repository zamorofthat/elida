package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"elida/internal/policy"
)

func confirmA2AResponse(t *testing.T, r *AgentRuns, q A2ADispatch) {
	t.Helper()
	if err := r.ObserveA2ATransport(localRunner, A2ATransport{A2ADispatch: q, Observation: A2AHTTPResponse}); err != nil {
		t.Fatal(err)
	}
}

func TestA2AWatch(t *testing.T) {
	m, r, _, local, now := setupRead(t)
	root, u := authorizedTask(t, m)
	q := A2ADispatch{OperationID: u.OperationID, NodeID: u.NodeID, Route: u.Route}
	watch, stop := context.WithCancel(t.Context())
	defer stop()
	if err := r.AllowA2ADelivery(t.Context(), localRunner, q); !errors.Is(err, ErrToolDenied) {
		t.Fatal("delivery before dispatch", err)
	}
	for _, change := range []func(*A2ADispatch){
		func(q *A2ADispatch) { q.NodeID = local.NodeID },
		func(q *A2ADispatch) { q.Route.AgentID = "other" },
		func(q *A2ADispatch) { q.OperationID = "foreign" },
	} {
		bad := q
		change(&bad)
		if _, _, err := r.WatchA2A(watch, localRunner, bad); !errors.Is(err, ErrToolDenied) {
			t.Fatal("wrong binding", err)
		}
	}
	if _, _, err := r.WatchA2A(watch, RunnerPrincipal{Runner: "other"}, q); !errors.Is(err, ErrToolDenied) {
		t.Fatal("wrong runner", err)
	}
	revoked, deadline, err := r.WatchA2A(watch, localRunner, q)
	if err != nil || revoked == nil || !deadline.Equal(now.Add(2*time.Second)) {
		t.Fatal("watch", err, deadline)
	}
	if _, _, err = r.WatchA2A(watch, localRunner, q); !errors.Is(err, ErrToolConflict) {
		t.Fatal("duplicate dispatch", err)
	}
	confirmA2AResponse(t, r, q)
	if !m.Kill(NamedSessionID("dev", root.JobID+".stock", "")) {
		t.Fatal("kill")
	}
	select {
	case <-revoked:
	default:
		t.Fatal("watch still open")
	}
	if err = r.AllowA2ADelivery(t.Context(), localRunner, q); !errors.Is(err, ErrToolDenied) {
		t.Fatal("delivered after kill", err)
	}
	if err = r.ObserveA2ATask(localRunner, u); err != nil {
		t.Fatal("lost late task evidence", err)
	}
}

func TestA2ADispatchEvidence(t *testing.T) {
	for _, mode := range []string{"normal", "offline", "expired", "kill", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			m, r, _, _, now := setupRead(t)
			root, u := authorizedTask(t, m)
			q := A2ADispatch{OperationID: u.OperationID, NodeID: u.NodeID, Route: u.Route}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			checkDispatch := func(want string) {
				t.Helper()
				view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
				if !ok || len(view.A2AOperations) != 1 || view.A2AOperations[0].Dispatch != want {
					t.Fatalf("expected %s watch", want)
				}
			}
			checkDispatch("unclaimed")
			writes := 0
			r.SetEventSink(func(events []AgentEvent) error {
				for _, e := range events {
					if e.Kind != "a2a_dispatch_intent" {
						continue
					}
					writes++
					checkDispatch("claimed")
					if e.A2ABudget != (A2ABudget{Limit: 16, Used: 1}) {
						t.Fatal("missing budget snapshot")
					}
					if e.JobID != root.JobID || e.NodeID != u.NodeID || e.OperationID != u.OperationID || e.A2APolicySHA256 != u.Route.PolicySHA256 || e.Reason != "catalog.read" {
						t.Fatal("dispatch binding")
					}
					if err := r.AllowA2ADelivery(t.Context(), localRunner, q); err == nil {
						t.Fatal("delivery during audit")
					}
					if _, _, err := r.WatchA2A(ctx, localRunner, q); !errors.Is(err, ErrToolConflict) {
						t.Fatal("second watch during audit", err)
					}
					if err := r.ObserveA2ATask(localRunner, u); err == nil {
						t.Fatal("task before release")
					}
					if err := r.RecordRead(localRunner, u.OperationID, ToolResult{Outcome: "succeeded"}); err == nil {
						t.Fatal("receipt before release")
					}
					switch mode {
					case "offline":
						return errors.New("offline")
					case "expired":
						*now = now.Add(3 * time.Second)
					case "kill":
						if !m.Kill(NamedSessionID("dev", root.JobID+".stock", "")) {
							t.Fatal("kill")
						}
					case "disconnect":
						cancel()
					}
				}
				return nil
			})
			done, until, err := r.WatchA2A(ctx, localRunner, q)
			if writes != 1 {
				t.Fatalf("dispatch intent writes %d, want 1", writes)
			}
			if mode == "normal" {
				checkDispatch("released")
				confirmA2AResponse(t, r, q)
				if err != nil || done == nil || until.IsZero() || r.AllowA2ADelivery(ctx, localRunner, q) != nil {
					t.Fatal("confirmed dispatch", err)
				}
				return
			}
			checkDispatch("claimed")
			if err == nil || done != nil || !until.IsZero() {
				t.Fatal("granted after interrupted write")
			}
			if mode == "offline" && !errors.Is(err, ErrToolUnavailable) {
				t.Fatal("incorrect storage failure", err)
			}
			if _, _, err = r.WatchA2A(t.Context(), localRunner, q); err == nil || writes != 1 {
				t.Fatal("reopened consumed watch")
			}
			if err = r.AllowA2ADelivery(t.Context(), localRunner, q); err == nil {
				t.Fatal("delivery after failed release")
			}
		})
	}
}

func TestA2AWatchSubtree(t *testing.T) {
	m, r, _, _, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	left := attachWorker(t, m, childRequest(t, m, root, "left", "reader"))
	watch := func(parent NodeView, suffix string) (A2ADispatch, <-chan struct{}) {
		t.Helper()
		child := attachWorker(t, m, childRequest(t, m, parent, suffix, "reader"))
		turn := req
		turn.NodeID = child.NodeID
		q := proposeCatalogRead(t, m, child, suffix, turn)
		if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
			t.Fatal(err)
		}
		op := A2ADispatch{OperationID: q.OperationID, NodeID: q.NodeID, Route: q.A2A}
		revoked, _, err := r.WatchA2A(t.Context(), localRunner, op)
		if err != nil {
			t.Fatal(err)
		}
		return op, revoked
	}
	_, leaf := watch(left, "leaf")
	op, right := watch(root, "right")
	if !m.Kill(NamedSessionID("dev", root.JobID+".left", "")) {
		t.Fatal("parent kill")
	}
	select {
	case <-leaf:
	default:
		t.Fatal("descendant did not stop")
	}
	select {
	case <-right:
		t.Fatal("unrelated branch stopped")
	default:
	}
	confirmA2AResponse(t, r, op)
	if err := r.AllowA2ADelivery(t.Context(), localRunner, op); err != nil {
		t.Fatal("sibling lost delivery", err)
	}
}

func TestA2AWatchScope(t *testing.T) {
	for _, mode := range []string{"once", "expired", "disconnect", "task", "before-watch", "reload"} {
		t.Run(mode, func(t *testing.T) {
			m, r, engine, _, now := setupRead(t)
			_, u := authorizedTask(t, m)
			q := A2ADispatch{OperationID: u.OperationID, NodeID: u.NodeID, Route: u.Route}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "before-watch" {
				*now = now.Add(2 * time.Second)
				if _, _, err := r.WatchA2A(ctx, localRunner, q); !errors.Is(err, ErrToolDenied) {
					t.Fatal("late watch", err)
				}
				return
			}
			revoked, _, err := r.WatchA2A(ctx, localRunner, q)
			if err != nil {
				t.Fatal(err)
			}
			confirmA2AResponse(t, r, q)
			switch mode {
			case "once":
				if err = r.AllowA2ADelivery(t.Context(), localRunner, q); err != nil {
					t.Fatal(err)
				}
				if err = r.ObserveA2ATask(localRunner, u); !errors.Is(err, ErrToolConflict) {
					t.Fatal("task after direct handoff", err)
				}
			case "expired":
				*now = now.Add(2 * time.Second)
			case "disconnect":
				cancel()
			case "task":
				if err = r.ObserveA2ATask(localRunner, u); err != nil {
					t.Fatal(err)
				}
			case "reload":
				engine.ReloadConfig(policy.Config{Enabled: true, Mode: "audit"})
				select {
				case <-revoked:
				default:
					t.Fatal("policy reload left watch open")
				}
			}
			if err = r.AllowA2ADelivery(t.Context(), localRunner, q); err == nil {
				t.Fatal("unexpected worker delivery")
			}
		})
	}
}
