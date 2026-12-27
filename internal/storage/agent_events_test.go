package storage

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
)

func TestAgentEventRedactionAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	memory := session.NewMemoryStore()
	m := session.NewManager(memory, time.Hour)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	runs.SetEventSink(store.AppendAgentEvents)
	var tickets []string
	start := func() session.NodeView {
		t.Helper()
		g, grantErr := runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "subject-canary", Runner: "local", Client: "dev", Profile: "supervisor"}, time.Now().Add(time.Hour))
		if grantErr != nil {
			t.Fatal(grantErr)
		}
		tickets = append(tickets, g.Ticket)
		raw := g.JobID + ".external"
		id := session.NamedSessionID("dev", raw, "")
		s, acquireErr := m.AcquireWithClient(id, "model", "", "dev")
		if acquireErr != nil {
			t.Fatal(acquireErr)
		}
		s.SetMetadata("token", "token-canary")
		s.SetMetadata("prompt", "prompt-canary")
		s.RecordToolCall("example", "function", "request", "argument-canary")
		s.TouchAndRecord(1, "model")
		s.BeginAgentChat()(true)
		req := session.RegisterRequest{JobID: g.JobID, SessionID: raw, Ticket: g.Ticket}
		principal := session.RunnerPrincipal{Runner: "local"}
		n, registrationErr := m.RegisterNode(t.Context(), principal, req)
		if registrationErr != nil {
			t.Fatal(registrationErr)
		}
		memory.Delete(id)
		memory.Put(session.NewSession(id, "model", ""))
		if _, retryErr := m.RegisterNode(t.Context(), principal, req); retryErr == nil {
			t.Fatal("replacement took over old evidence")
		}
		tree, ok := runs.Inspect(g.JobID, "issuer", "subject-canary", false)
		if !ok || len(tree.Nodes) != 1 || tree.Nodes[0].Lifecycle != "closed" {
			t.Fatal("wrong closed run")
		}
		if encodeErr := json.NewEncoder(&logs).Encode(tree); encodeErr != nil {
			t.Fatal(encodeErr)
		}
		return n
	}
	first, second := start(), start()
	if first.JobID == second.JobID || first.NodeID == second.NodeID {
		t.Fatal("merged lifetimes")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	fresh, err := session.NewManager(session.NewMemoryStore(), time.Hour).EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	fresh.SetEventSink(store.AppendAgentEvents)
	if _, ok := fresh.Root("local", first.JobID); ok {
		t.Fatal("history restored authority")
	}

	for _, n := range []session.NodeView{first, second} {
		var kinds, evidence string
		err = store.db.QueryRow(`SELECT group_concat(kind, ',' ORDER BY sequence),
			group_concat(json_array(job_id,node_id,root_id,parent_id,profile,kind,reason,revision,sequence,occurred_at))
			FROM agent_events WHERE job_id=? AND node_id=? AND root_id=?`, n.JobID, n.NodeID, n.RootID).Scan(&kinds, &evidence)
		if err != nil || kinds != "registered,closed" || strings.Contains(evidence, ".external") {
			t.Fatal("incorrect evidence", err)
		}
		logs.WriteString(evidence)
	}
	for _, canary := range append(tickets, "subject-canary", "argument-canary", "token-canary", "prompt-canary") {
		if strings.Contains(logs.String(), canary) {
			t.Fatal("sensitive data in tree, log or event")
		}
	}

	// The newest event keeps the entire run, including earlier registrations.
	old := time.Now().UTC().AddDate(0, 0, -5)
	if _, err = store.db.Exec("UPDATE agent_events SET occurred_at=? WHERE job_id=? OR sequence=1", old, first.JobID); err != nil {
		t.Fatal(err)
	}
	res, err := store.SweepRetention(t.Context(), RetentionPolicy{HistoryDays: 2})
	if err != nil || res.AgentEvents != 2 || res.Total() != 2 {
		t.Fatalf("retention: %+v %v", res, err)
	}
	if err = store.DeleteAgentRun(t.Context(), second.JobID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = store.db.QueryRow("SELECT COUNT(*) FROM agent_events").Scan(&left); err != nil || left != 0 {
		t.Fatal("partial deletion", err)
	}
}

func TestAgentEventBatchRollback(t *testing.T) {
	store, err := NewSQLiteStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	event := session.AgentEvent{JobID: "ar_test", NodeID: "node", RootID: "node", Kind: "registered", Profile: "reader", Sequence: 1, At: time.Now()}
	if err = store.AppendAgentEvents([]session.AgentEvent{event, event}); err == nil {
		t.Fatal("duplicate sequence accepted")
	}
	var total int
	if err = store.db.QueryRow("SELECT COUNT(*) FROM agent_events").Scan(&total); err != nil || total != 0 {
		t.Fatal("partial batch committed", err)
	}
}
