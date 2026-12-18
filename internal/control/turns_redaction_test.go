package control

import (
	"strings"
	"testing"
	"time"

	"elida/internal/redaction"
	"elida/internal/session"
)

// turnsHandler builds a control handler over a live session "s1" whose model
// called a tool with a credential in its arguments.
func turnsHandler(t *testing.T, opts ...Option) *Handler {
	t.Helper()
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 30*time.Second)
	sess := manager.GetOrCreate("s1", "http://backend.invalid", "127.0.0.1:1")
	if sess == nil {
		t.Fatal("setup: no session")
	}
	sess.RecordToolCallOnce("run_shell", "tool_use", "toolu_1",
		`{"command":"export KEY=`+liveLeakKey+`","cwd":"/srv/app"}`)
	return New(store, manager, opts...)
}

// The turns endpoint redacts message content when it serves it. A tool
// call's arguments are content too: a credential the model put in them must
// not leave the control API either.
func TestSessionTurnsRedactToolCallArguments(t *testing.T) {
	h := turnsHandler(t, WithRedactor(redaction.NewPatternRedactor()))
	out := getBody(t, h, "/control/sessions/s1/turns")
	if strings.Contains(out, liveLeakKey) {
		t.Errorf("the turns endpoint serves the raw credential in a tool call's arguments: %s", out)
	}
	for _, kept := range []string{"run_shell", "export KEY=", "/srv/app"} {
		if !strings.Contains(out, kept) {
			t.Errorf("the turns endpoint lost %q, which is not a secret: %s", kept, out)
		}
	}
}

// Without a redactor the arguments are served as recorded.
func TestSessionTurnsToolCallArgumentsUnchangedWithoutRedactor(t *testing.T) {
	h := turnsHandler(t)
	if !strings.Contains(getBody(t, h, "/control/sessions/s1/turns"), liveLeakKey) {
		t.Error("with no redactor the arguments should be served as recorded")
	}
}
