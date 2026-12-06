package session

import "testing"

// A call already counted stays counted after the session goes through a store
// (Redis) round trip: the next request re-sends it and must not add to it.
func TestToolCallIDsSurviveAStoreRoundTrip(t *testing.T) {
	s := NewSession("s1", "b", "c")
	s.RecordToolCallOnce("Bash", "tool_use", "toolu_1", `{"command":"ls"}`)
	back := newSessionFromData(sessionToData(s), make(chan struct{}))
	back.RecordToolCallOnce("Bash", "tool_use", "toolu_1", `{"command":"ls"}`)
	back.RecordToolCallOnce("Read", "tool_use", "toolu_2", `{}`)
	if got := back.GetToolCalls(); got != 2 {
		t.Errorf("tool calls = %d, want 2 (toolu_1 once, toolu_2 once)", got)
	}
}

// Calls without an ID cannot be matched, so each one is counted.
func TestToolCallsWithoutIDAreEachCounted(t *testing.T) {
	s := NewSession("s1", "b", "c")
	s.RecordToolCallOnce("get_weather", "function", "", `{}`)
	s.RecordToolCallOnce("get_weather", "function", "", `{}`)
	if got := s.GetToolCalls(); got != 2 {
		t.Errorf("tool calls = %d, want 2", got)
	}
}

// RecordToolCall keeps counting every call it is given; only the wire path
// de-duplicates.
func TestRecordToolCallStillCountsEveryCall(t *testing.T) {
	s := NewSession("s1", "b", "c")
	s.RecordToolCall("bash", "function", "req", `{}`)
	s.RecordToolCall("bash", "function", "req", `{}`)
	if got := s.GetToolCalls(); got != 2 {
		t.Errorf("tool calls = %d, want 2", got)
	}
}
