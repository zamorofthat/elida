package main

import (
	"net/http"
	"testing"
	"time"

	"elida/internal/session"
)

func addFailoverRecord(t *testing.T, a *app, id string) session.FailoverEvent {
	t.Helper()
	sess, ok := a.manager.Get(id)
	if !ok {
		t.Fatalf("session %s not found", id)
	}
	ev := session.FailoverEvent{Time: time.Now().UTC(), From: "anthropic", To: "local", Reason: "timeout", Translated: true}
	sess.AddFailoverEvent(ev)
	sess.AddTranslationDropped(map[string]int{"thinking": 2})
	return ev
}

// Both save paths keep the failover record: the session-end save and the
// proxy's save of a flagged session while it runs.
func TestSessionEnd_PersistsFailoverRecord(t *testing.T) {
	quietLogs(t)
	a, send := historyApp(t)
	if code := send("sess-fo-end", "hello"); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	ev := addFailoverRecord(t, a, "sess-fo-end")
	a.manager.DrainActiveSessions()

	rec, err := a.sqliteStore.GetSession("sess-fo-end")
	if err != nil || rec == nil {
		t.Fatalf("GetSession: %v %v", rec, err)
	}
	if len(rec.FailoverEvents) != 1 || rec.FailoverEvents[0].To != ev.To || !rec.FailoverEvents[0].Translated || rec.TranslationDropped["thinking"] != 2 {
		t.Errorf("record = %+v / %v", rec.FailoverEvents, rec.TranslationDropped)
	}
}

func TestFlaggedSave_PersistsFailoverRecord(t *testing.T) {
	quietLogs(t)
	a, send := historyApp(t)
	if code := send("sess-fo-flagged", "please zzprobezz now"); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	addFailoverRecord(t, a, "sess-fo-flagged")
	if code := send("sess-fo-flagged", "hello again"); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}

	rec, err := a.sqliteStore.GetSession("sess-fo-flagged")
	if err != nil || rec == nil {
		t.Fatalf("GetSession: %v %v", rec, err)
	}
	if rec.State != "flagged" {
		t.Fatalf("state = %q, want the proxy's flagged save", rec.State)
	}
	if len(rec.FailoverEvents) != 1 || rec.TranslationDropped["thinking"] != 2 {
		t.Errorf("record = %+v / %v", rec.FailoverEvents, rec.TranslationDropped)
	}
}
