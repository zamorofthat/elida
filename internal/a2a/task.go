package a2a

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// TaskState is a status reported by the remote agent, independent of local
// revocation and of whether a catalog result reached the worker.
type TaskState string

const Submitted TaskState = "TASK_STATE_SUBMITTED"

func (s TaskState) Terminal() bool {
	switch s {
	case "TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED":
		return true
	}
	return false
}

func (s TaskState) Valid() bool {
	switch s {
	case Submitted, "TASK_STATE_WORKING", "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED":
		return true
	}
	return s.Terminal()
}

// ValidRemoteID bounds opaque identifiers in the managed profile. A valid
// identifier alone never establishes which operation owns the task.
func ValidRemoteID(id string) bool {
	return len(id) <= 256 && utf8.ValidString(id) && strings.TrimSpace(id) != "" && strings.IndexFunc(id, unicode.IsControl) == -1
}
