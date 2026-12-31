package a2a

import (
	"strings"
	"testing"
)

func TestA2ATaskStates(t *testing.T) {
	for _, s := range []TaskState{Submitted, "TASK_STATE_WORKING", "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED"} {
		if !s.Valid() || s.Terminal() {
			t.Fatal(s)
		}
	}
	for _, s := range []TaskState{"TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED"} {
		if !s.Valid() || !s.Terminal() {
			t.Fatal(s)
		}
	}
	for _, s := range []TaskState{"", "TASK_STATE_UNSPECIFIED", "TASK_STATE_TIMEOUT", "completed"} {
		if s.Valid() || s.Terminal() {
			t.Fatal(s)
		}
	}
}

func TestA2ATaskIdentifiers(t *testing.T) {
	if !ValidRemoteID(strings.Repeat("é", 128)) {
		t.Fatal("256 byte identifier")
	}
	for _, id := range []string{"", " \t", " ", "bad\x00id", "id\u0085", "id\xff", strings.Repeat("é", 129)} {
		if ValidRemoteID(id) {
			t.Fatal("invalid remote identifier")
		}
	}
}
