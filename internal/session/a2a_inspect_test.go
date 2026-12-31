package session

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestA2AInspectRevocation(t *testing.T) {
	m, r, _, local, _ := setupRead(t)
	root, u := authorizedTask(t, m)
	if _, ok := r.Inspect(root.JobID, "issuer", "another", false); ok {
		t.Fatal("unrelated operator")
	}
	if _, ok := r.Inspect(root.JobID, "other", "operator", true); ok {
		t.Fatal("cross-issuer admin")
	}
	inspect := func() A2AOperationView {
		t.Helper()
		view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
		if !ok || len(view.A2AOperations) != 1 {
			t.Fatal("missing operation")
		}
		raw, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{u.TaskID, u.ContextID, u.OperationID, root.JobID + ".stock", "operator", "task_id", "context_id"} {
			if strings.Contains(string(raw), s) {
				t.Fatal("private identity in response")
			}
		}
		return view.A2AOperations[0]
	}
	initial := inspect()
	if initial.NodeID != root.NodeID || len(initial.OperationRef) != 64 || initial.Authorization != "authorized" || initial.BranchClosed || initial.Task != nil || initial.Receipt != "unknown" || initial.Evidence != "missing" {
		t.Fatal("inferred evidence from grant")
	}
	if err := r.ObserveA2ATask(localRunner, u); err != nil {
		t.Fatal(err)
	}
	observed := inspect()
	if observed.Task == nil || observed.Task.State != u.State || observed.Task.Number != 1 || observed.Evidence != "recorded" {
		t.Fatal("missing first task")
	}
	observed.Task.State = "mutated"
	if !m.Kill(NamedSessionID("dev", root.JobID+".stock", "")) {
		t.Fatal("kill")
	}
	closed := inspect()
	if !closed.BranchClosed || closed.CancelRequest != "unsupported" || closed.Task.State != u.State || closed.OperationRef != initial.OperationRef {
		t.Fatal("inferred remote cancellation")
	}
	u.State = "TASK_STATE_CANCELED"
	u.Number++
	r.SetEventSink(func([]AgentEvent) error { return errors.New("offline") })
	if err := r.ObserveA2ATask(localRunner, u); !errors.Is(err, ErrToolUnavailable) {
		t.Fatal(err)
	}
	lost := inspect()
	if lost.Task == nil || lost.Task.State != "TASK_STATE_WORKING" || lost.Task.Number != 1 || lost.Evidence != "unconfirmed" {
		t.Fatal("published uncommitted status or lost previous state")
	}
	r.SetEventSink(func([]AgentEvent) error { return nil })
	if err := r.ObserveA2ATask(localRunner, u); err != nil {
		t.Fatal(err)
	}
	admin, ok := r.Inspect(root.JobID, "issuer", "admin", true)
	if !ok || len(admin.A2AOperations) != 1 || admin.A2AOperations[0].Task.State != u.State || inspect().Evidence != "recorded" {
		t.Fatal("remote confirmation lost")
	}
	other, ok := r.Inspect(local.JobID, "issuer", "operator", false)
	raw, err := json.Marshal(other)
	if !ok || err != nil || strings.Contains(string(raw), "a2a_") {
		t.Fatal("local schema changed")
	}
}

func TestA2AInspectInFlight(t *testing.T) {
	m, r, _, _, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	q := proposeCatalogRead(t, m, root, "stock", req)
	var pending []A2AOperationView
	r.SetEventSink(func([]AgentEvent) error {
		view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
		if !ok || len(view.A2AOperations) != 1 {
			t.Fatal("missing in-flight status")
		}
		pending = append(pending, view.A2AOperations[0])
		return nil
	})
	if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	if err := r.ObserveA2ATask(localRunner, taskObservation(q)); err != nil {
		t.Fatal(err)
	}
	if len(pending) != 3 || pending[0].Authorization != "pending" || pending[1].Authorization != "pending" || pending[2].Authorization != "authorized" || pending[2].Evidence != "unconfirmed" || pending[2].Task != nil {
		t.Fatal("premature confirmation")
	}
}

func TestA2AInspectBranches(t *testing.T) {
	m, r, _, _, now := setupRead(t)
	root, turn := a2aReader(t, m, now.Add(time.Minute))
	authorize := func(suffix string) string {
		t.Helper()
		n := attachWorker(t, m, childRequest(t, m, root, suffix, "reader"))
		req := turn
		req.NodeID = n.NodeID
		op := proposeCatalogRead(t, m, n, suffix, req)
		if _, err := r.reserveRead(t.Context(), localRunner, op); err != nil {
			t.Fatal(err)
		}
		return op.OperationID
	}
	a, b := authorize("left"), authorize("right")
	if !m.Kill(NamedSessionID("dev", root.JobID+".left", "")) {
		t.Fatal("kill")
	}
	if err := r.RecordRead(localRunner, a, ToolResult{Outcome: "succeeded", DeliveryWithheld: true}); err != nil {
		t.Fatal(err)
	}
	r.SetEventSink(func([]AgentEvent) error { return errors.New("offline") })
	if err := r.RecordRead(localRunner, b, ToolResult{Outcome: "succeeded"}); !errors.Is(err, ErrToolUnavailable) {
		t.Fatal(err)
	}
	for i := range 2 {
		view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
		if !ok || len(view.A2AOperations) != 2 || view.A2AOperations[0].OperationRef >= view.A2AOperations[1].OperationRef {
			t.Fatal("unstable ordering")
		}
		for _, op := range view.A2AOperations {
			if op.NodeID == view.Nodes[1].NodeID {
				if !op.BranchClosed || op.Receipt != "succeeded" || !op.DeliveryWithheld || op.Evidence != "recorded" {
					t.Fatal("missing withheld read")
				}
			} else if op.NodeID != view.Nodes[2].NodeID || op.BranchClosed || op.DeliveryWithheld || (i == 0 && (op.Receipt != "unknown" || op.Evidence != "unconfirmed")) || (i == 1 && (op.Receipt != "succeeded" || op.Evidence != "recorded")) {
				t.Fatal("sibling evidence incorrect")
			}
		}
		r.SetEventSink(func([]AgentEvent) error { return nil })
		if err := r.RecordRead(localRunner, b, ToolResult{Outcome: "succeeded"}); err != nil {
			t.Fatal(err)
		}
	}
}
