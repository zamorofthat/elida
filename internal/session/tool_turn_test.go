package session

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/policy"
)

func setupRead(t *testing.T) (*Manager, *AgentRuns, *policy.Engine, NodeView, *time.Time) {
	t.Helper()
	m, r, now := newTestRuns(t)
	engine := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true}})
	r.TrackPolicy(engine)
	r.SetEventSink(func([]AgentEvent) error { return nil })
	if err := r.EnableToolAuthorization(5 * time.Minute); err != nil {
		t.Fatal(err)
	}
	return m, r, engine, supervisor(t, m, workerTerms()), now
}

var localRunner = RunnerPrincipal{Runner: "local"}

func proposeRead(t *testing.T, m *Manager, n NodeView, suffix string) ToolBinding {
	t.Helper()
	return proposeReadOnRoute(t, m, n, suffix, mcpcatalog.Binding{})
}

func proposeReadOnRoute(t *testing.T, m *Manager, n NodeView, suffix string, route mcpcatalog.Binding) ToolBinding {
	t.Helper()
	return proposeCatalogRead(t, m, n, suffix, catalogTurn(n, route))
}

func proposeCatalogRead(t *testing.T, m *Manager, n NodeView, suffix string, req ToolTurnRequest) ToolBinding {
	t.Helper()
	grant, err := m.agentRuns.ReserveToolTurn(t.Context(), localRunner, req)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.store.Get(NamedSessionID("dev", n.JobID+"."+suffix, ""))
	turn, ok := m.ClaimToolTurn(s, grant.TurnID, req.Method, req.Path, []byte("body"))
	if !ok || turn == nil {
		t.Fatal("cannot claim")
	}
	turn.Finish(workerTerms(), "backend", "call-a", "catalog_read")
	return ToolBinding{JobID: n.JobID, NodeID: n.NodeID, TurnID: grant.TurnID, CallID: "call-a", OperationID: n.JobID + "." + rand.Text(), MCP: req.MCP, A2A: req.A2A}
}

func TestReadReservationInvalidation(t *testing.T) {
	for _, which := range []string{"kill", "rebind", "expire", "reload", "audit", "wrong-call", "wrong-runner", "supersede", "audit-store", "off-policy", "cross-node", "unbound", "cancel"} {
		t.Run(which, func(t *testing.T) {
			m, r, engine, root, now := setupRead(t)
			parent := attachWorker(t, m, childRequest(t, m, root, "parent", "reader"))
			node := attachWorker(t, m, childRequest(t, m, parent, "leaf", "reader"))
			sibling := attachWorker(t, m, childRequest(t, m, root, "sibling", "reader"))
			q := proposeRead(t, m, node, "leaf")
			p := localRunner
			ctx := t.Context()
			switch which {
			case "kill", "rebind":
				id := NamedSessionID("dev", root.JobID+".parent", "")
				if !m.Kill(id) || which == "rebind" && !m.Resume(id) {
					t.Fatal("parent transition")
				}
				other := proposeRead(t, m, sibling, "sibling")
				if _, err := r.reserveRead(ctx, p, other); err != nil {
					t.Fatal("lost sibling", err)
				}
			case "expire":
				*now = now.Add(5 * time.Minute)
			case "reload", "audit":
				engine.SetAgentPolicyListener(nil)
				if which == "audit" {
					engine.ReloadConfig(policy.Config{Enabled: true, Mode: "audit"})
				}
				engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
			case "wrong-call":
				q.CallID = "unknown"
			case "wrong-runner":
				p.Runner = "other"
			case "supersede":
				proposeRead(t, m, node, "leaf")
			case "audit-store":
				r.SetEventSink(func([]AgentEvent) error { return errors.New("full") })
			case "off-policy":
				engine.AddExternalRiskPoints(NamedSessionID("dev", root.JobID+".parent", ""), 100, "late risk")
			case "cross-node":
				q.NodeID = sibling.NodeID
			case "unbound":
				s, _ := m.store.Get(NamedSessionID("dev", root.JobID+".leaf", ""))
				if _, ok := m.ClaimToolTurn(s, "", "POST", "/v1/messages", nil); ok {
					t.Fatal("unbound turn")
				}
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if _, err := r.reserveRead(ctx, p, q); err == nil {
				t.Fatal("stale read authorized")
			}
		})
	}
}

func TestReadReservationSingleUse(t *testing.T) {
	m, r, _, root, _ := setupRead(t)
	q := proposeRead(t, m, root, "root")
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if _, err := r.reserveRead(t.Context(), localRunner, q); err == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal("reservation count", wins.Load())
	}
	q.OperationID = root.JobID + "." + rand.Text()
	if _, err := r.reserveRead(t.Context(), localRunner, q); err == nil {
		t.Fatal("spent proposal")
	}
	next := proposeRead(t, m, root, "root")
	if _, err := r.reserveRead(t.Context(), localRunner, next); err != nil {
		t.Fatal(err)
	}
}

func TestReadKillDuringIntent(t *testing.T) {
	m, r, _, root, _ := setupRead(t)
	q := proposeRead(t, m, root, "root")
	r.SetEventSink(func(events []AgentEvent) error {
		if events[0].Kind == "read_intent" {
			if !m.Kill(NamedSessionID("dev", root.JobID+".root", "")) {
				t.Error("kill failed")
			}
		}
		return nil
	})
	if _, err := r.reserveRead(t.Context(), localRunner, q); err == nil {
		t.Fatal("kill lost before commit")
	}
}

func TestReadTurnConflict(t *testing.T) {
	for _, mode := range []string{"expired", "parallel", "late-reload", "unbound-during-write", "store-after-intent", "capacity", "late-receipt"} {
		t.Run(mode, func(t *testing.T) {
			m, r, engine, root, now := setupRead(t)
			sid := NamedSessionID("dev", root.JobID+".root", "")
			s, _ := m.store.Get(sid)
			req := ToolTurnRequest{JobID: root.JobID, NodeID: root.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: digest(nil)}
			if mode == "expired" || mode == "parallel" || mode == "late-reload" {
				grant, err := r.ReserveToolTurn(t.Context(), localRunner, req)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "expired" {
					*now = now.Add(30 * time.Second)
				}
				read, ok := m.ClaimToolTurn(s, grant.TurnID, req.Method, req.Path, nil)
				if mode == "expired" {
					if ok {
						t.Fatal("expired turn")
					}
					return
				}
				if !ok {
					t.Fatal("claim failed")
				}
				if mode == "late-reload" {
					engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
				}
				if _, err = r.ReserveToolTurn(t.Context(), localRunner, req); !errors.Is(err, ErrToolConflict) {
					t.Fatal("parallel model turns accepted", err)
				}
				read.Finish(workerTerms(), "backend", "old", "catalog_read")
				if _, err = r.ReserveToolTurn(t.Context(), localRunner, req); err != nil {
					t.Fatal("next request blocked", err)
				}
				return
			}
			q := proposeRead(t, m, root, "root")
			switch mode {
			case "unbound-during-write":
				r.SetEventSink(func(events []AgentEvent) error {
					if events[0].Kind == "read_intent" {
						m.ClaimToolTurn(s, "", req.Method, req.Path, nil)
					}
					return nil
				})
			case "store-after-intent":
				r.SetEventSink(func(ev []AgentEvent) error {
					if ev[0].Kind == "read_authorized" {
						return errors.New("disk full")
					}
					return nil
				})
			case "capacity":
				r.operationCount = 16384
			case "late-receipt":
				if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
					t.Fatal(err)
				}
				m.Kill(sid)
				if state, ok := r.ToolState(localRunner, q.OperationID); !ok || state.Outcome != "unknown" {
					t.Fatal("missing receipt claimed success")
				}
				if _, ok := r.ToolState(RunnerPrincipal{Runner: "other"}, q.OperationID); ok {
					t.Fatal("receipt leak")
				}
				if err := r.RecordRead(localRunner, q.OperationID, ToolResult{Outcome: "succeeded"}); err != nil {
					t.Fatal("lost late receipt", err)
				}
				if state, ok := r.ToolState(localRunner, q.OperationID); !ok || state.Outcome != "succeeded" {
					t.Fatal("receipt missing")
				}
				*now = now.Add(time.Hour)
				r.expireJobs()
				if r.operationCount != 0 {
					t.Fatal("retained spent IDs")
				}
				return
			}
			if _, err := r.reserveRead(t.Context(), localRunner, q); err == nil {
				t.Fatal("unsafe grant")
			}
		})
	}
}

func TestReadTurnWaitForDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, r, _, root, _ := setupRead(t)
		s, _ := m.store.Get(NamedSessionID("dev", root.JobID+".root", ""))
		req := ToolTurnRequest{JobID: root.JobID, NodeID: root.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: digest(nil)}
		grant, err := r.ReserveToolTurn(t.Context(), localRunner, req)
		if err != nil {
			t.Fatal(err)
		}
		turn, ok := m.ClaimToolTurn(s, grant.TurnID, req.Method, req.Path, nil)
		if !ok {
			t.Fatal("claim failed")
		}
		result := make(chan error, 1)
		go func() {
			_, readErr := r.reserveRead(t.Context(), localRunner, ToolBinding{JobID: root.JobID, NodeID: root.NodeID, TurnID: grant.TurnID, CallID: "final", OperationID: root.JobID + "." + rand.Text()})
			result <- readErr
		}()
		synctest.Wait()
		if len(result) > 0 {
			t.Fatal("runner reached the socket during the last response write")
		}
		turn.Finish(workerTerms(), "backend", "final", "catalog_read")
		if err = <-result; err != nil {
			t.Fatal(err)
		}
	})
}

func TestReadTurnConcurrentReceipts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, r, _, root, _ := setupRead(t)
		q := proposeRead(t, m, root, "root")
		if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
			t.Fatal(err)
		}
		persist := make(chan struct{})
		var writes atomic.Int32
		r.SetEventSink(func([]AgentEvent) error { writes.Add(1); <-persist; return nil })
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- r.RecordRead(localRunner, q.OperationID, ToolResult{Outcome: "succeeded"}) }()
		}
		synctest.Wait()
		close(persist)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if writes.Load() != 1 {
			t.Fatal("receipt written twice")
		}
	})
}

func (r *AgentRuns) reserveRead(ctx context.Context, p RunnerPrincipal, q ToolBinding) (time.Time, error) {
	return r.ReserveTool(ctx, p, q, "catalog.read", nil)
}

func TestToolReviewTTLFromDelivery(t *testing.T) {
	m, r, _, root, now := setupRead(t)
	if err := r.EnableToolAuthorization(time.Second); err != nil {
		t.Fatal(err)
	}
	q := proposeRead(t, m, root, "root")
	*now = now.Add(time.Second)
	if _, err := r.reserveRead(t.Context(), localRunner, q); err == nil {
		t.Fatal("proposal outlived review TTL")
	}
}

func TestToolReviewConcurrentBootstrap(t *testing.T) {
	s := NewSession("dev:ar_test.root", "backend", "")
	var wins atomic.Int32
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			if s.RecordAgentBootstrap(10, "backend") {
				wins.Add(1)
			}
		})
	}
	group.Wait()
	snap := s.Snapshot()
	if wins.Load() != 1 || snap.RequestCount != 1 || snap.BytesIn != 10 {
		t.Fatal("multiple admissions", wins.Load(), snap.RequestCount, snap.BytesIn)
	}
}
