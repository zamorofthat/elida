package control

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
	"elida/internal/storage"
)

func TestCorrectionEvidence(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := outcomeTestHandler(db)
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	save := func(client, id string, at time.Time) {
		t.Helper()
		if err := db.SaveSession(storage.SessionRecord{ID: client + ":" + id, State: "completed", StartTime: at, EndTime: at.Add(time.Second), RequestCount: 1, Metadata: map[string]string{"client": client}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, client := range []string{"a", "b"} {
		save(client, "run", first)
		save(client, "next", first.Add(time.Minute))
	}
	submit := func(key, body string, want int) string {
		t.Helper()
		w := outcomeRequest(h, http.MethodPost, outcomeURL, key, body)
		if w.Code != want || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("status %d want %d: %s", w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	failed := strings.Replace(outcomeJSON, `"status":"passed"`, `"status":"failed","failure_code":"test_failure","diagnostic":"boundary_error"`, 1)
	next := strings.NewReplacer(`"run"`, `"next"`, "00:00:00Z", "00:01:00Z").Replace(outcomeJSON)
	correction := fmt.Sprintf(`"correction":{"failure":{"execution_id":"run","start_time":%q},"action":"adjust_bounds"}`, first.Format(time.RFC3339))
	passed := strings.TrimSuffix(next, "}") + "," + correction + "}"
	for _, bad := range []string{
		strings.Replace(failed, "boundary_error", "private text", 1),
		strings.Replace(failed, "test_failure", "tool_error", 1),
		strings.TrimSuffix(outcomeJSON, "}") + `,"diagnostic":"boundary_error"}`,
		strings.Replace(passed, "adjust_bounds", "private", 1),
		strings.Replace(passed, `"run"`, `"next"`, 1),
		strings.Replace(passed, `"run"`, `"bad id"`, 1),
		strings.TrimSuffix(failed, "}") + "," + correction + "}",
	} {
		submit("ci-a", bad, 400)
	}
	submit("ci-a", passed, 409)
	for _, test := range []struct {
		id       string
		requests int
		events   []session.FailoverEvent
	}{{"empty", 0, nil}, {"moved", 1, []session.FailoverEvent{{}}}} {
		if err := db.SaveSession(storage.SessionRecord{ID: "a:" + test.id, State: "completed", StartTime: first, EndTime: first.Add(time.Second), RequestCount: test.requests, FailoverEvents: test.events, Metadata: map[string]string{"client": "a"}}); err != nil {
			t.Fatal(err)
		}
		submit("ci-a", strings.Replace(failed, `"run"`, `"`+test.id+`"`, 1), 409)
	}

	plain := failed
	failed = strings.TrimSuffix(failed, "}") + `,"evidence":{"condition":"empty_input","subject":"entry_count","expected":"0","observed":"1"}}`
	for _, bad := range []string{
		strings.Replace(failed, "empty_input", "private", 1),
		strings.Replace(failed, "entry_count", "private", 1),
		strings.Replace(failed, `"observed":"1"`, `"observed":"0"`, 1),
		strings.Replace(failed, `"observed":"1"`, `"observed":"private"`, 1),
		strings.Replace(failed, `"diagnostic":"boundary_error",`, "", 1),
		strings.Replace(failed, `"expected":"0"`, `"note":"private"`, 1),
		strings.Replace(failed, `"failed","failure_code":"test_failure","diagnostic":"boundary_error"`, `"passed"`, 1),
	} {
		submit("ci-a", bad, 400)
	}
	submit("ci-a", failed, 201)
	submit("ci-a", failed, 200)
	submit("ci-a", plain, 409)
	if w := outcomeRequest(h, "GET", getOutcome, "ci-a", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"observed":"1"`) {
		t.Fatal("missing evidence")
	}
	if w := outcomeRequest(h, "GET", getOutcome, "review-a", ""); strings.Contains(w.Body.String(), "entry_count") {
		t.Fatal("evidence crossed evaluator scope")
	}

	submit("ci-b", passed, 409)
	submit("review-a", passed, 409)
	for _, change := range [][2]string{{"t1", "t2"}, {"codex", "claude"}, {`"agent_version":"1"`, `"agent_version":"2"`}, {"local/model", "model2"}, {"v1", "v2"}, {"00:00:00Z", "00:00:01Z"}, {"adjust_bounds", "normalize_case"}} {
		submit("ci-a", strings.Replace(passed, change[0], change[1], 1), 409)
	}
	// A retry can express the referenced failure's instant in a different offset.
	withFailureTime := func(at time.Time) string {
		return strings.Replace(passed, first.Format(time.RFC3339), at.Format(time.RFC3339Nano), 1)
	}
	offset := withFailureTime(first.In(time.FixedZone("east", 5*3600+1800)))
	original := submit("ci-a", offset, 201)
	if !strings.Contains(original, "2026-01-01T05:30:00+05:30") {
		t.Fatal("lost the reported offset")
	}
	for _, retry := range []string{offset, passed, withFailureTime(first.In(time.FixedZone("west", -7*3600)))} {
		if submit("ci-a", retry, 200) != original {
			t.Fatal("equivalent correction retry changed the original outcome")
		}
	}
	submit("ci-a", withFailureTime(first.Add(time.Nanosecond)), 409)
	submit("ci-a", strings.Replace(passed, "adjust_bounds", "handle_empty", 1), 409)
	submit("ci-a", next, 409)
	w := outcomeRequest(h, "GET", outcomeURL+"?execution_id=next", "ci-a", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "adjust_bounds") {
		t.Fatal(w.Body.String())
	}
	save("a", "run", first.Add(5*time.Second))
	save("a", "next", first.Add(2*time.Minute))
	submit("ci-a", strings.Replace(passed, "00:01:00Z", "00:02:00Z", 1), 409)
}
