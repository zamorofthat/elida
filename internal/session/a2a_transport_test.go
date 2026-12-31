package session

import (
	"errors"
	"testing"
)

func TestA2ATransportBinding(t *testing.T) {
	for _, observation := range []string{A2AWriteUnknown, A2ARequestWritten, A2AHTTPResponse} {
		t.Run(observation, func(t *testing.T) {
			m, r, _, _, _ := setupRead(t)
			root, u := authorizedTask(t, m)
			q := A2ADispatch{OperationID: u.OperationID, NodeID: u.NodeID, Route: u.Route}
			report := A2ATransport{A2ADispatch: q, Observation: observation}
			if err := r.ObserveA2ATransport(localRunner, report); !errors.Is(err, ErrToolDenied) {
				t.Fatal("evidence before release", err)
			}
			if _, _, err := r.WatchA2A(t.Context(), localRunner, q); err != nil {
				t.Fatal(err)
			}
			if err := r.ObserveA2ATransport(RunnerPrincipal{Runner: "foreign"}, report); !errors.Is(err, ErrToolDenied) {
				t.Fatal("other runner", err)
			}
			for _, change := range []func(*A2ATransport){
				func(q *A2ATransport) { q.NodeID = "other" },
				func(q *A2ATransport) { q.Route.AgentID = "foreign" },
				func(q *A2ATransport) { q.Observation = "private status" },
			} {
				bad := report
				change(&bad)
				if err := r.ObserveA2ATransport(localRunner, bad); !errors.Is(err, ErrToolDenied) {
					t.Fatal("invalid report", err)
				}
			}
			if err := r.ObserveA2ATransport(localRunner, report); err != nil {
				t.Fatal(err)
			}
			view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
			if !ok || len(view.A2AOperations) != 1 || view.A2AOperations[0].Transport != observation || view.A2AOperations[0].Receipt != "unknown" {
				t.Fatal("transport inferred a result")
			}
			err := r.AllowA2ADelivery(t.Context(), localRunner, q)
			if (err == nil) != (observation == A2AHTTPResponse) {
				t.Fatal("wrong delivery decision", err)
			}
		})
	}
}

func TestA2ATransportLateRetry(t *testing.T) {
	m, r, _, _, _ := setupRead(t)
	root, u := authorizedTask(t, m)
	q := A2ADispatch{OperationID: u.OperationID, NodeID: u.NodeID, Route: u.Route}
	report := A2ATransport{A2ADispatch: q, Observation: A2AHTTPResponse}
	changed := report
	changed.Observation = A2ARequestWritten
	if _, _, err := r.WatchA2A(t.Context(), localRunner, q); err != nil {
		t.Fatal(err)
	}
	if !m.Kill(NamedSessionID("dev", root.JobID+".stock", "")) {
		t.Fatal("kill")
	}
	var attempts []AgentEvent
	r.SetEventSink(func(events []AgentEvent) error {
		attempts = append(attempts, events...)
		if err := r.ObserveA2ATransport(localRunner, report); !errors.Is(err, ErrToolUnavailable) {
			t.Fatal("overlapping confirmation", err)
		}
		if len(attempts) == 1 {
			return errors.New("offline")
		}
		return nil
	})
	if err := r.ObserveA2ATransport(localRunner, report); !errors.Is(err, ErrToolUnavailable) {
		t.Fatal(err)
	}
	view, ok := r.Inspect(root.JobID, "issuer", "operator", false)
	if !ok || len(view.A2AOperations) != 1 || view.A2AOperations[0].Transport != "unconfirmed" {
		t.Fatal("reported uncommitted transport")
	}
	for range 2 {
		if err := r.ObserveA2ATransport(localRunner, changed); !errors.Is(err, ErrToolConflict) {
			t.Fatal("conflicting retry", err)
		}
		if err := r.ObserveA2ATransport(localRunner, report); err != nil {
			t.Fatal(err)
		}
	}
	if len(attempts) != 2 || attempts[0] != attempts[1] || attempts[0].Kind != "a2a_transport" || attempts[0].Reason != A2AHTTPResponse {
		t.Fatal("duplicate or changed evidence")
	}
	if r.AllowA2ADelivery(t.Context(), localRunner, q) == nil {
		t.Fatal("late observation revived authority")
	}
}
