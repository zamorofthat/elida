package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"elida/internal/session"
)

func TestA2AHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(agentEventSchema + `
        INSERT INTO agent_events(job_id,sequence,node_id,root_id,parent_id,profile,kind,reason,revision,occurred_at)
        VALUES ('old',1,'node','node','','reader','read_succeeded','catalog.read',1,CURRENT_TIMESTAMP)`)
	if closeErr := old.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	s, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	event := session.AgentEvent{JobID: "new", Sequence: 1, NodeID: "leaf", RootID: "root", ParentID: "parent", Profile: "reader", Kind: "read_authorized", Reason: "catalog.read", OperationID: "op", A2AAgent: "stock", A2APolicySHA256: strings.Repeat("a", 64)}
	event.A2ABudget = session.A2ABudget{Limit: 16, Used: 3}
	remote := event
	remote.JobID, remote.Kind, remote.Reason = "remote", "a2a_task", "TASK_STATE_WORKING"
	remote.A2ATaskRef, remote.A2AContextRef, remote.A2AUpdate = strings.Repeat("b", 64), strings.Repeat("c", 64), 2
	if err = s.AppendAgentEvents([]session.AgentEvent{event, remote}); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, tc := range []struct{ job, op, agent, pin string }{{"old", "", "", ""}, {"new", "op", event.A2AAgent, event.A2APolicySHA256}} {
		var op, agent, pin, server string
		err = s.db.QueryRow("SELECT operation_id,a2a_agent,a2a_policy_sha256,mcp_server FROM agent_events WHERE job_id=?", tc.job).Scan(&op, &agent, &pin, &server)
		if err != nil || op != tc.op || agent != tc.agent || pin != tc.pin || server != "" {
			t.Fatal("route changed across restart", tc.job, err)
		}
	}
	for _, want := range []session.AgentEvent{{JobID: "old"}, event, remote} {
		var task, contextRef string
		var update uint32
		var budget session.A2ABudget
		err = s.db.QueryRow("SELECT a2a_budget_limit,a2a_budget_used FROM agent_events WHERE job_id=?", want.JobID).Scan(&budget.Limit, &budget.Used)
		if err != nil || budget != want.A2ABudget {
			t.Fatal("budget changed across restart", want.JobID, err)
		}
		err = s.db.QueryRow("SELECT a2a_task_ref,a2a_context_ref,a2a_update FROM agent_events WHERE job_id=?", want.JobID).Scan(&task, &contextRef, &update)
		if err != nil || task != want.A2ATaskRef || contextRef != want.A2AContextRef || update != want.A2AUpdate {
			t.Fatal("task references changed across restart", want.JobID, err)
		}
	}
	if _, err = s.db.Exec(`CREATE TRIGGER skip_receipt BEFORE INSERT ON agent_events
        WHEN NEW.a2a_agent='stock' AND NEW.kind='read_succeeded' BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	event.Sequence = 2
	receipt := event
	receipt.Sequence = 3
	receipt.Kind = "read_succeeded"
	if err = s.AppendAgentEvents([]session.AgentEvent{event, receipt}); !errors.Is(err, session.ErrToolUnavailable) {
		t.Fatal("missing evidence acknowledged", err)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM agent_events WHERE job_id='new'").Scan(&count); err != nil || count != 1 {
		t.Fatal("partial evidence batch", count, err)
	}
}
