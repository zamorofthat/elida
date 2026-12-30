package session

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
)

func taskObservation(q ToolBinding) A2ATaskUpdate {
	return A2ATaskUpdate{OperationID: q.OperationID, NodeID: q.NodeID, Route: q.A2A, TaskID: "remote-private", ContextID: "conversation-private", State: "TASK_STATE_WORKING", Number: 1}
}

func authorizedTask(t *testing.T, m *Manager) (NodeView, A2ATaskUpdate) {
	t.Helper()
	r := m.agentRuns
	root, req := a2aReader(t, m, r.now().Add(time.Minute))
	q := proposeCatalogRead(t, m, root, "stock", req)
	if _, err := r.reserveRead(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	return root, taskObservation(q)
}

func TestA2ATaskRequiresCommittedRead(t *testing.T) {
	m, r, _, local, now := setupRead(t)
	root, req := a2aReader(t, m, now.Add(time.Minute))
	q := proposeCatalogRead(t, m, root, "stock", req)
	update := taskObservation(q)
	if err := r.ObserveA2ATask(localRunner, update); !errors.Is(err, ErrToolDenied) {
		t.Fatal("proposal accepted", err)
	}
	plain := proposeRead(t, m, local, "root")
	for _, binding := range []ToolBinding{plain, q} {
		if _, err := r.reserveRead(t.Context(), localRunner, binding); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.ObserveA2ATask(RunnerPrincipal{Runner: "unauthorized"}, update); !errors.Is(err, ErrToolDenied) {
		t.Fatal("other runner", err)
	}
	for _, alter := range []func(*A2ATaskUpdate){
		func(u *A2ATaskUpdate) { u.NodeID = local.NodeID },
		func(u *A2ATaskUpdate) { u.Route.AgentID = "other" },
		func(u *A2ATaskUpdate) { u.Route.PolicySHA256 = strings.Repeat("d", 64) },
		func(u *A2ATaskUpdate) { u.Route = a2a.CatalogRoute{} },
		func(u *A2ATaskUpdate) { u.OperationID = plain.OperationID; u.NodeID = plain.NodeID },
		func(u *A2ATaskUpdate) { u.Number = 0 },
		func(u *A2ATaskUpdate) { u.Number = 2 },
		func(u *A2ATaskUpdate) { u.TaskID = "" },
		func(u *A2ATaskUpdate) { u.TaskID = "invalid\nlabel" },
		func(u *A2ATaskUpdate) { u.ContextID = strings.Repeat("c", 257) },
		func(u *A2ATaskUpdate) { u.State = "TASK_STATE_UNSPECIFIED" },
	} {
		bad := update
		alter(&bad)
		if err := r.ObserveA2ATask(localRunner, bad); err == nil {
			t.Fatal("accepted incorrect task binding")
		}
	}
	if err := r.RecordRead(localRunner, q.OperationID, ToolResult{Outcome: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if err := r.ObserveA2ATask(localRunner, update); err == nil {
		t.Fatal("replaced direct receipt")
	}
}

func TestA2ATaskLifecycle(t *testing.T) {
	m, r, _, _, now := setupRead(t)
	root, u := authorizedTask(t, m)
	_, other := authorizedTask(t, m)
	var events []AgentEvent
	r.SetEventSink(func(batch []AgentEvent) error { events = append(events, batch...); return nil })
	for _, q := range []A2ATaskUpdate{u, u, other} {
		if err := r.ObserveA2ATask(localRunner, q); err != nil {
			t.Fatal(err)
		}
	}
	first, err := r.A2ATaskStatus(localRunner, u.OperationID)
	second, otherErr := r.A2ATaskStatus(localRunner, other.OperationID)
	if err != nil || otherErr != nil || first.TaskRef == "" || first.TaskRef == second.TaskRef || first.ContextRef == "" || first.ContextRef == second.ContextRef || first.State != u.State || len(events) != 2 {
		t.Fatal("cross-job alias or duplicate", err, otherErr)
	}
	if _, err := r.A2ATaskStatus(RunnerPrincipal{Runner: "other"}, u.OperationID); !errors.Is(err, ErrToolDenied) {
		t.Fatal("cross-runner status", err)
	}
	if err := r.RecordRead(localRunner, u.OperationID, ToolResult{Outcome: "succeeded"}); !errors.Is(err, ErrToolConflict) {
		t.Fatal("generic receipt overrode task", err)
	}
	for _, alter := range []func(*A2ATaskUpdate){
		func(q *A2ATaskUpdate) { q.TaskID = "replacement" },
		func(q *A2ATaskUpdate) { q.ContextID = "other" },
		func(q *A2ATaskUpdate) { q.ContextID = "" },
		func(q *A2ATaskUpdate) { q.State = "TASK_STATE_SUBMITTED" },
		func(q *A2ATaskUpdate) { q.Number = 1 },
		func(q *A2ATaskUpdate) { q.Number = 3 },
	} {
		bad := u
		bad.Number = 2
		bad.State = "TASK_STATE_COMPLETED"
		alter(&bad)
		if err := r.ObserveA2ATask(localRunner, bad); !errors.Is(err, ErrToolConflict) {
			t.Fatal("invalid transition", err)
		}
	}
	if !m.Kill(NamedSessionID("dev", root.JobID+".stock", "")) {
		t.Fatal("kill")
	}
	if got, err := r.A2ATaskStatus(localRunner, u.OperationID); err != nil || got != first {
		t.Fatal("local kill changed remote status", err)
	}
	u.Number = 2
	u.State = "TASK_STATE_CANCELED"
	if err := r.ObserveA2ATask(localRunner, u); err != nil {
		t.Fatal("lost late confirmation", err)
	}
	u.Number++
	u.State = "TASK_STATE_WORKING"
	if err := r.ObserveA2ATask(localRunner, u); !errors.Is(err, ErrToolConflict) {
		t.Fatal("reopened terminal task", err)
	}
	if got, err := r.A2ATaskStatus(localRunner, other.OperationID); err != nil || got != second {
		t.Fatal("unrelated task changed", err)
	}
	if got, ok := r.ToolState(localRunner, u.OperationID); !ok || got.Outcome != "unknown" {
		t.Fatal("remote state inferred worker delivery")
	}
	if strings.Contains(fmt.Sprint(events), "private") {
		t.Fatal("remote identifier persisted")
	}
	last := events[len(events)-1]
	if last.Kind != "a2a_task" || last.Reason != "TASK_STATE_CANCELED" || last.OperationID != u.OperationID || last.A2ATaskRef != first.TaskRef || last.A2AContextRef != first.ContextRef || last.A2AUpdate != 2 {
		t.Fatal("incorrect task evidence")
	}
	*now = now.Add(time.Minute)
	if _, err := r.A2ATaskStatus(localRunner, u.OperationID); !errors.Is(err, ErrToolDenied) {
		t.Fatal("expired job retained task", err)
	}
}

func TestA2ATaskDoesNotRaceDirectReceipt(t *testing.T) {
	m, r, _, _, _ := setupRead(t)
	_, u := authorizedTask(t, m)
	started, resume := make(chan struct{}), make(chan struct{})
	r.SetEventSink(func([]AgentEvent) error {
		close(started)
		<-resume
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- r.RecordRead(localRunner, u.OperationID, ToolResult{Outcome: "succeeded"}) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("missing direct receipt", err)
	}
	err := r.ObserveA2ATask(localRunner, u)
	close(resume)
	if receipt := <-done; receipt != nil || !errors.Is(err, ErrToolConflict) {
		t.Fatal("direct result and remote task must be exclusive", receipt, err)
	}
}

func TestA2ATaskUpdateBound(t *testing.T) {
	m, r, _, _, _ := setupRead(t)
	_, u := authorizedTask(t, m)
	u.ContextID = u.TaskID
	for ; u.Number <= MaxA2ATaskUpdates; u.Number++ {
		if err := r.ObserveA2ATask(localRunner, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.ObserveA2ATask(localRunner, u); !errors.Is(err, ErrToolDenied) {
		t.Fatal("unbounded history", err)
	}
	got, err := r.A2ATaskStatus(localRunner, u.OperationID)
	if err != nil || got.Number != MaxA2ATaskUpdates || got.ContextRef == got.TaskRef {
		t.Fatal("incorrect last observation", err)
	}
	_, restarted, _, _, _ := setupRead(t)
	if _, err = restarted.A2ATaskStatus(localRunner, u.OperationID); !errors.Is(err, ErrToolDenied) {
		t.Fatal("restored authority", err)
	}
}

func TestA2ATaskEvidenceFailure(t *testing.T) {
	m, r, _, _, _ := setupRead(t)
	_, u := authorizedTask(t, m)
	u.ContextID = ""
	started, resume := make(chan struct{}), make(chan struct{})
	var attempts []AgentEvent
	r.SetEventSink(func(batch []AgentEvent) error {
		attempts = append(attempts, batch...)
		if len(attempts) == 1 {
			close(started)
			<-resume
			return errors.New("offline")
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- r.ObserveA2ATask(localRunner, u) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("missing evidence attempt", err)
	}
	if _, err := r.A2ATaskStatus(localRunner, u.OperationID); !errors.Is(err, ErrToolUnavailable) {
		t.Error("read uncommitted status", err)
	}
	if err := r.ObserveA2ATask(localRunner, u); !errors.Is(err, ErrToolUnavailable) {
		t.Error("concurrent write", err)
	}
	close(resume)
	if err := <-done; !errors.Is(err, ErrToolUnavailable) {
		t.Fatal("acknowledged missing evidence", err)
	}
	changed := u
	changed.TaskID = "different"
	if err := r.ObserveA2ATask(localRunner, changed); !errors.Is(err, ErrToolConflict) {
		t.Fatal("changed retry", err)
	}
	if err := r.ObserveA2ATask(localRunner, u); err != nil || len(attempts) != 2 || attempts[0] != attempts[1] {
		t.Fatal("failed to retry exact event", err)
	}
	u.Number++
	u.ContextID = "provided-later"
	u.State = "TASK_STATE_COMPLETED"
	if err := r.ObserveA2ATask(localRunner, u); err != nil {
		t.Fatal(err)
	}
	if got, err := r.A2ATaskStatus(localRunner, u.OperationID); err != nil || got.ContextRef == "" || got.State != u.State {
		t.Fatal("lost context update", err)
	}
}
