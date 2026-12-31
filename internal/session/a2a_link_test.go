package session

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestA2ALinkRejectsMalformedHistory(t *testing.T) {
	event := AgentEvent{JobID: "job", NodeID: "node"}
	if event.A2ALink() != nil {
		t.Fatal("invented link for old history")
	}
	event.A2APolicySHA256 = "private metadata"
	if event.A2ALink() != nil {
		t.Fatal("invalid digest")
	}
	event.A2APolicySHA256 = strings.Repeat("b", 64)
	event.ParentID = event.NodeID
	if event.A2ALink() != nil {
		t.Fatal("cycle")
	}
}

func TestA2ALinkGeneration(t *testing.T) {
	m, r, _, local, now := setupRead(t)
	var events []AgentEvent
	r.SetEventSink(func(batch []AgentEvent) error { events = append(events, batch...); return nil })
	root, _ := a2aReader(t, m, now.Add(time.Minute))
	child := attachWorker(t, m, childRequest(t, m, root, "child", "reader"))
	get := func(job, suffix string) *Session {
		t.Helper()
		s, ok := m.Get(NamedSessionID("dev", job+"."+suffix, ""))
		if !ok {
			t.Fatal("session missing")
		}
		return s
	}
	plain := get(local.JobID, "root")
	plain.SetMetadata("a2a", "forged")
	if plain.A2ALink() != nil {
		t.Fatal("metadata created a link")
	}
	first := get(root.JobID, "stock").A2ALink()
	s := get(root.JobID, "child")
	link := s.A2ALink()
	if first == nil || link == nil || !link.Valid() || !first.Valid() || link.RunRef != first.RunRef || first.NodeRef != link.ParentRef || link.NodeRef == first.NodeRef || first.ParentRef != "" {
		t.Fatal("incorrect parent or job")
	}
	if len(events) != 2 || events[1].A2ALink() == nil || *events[1].A2ALink() != *link {
		t.Fatal("history link mismatch")
	}
	raw, err := json.Marshal(link)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{root.JobID, string(child.NodeID), string(root.NodeID), "stock", "operator", "child"} {
		if strings.Contains(string(raw), private) {
			t.Fatal("private identifier in link")
		}
	}
	snap := s.Snapshot()
	link.RunRef = "mutated"
	if !s.A2ALink().Valid() || !snap.A2ALink().Valid() {
		t.Fatal("live reference escaped")
	}
	frozen := s.killForReport(nil)
	if !s.Resume() || s.A2ALink() != nil {
		t.Fatal("resume inherited authority evidence")
	}
	old := frozen.Snapshot()
	if old.A2ALink() == nil || *old.A2ALink() != *snap.A2ALink() {
		t.Fatal("lost prior generation link")
	}
	other, _ := a2aReader(t, m, now.Add(time.Minute))
	if get(other.JobID, "stock").A2ALink().RunRef == first.RunRef {
		t.Fatal("run alias")
	}
}
