package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/config"
	"elida/internal/mcpcatalog"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
)

func TestA2ASessionEnding(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	m := session.NewManager(session.NewMemoryStore(), time.Minute)
	a := &app{cfg: &config.Config{Storage: config.StorageConfig{Enabled: true}}, sqliteStore: db, manager: m}
	a.initSessionEndCallback()
	r, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	r.TrackPolicy(policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"}))
	r.SetEventSink(db.AppendAgentEvents)
	if err = r.EnableToolAuthorization(time.Minute); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(time.Minute)
	route := a2a.CatalogRoute{AgentID: "private-stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: exp.Format(time.RFC3339Nano)}
	ticket, err := r.Start(session.AgentInitiator{Issuer: "issuer", Subject: "private-person", Runner: "local", Client: "dev", Profile: "reader", A2ACatalog: route}, exp)
	if err != nil {
		t.Fatal(err)
	}
	raw := ticket.JobID + ".root"
	s, err := m.AcquireWithClient(session.NamedSessionID("dev", raw, ""), "model", "", "dev")
	if err != nil {
		t.Fatal(err)
	}
	terms := session.Terms{Model: "model", Tools: map[string]string{mcpcatalog.Tool: mcpcatalog.SchemaDigest()}}
	s.TouchAndRecord(1, "model")
	m.CheckTerms(s, terms, terms, true)
	s.BeginAgentChat()(true)
	node, err := m.RegisterNode(t.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{Ticket: ticket.Ticket, JobID: ticket.JobID, SessionID: raw})
	if err != nil {
		t.Fatal(err)
	}
	link := s.A2ALink()
	if link == nil || !m.Kill(s.ID) {
		t.Fatal("missing registered ending")
	}
	events, err := db.GetSessionEvents(s.ID)
	if err != nil || len(events) != 1 || events[0].Type != storage.EventSessionEnded {
		t.Fatal("missing session event", err)
	}
	var end storage.SessionEndedData
	if err = json.Unmarshal(events[0].Data, &end); err != nil || end.A2A == nil || *end.A2A != *link || end.A2A.PolicySHA256 != route.PolicySHA256 {
		t.Fatal("missing A2A evidence", err)
	}
	for _, private := range []string{raw, ticket.Ticket, string(node.NodeID), route.AgentID, "private-person"} {
		if strings.Contains(string(events[0].Data), private) {
			t.Fatal("private reference in ending")
		}
	}
	proof, err := db.GetSDRProof(t.Context(), s.ID, events[0].ID)
	if err != nil || proof == nil || !storage.VerifySDRProof(*proof) {
		t.Fatal("invalid SDR proof", err)
	}
	record := telemetryRecordFrom(&storage.SessionRecord{A2A: link}, s, time.Now(), nil)
	if record.A2A == nil || *record.A2A != *link {
		t.Fatal("missing telemetry correlation")
	}
}
