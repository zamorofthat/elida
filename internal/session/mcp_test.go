package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/policy"
)

func managedReader(t *testing.T, m *Manager) (NodeView, mcpcatalog.Registration) {
	t.Helper()
	reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 7, ProtocolVersion: mcpcatalog.ProtocolVersion,
		SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: strings.Repeat("a", 64), ResourceSHA256: strings.Repeat("b", 64)}
	r := m.agentRuns
	actor := AgentInitiator{Issuer: "issuer", Subject: "operator", Runner: localRunner.Runner, Client: "dev", Profile: "reader", MCPCatalog: reg}
	grant, err := r.Start(actor, r.now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw := grant.JobID + ".catalog"
	workerChat(t, m, raw, "dev", workerTerms(), "enforce")
	return attachWorker(t, m, RegisterRequest{JobID: grant.JobID, SessionID: raw, Ticket: grant.Ticket}), reg
}

func catalogTurn(n NodeView, route mcpcatalog.Binding) ToolTurnRequest {
	return ToolTurnRequest{JobID: n.JobID, NodeID: n.NodeID, Method: "POST", Path: "/v1/messages", BodySHA256: digest([]byte("body")), MCP: route}
}

func TestMCPBoundTurn(t *testing.T) {
	m, r, _, local, _ := setupRead(t)
	root, reg := managedReader(t, m)
	route := reg.NewBinding()
	other := reg
	other.ResourceSHA256 = strings.Repeat("c", 64)
	for _, invalid := range []ToolTurnRequest{
		catalogTurn(local, route), catalogTurn(root, mcpcatalog.Binding{}), catalogTurn(root, other.NewBinding()),
	} {
		if _, err := r.ReserveToolTurn(t.Context(), localRunner, invalid); !errors.Is(err, ErrToolDenied) {
			t.Fatal("accepted mismatched registration", err)
		}
	}
	if _, err := r.ReserveToolTurn(t.Context(), RunnerPrincipal{Runner: "other"}, catalogTurn(root, route)); !errors.Is(err, ErrToolDenied) {
		t.Fatal("cross-runner reservation", err)
	}
	plain := proposeRead(t, m, local, "root")
	cross := plain
	cross.MCP = route
	if _, err := r.reserveRead(t.Context(), localRunner, cross); err == nil {
		t.Fatal("spent local proposal on MCP")
	}
	if _, err := r.reserveRead(t.Context(), localRunner, plain); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordRead(localRunner, plain.OperationID, ToolResult{Outcome: "succeeded", DeliveryWithheld: true}); !errors.Is(err, ErrToolDenied) {
		t.Fatal("wrongly marked a local receipt withheld", err)
	}

	first := proposeReadOnRoute(t, m, root, "catalog", route)
	next := proposeReadOnRoute(t, m, root, "catalog", reg.NewBinding())
	changed := first
	changed.MCP = next.MCP
	oldProcess := next
	oldProcess.MCP = route
	for _, stale := range []ToolBinding{first, changed, oldProcess} {
		if _, err := r.reserveRead(t.Context(), localRunner, stale); err == nil {
			t.Fatal("spent stale proposal")
		}
	}
	if _, err := r.reserveRead(t.Context(), localRunner, next); err != nil {
		t.Fatal(err)
	}
}

func TestMCPDeliveryBoundToGrant(t *testing.T) {
	m, r, engine, _, _ := setupRead(t)
	root, reg := managedReader(t, m)
	q := proposeReadOnRoute(t, m, root, "catalog", reg.NewBinding())
	if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	request := MCPDelivery{OperationID: q.OperationID, NodeID: root.NodeID, MCP: q.MCP}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if r.AllowMCPDelivery(canceled, localRunner, request) == nil || r.AllowMCPDelivery(t.Context(), RunnerPrincipal{Runner: "other"}, request) == nil {
		t.Fatal("accepted canceled or foreign runner")
	}
	for _, change := range []func(*MCPDelivery){
		func(d *MCPDelivery) { d.OperationID = "" },
		func(d *MCPDelivery) { d.NodeID = "" },
		func(d *MCPDelivery) { d.MCP = reg.NewBinding() },
	} {
		other := request
		change(&other)
		if !errors.Is(r.AllowMCPDelivery(t.Context(), localRunner, other), ErrToolDenied) {
			t.Fatal("accepted a different read")
		}
	}
	if err := r.AllowMCPDelivery(t.Context(), localRunner, request); err != nil {
		t.Fatal("lost original grant", err)
	}
	if r.AllowMCPDelivery(t.Context(), localRunner, request) == nil {
		t.Fatal("allowed repeated delivery")
	}
	next := proposeReadOnRoute(t, m, root, "catalog", reg.NewBinding())
	if _, err := r.reserveRead(t.Context(), localRunner, next); err != nil {
		t.Fatal(err)
	}
	request.OperationID, request.MCP = next.OperationID, next.MCP
	engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
	if r.AllowMCPDelivery(t.Context(), localRunner, request) == nil {
		t.Fatal("released a reply across a policy reload")
	}
}

func TestMCPReceiptFailureDoesNotReopenDelivery(t *testing.T) {
	m, r, _, _, _ := setupRead(t)
	root, reg := managedReader(t, m)
	q := proposeReadOnRoute(t, m, root, "catalog", reg.NewBinding())
	if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	r.SetEventSink(func([]AgentEvent) error { return errors.New("disk full") })
	result := ToolResult{Outcome: "succeeded", DeliveryWithheld: true}
	if err := r.RecordRead(localRunner, q.OperationID, result); !errors.Is(err, ErrToolUnavailable) {
		t.Fatal("expected a failed receipt write", err)
	}
	delivery := MCPDelivery{OperationID: q.OperationID, NodeID: root.NodeID, MCP: q.MCP}
	if err := r.AllowMCPDelivery(t.Context(), localRunner, delivery); !errors.Is(err, ErrToolDenied) {
		t.Fatal("failed receipt write reopened delivery", err)
	}
	r.SetEventSink(func([]AgentEvent) error { return nil })
	if err := r.RecordRead(localRunner, q.OperationID, result); err != nil {
		t.Fatal("could not retry the receipt", err)
	}
}

func TestMCPRevokedDuringPolicy(t *testing.T) {
	m, r, _, _, _ := setupRead(t)
	root, reg := managedReader(t, m)
	parent := attachWorker(t, m, childRequest(t, m, root, "parent", "reader"))
	child := attachWorker(t, m, childRequest(t, m, parent, "leaf", "reader"))
	sibling := attachWorker(t, m, childRequest(t, m, root, "sibling", "reader"))
	route := reg.NewBinding()
	q := proposeReadOnRoute(t, m, child, "leaf", route)
	other := proposeReadOnRoute(t, m, sibling, "sibling", route)
	start, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := r.ReserveTool(t.Context(), localRunner, q, "catalog.read", func(ctx context.Context, f ToolFacts) (ToolGate, error) {
			if f.Turn.MCP != route {
				t.Error("lost route in policy snapshot")
			}
			close(start)
			select {
			case <-resume:
				return ToolGate{}, nil
			case <-ctx.Done():
				return ToolGate{}, ctx.Err()
			}
		})
		done <- err
	}()
	select {
	case <-start:
	case err := <-done:
		t.Fatal("did not reach policy", err)
	}
	if !m.Kill(NamedSessionID("dev", root.JobID+".parent", "")) {
		t.Error("kill parent")
	}
	if _, err := r.reserveRead(t.Context(), localRunner, other); err != nil {
		t.Error("lost sibling", err)
	}
	close(resume)
	if err := <-done; !errors.Is(err, ErrToolDenied) {
		t.Fatal("policy reply did not recheck parent", err)
	}
}

func TestMCPEvidence(t *testing.T) {
	for _, fail := range []string{"read_intent", "read_authorized", "read_succeeded", "none"} {
		t.Run("failure_"+fail, func(t *testing.T) {
			m, r, engine, _, _ := setupRead(t)
			root, reg := managedReader(t, m)
			q := proposeReadOnRoute(t, m, root, "catalog", reg.NewBinding())
			var events []AgentEvent
			r.SetEventSink(func(batch []AgentEvent) error {
				for _, e := range batch {
					if e.Kind == fail {
						return errors.New("disk full")
					}
					events = append(events, e)
				}
				return nil
			})
			until, err := r.reserveRead(t.Context(), localRunner, q)
			if fail == "read_intent" || fail == "read_authorized" {
				if !errors.Is(err, ErrToolUnavailable) || !until.IsZero() {
					t.Fatal("granted without evidence", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			engine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
			result := ToolResult{Outcome: "succeeded", DeliveryWithheld: true}
			err = r.RecordRead(localRunner, q.OperationID, result)
			if fail == "read_succeeded" {
				if !errors.Is(err, ErrToolUnavailable) {
					t.Fatal("acknowledged unwritten receipt", err)
				}
				if state, ok := r.ToolState(localRunner, q.OperationID); !ok || state.Outcome != "unknown" || state.DeliveryWithheld {
					t.Fatal("reported unwritten receipt")
				}
				return
			}
			if err != nil || len(events) != 3 {
				t.Fatal("missing evidence", err)
			}
			for i, kind := range []string{"read_intent", "read_authorized", "read_succeeded"} {
				e := events[i]
				if e.Kind != kind || e.Revision != events[0].Revision || e.MCPServer != reg.ServerID || e.MCPRevision != reg.Revision || e.OperationID != q.OperationID || e.DeliveryWithheld != (i == 2) {
					t.Fatal("wrong event attribution", kind)
				}
			}
		})
	}
}
