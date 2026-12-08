package session

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Failover rebuilds the upstream request from Messages when it is non-empty;
// the display transcript must never feed it.
func TestAppendTranscriptLeavesFailoverMessagesEmpty(t *testing.T) {
	s := NewSession("s", "b", "c")
	s.AppendTranscript("user", "hello", "anthropic")
	s.AppendTranscript("assistant", "hi", "anthropic")
	if len(s.Messages) != 0 {
		t.Errorf("Messages = %+v, want empty", s.Messages)
	}
	if snap := s.Snapshot(); len(snap.Transcript) != 2 {
		t.Errorf("snapshot transcript has %d entries, want 2", len(snap.Transcript))
	}
}

func TestAppendTranscriptBoundsAndRepeats(t *testing.T) {
	s := NewSession("s", "b", "c")
	s.AppendTranscript("user", "  ", "b")
	s.AppendTranscript("user", "same", "b")
	s.AppendTranscript("user", "same", "b") // a retried request
	if len(s.Transcript) != 1 {
		t.Fatalf("transcript = %+v, want one entry", s.Transcript)
	}
	s.AppendTranscript("user", strings.Repeat("é", MaxTranscriptEntryRunes+50), "b")
	if n := utf8.RuneCountInString(s.Transcript[1].Content); n != MaxTranscriptEntryRunes+1 {
		t.Errorf("long entry kept %d runes, want %d plus an ellipsis", n, MaxTranscriptEntryRunes)
	}
	for i := 0; i < MaxTranscriptEntries+5; i++ {
		s.AppendTranscript("assistant", strings.Repeat("x", i+1), "b")
	}
	if len(s.Transcript) != MaxTranscriptEntries {
		t.Errorf("transcript has %d entries, want the cap %d", len(s.Transcript), MaxTranscriptEntries)
	}
}
