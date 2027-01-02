package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A successful model response and a failed task are independent facts.
func TestAgentOutcomeThroughProxy(t *testing.T) {
	upstream := newFakeUpstream(t)
	dir := t.TempDir()
	e := &elidaProcess{proxy: freeAddr(t), control: freeAddr(t), log: filepath.Join(dir, "elida.log")}
	t.Setenv("TEST_OUTCOME_KEY", "ci-only-key")
	t.Setenv("ELIDA_REVIEWER_KEY", "review-only-key")
	cfg := fmt.Sprintf(`listen: %q
backend: %q
proxy:
  auth:
    enabled: true
    keys:
      - {name: team, key: proxy-only-key}
session:
  header: X-Session-ID
control:
  enabled: true
  listen: %q
  auth: {enabled: true, api_key: control-only-key}
  outcome_reporters:
    - {name: ci, client: team, key: "${TEST_OUTCOME_KEY}", reviewer: owner, reviewer_key: "${ELIDA_REVIEWER_KEY}"}
storage:
  enabled: true
  path: %q
`, e.proxy, upstream.srv.URL, e.control, filepath.Join(dir, "history.db"))
	e.launch(t, dir, cfg)
	call := func(addr, method, path, key, body string, want int, sessionID ...string) string {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		if len(sessionID) > 0 {
			req.Header.Set("X-Session-ID", sessionID[0])
		}
		res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s %s got %d, want %d, read error %v", method, path, res.StatusCode, want, err)
		}
		return string(data)
	}
	call(e.control, "GET", "/control/history/team:run-1", "ci-only-key", "", 401)
	run := func(id, revision, verdict string) string {
		t.Helper()
		call(e.proxy, "POST", "/v1/messages", "proxy-only-key", `{"model":"claude-test","messages":[{"role":"user","content":"private-test-input"}]}`, 200, id)
		call(e.control, "POST", "/control/sessions/team:"+id+"/kill", "control-only-key", "", 200)
		path := "/control/outcomes?execution_id=" + id
		summary := call(e.control, "GET", path, "ci-only-key", "", 200)
		var view struct {
			Start time.Time `json:"start_time"`
			Count int       `json:"request_count"`
		}
		if err := json.Unmarshal([]byte(summary), &view); err != nil || view.Start.IsZero() || view.Count != 1 || !strings.Contains(summary, `"outcome":null`) {
			t.Fatalf("unexpected summary: %s", summary)
		}
		start := view.Start.Format(time.RFC3339Nano)
		body := fmt.Sprintf(`{"execution_id":%q,"start_time":%q,"task_id":"build","agent":"codex","agent_version":"v1","model":"claude-test","config_version":%q,"evaluator_version":"v1",%s}`, id, start, revision, verdict)
		result := call(e.control, "POST", "/control/outcomes", "ci-only-key", body, 201)
		if result != call(e.control, "GET", path, "ci-only-key", "", 200) || strings.Contains(result, "private-test-input") {
			t.Fatal("outcome did not round trip safely")
		}
		return start
	}
	first := run("run-1", "abc", `"status":"failed","failure_code":"test_failure","score":0`)
	second := run("run-2", "def", `"status":"passed"`)
	report := fmt.Sprintf(`{
		"experiment_id":"compile-1","problem_id":"build","source":"outcomes",
		"baseline_revision":"abc","candidate_revision":"def","workload_sha256":%q,
		"change":"Add build step","hypothesis":"Build output missing","expected_effect":"Tests pass",
		"selection_criteria":"Same fixture","decision":"held","reason":"Repeat with more fixtures",
		"runs":{"baseline":{"execution_id":"run-1","start_time":%q},
		        "candidate":{"execution_id":"run-2","start_time":%q}}
	}`, strings.Repeat("a", 64), first, second)
	call(e.control, "POST", "/control/experiments", "ci-only-key", report, 201)
	history := call(e.control, "GET", "/control/experiments?problem_id=build", "ci-only-key", "", 200)
	for _, expected := range []string{`"status":"failed"`, `"score":0`, `"status":"passed"`, `"decision":"held"`} {
		if !strings.Contains(history, expected) || strings.Contains(history, "private-test-input") {
			t.Fatal("unsafe or incomplete history")
		}
	}
	// Resume keeps the start time. A saved kill must not outlive that ending.
	call(e.control, "POST", "/control/sessions/team:run-1/resume", "control-only-key", "", 200)
	path := "/control/outcomes?execution_id=run-1"
	call(e.control, "GET", path, "ci-only-key", "", 404)
	body := fmt.Sprintf(`{"execution_id":"run-1","start_time":%q,"task_id":"build","agent":"codex","agent_version":"v1","model":"claude-test","config_version":"abc","evaluator_version":"v1","status":"passed"}`, first)
	call(e.control, "POST", "/control/outcomes", "ci-only-key", body, 404)
	call(e.control, "POST", "/control/experiments", "ci-only-key", strings.Replace(report, "compile-1", "compile-2", 1), 409)
	call(e.control, "POST", "/control/sessions/team:run-1/kill", "control-only-key", "", 200)
	// Even a delayed report from the original ending carries this start time.
	// Reusing it must fail closed after another kill.
	call(e.control, "GET", path, "ci-only-key", "", 404)
	call(e.control, "POST", "/control/outcomes", "ci-only-key", body, 404)
	call(e.control, "POST", "/control/sessions/team:run-2/terminate", "control-only-key", "", 200)
	call(e.control, "GET", "/control/outcomes?execution_id=run-2", "ci-only-key", "", 200)
	t.Run("compare revisions", func(t *testing.T) { testComparisonRunner(t, e, call) })
}
