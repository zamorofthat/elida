package storage

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
)

func TestA2ALinkRecovery(t *testing.T) {
	db, path := blockedHistory(t)
	event := session.AgentEvent{JobID: "private-job", NodeID: "reader", ParentID: "supervisor", A2APolicySHA256: strings.Repeat("b", 64)}
	now := time.Now().UTC()
	first := SessionRecord{ID: "shared", StartTime: now, EndTime: now.Add(time.Second), State: "killed", A2A: event.A2ALink()}
	if _, err := db.SaveSessionEnd(first, nil, nil); err == nil {
		t.Fatal("missing outage")
	}
	first.A2A.RunRef = "private-data"
	if _, err := db.SaveSessionEnd(first, nil, nil); err == nil || db.HistoryStats().Pending != 1 {
		t.Fatal("bad input entered the retry queue")
	}
	reused := SessionRecord{ID: first.ID, StartTime: now.Add(time.Minute), EndTime: now.Add(2 * time.Minute), State: "completed"}
	if _, err := db.SaveSessionEnd(reused, nil, nil); err == nil {
		t.Fatal("pending session skipped")
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	events, err := reopened.GetSessionEvents(first.ID)
	if err != nil || len(events) != 2 {
		t.Fatal("missing session endings", err)
	}
	states := map[string]bool{}
	for _, ev := range events {
		var end SessionEndedData
		if ev.Type != EventSessionEnded || json.Unmarshal(ev.Data, &end) != nil || states[end.State] {
			t.Fatal("duplicate or corrupt ending")
		}
		states[end.State] = true
		switch end.State {
		case "killed":
			if end.A2A == nil || *end.A2A != *event.A2ALink() {
				t.Fatal("queued link changed")
			}
		case "completed":
			if end.A2A != nil || strings.Contains(string(ev.Data), "a2a") {
				t.Fatal("reused ID inherited link")
			}
		default:
			t.Fatal("unexpected ending")
		}
	}
}
