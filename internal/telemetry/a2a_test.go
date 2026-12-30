package telemetry

import (
	"maps"
	"strings"
	"testing"

	"elida/internal/session"
)

func TestA2ASessionAttributes(t *testing.T) {
	event := session.AgentEvent{JobID: "private-job", NodeID: "private-child", ParentID: "private-root", A2APolicySHA256: strings.Repeat("a", 64)}
	link := event.A2ALink()
	attributes := func(link *session.A2ALink) map[string]string {
		t.Helper()
		spans, _ := exportForTest(t, SessionRecord{SessionID: "s", A2A: link})
		if len(spans) != 1 {
			t.Fatal("expected a session span")
		}
		out := map[string]string{}
		for _, kv := range spans[0].Attributes {
			if strings.HasPrefix(string(kv.Key), "a2a.") {
				out[string(kv.Key)] = kv.Value.AsString()
			}
		}
		return out
	}
	want := map[string]string{"a2a.run_ref": link.RunRef, "a2a.node_ref": link.NodeRef, "a2a.parent_ref": link.ParentRef, "a2a.policy_sha256": event.A2APolicySHA256}
	if !maps.Equal(attributes(link), want) {
		t.Fatal("wrong session correlation")
	}
	link.ParentRef = ""
	delete(want, "a2a.parent_ref")
	if !maps.Equal(attributes(link), want) {
		t.Fatal("root included a parent")
	}
	link.RunRef = "private-job"
	if len(attributes(link)) != 0 || len(attributes(nil)) != 0 {
		t.Fatal("untrusted or missing link exported")
	}
}
