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
    - {name: ci, client: team, key: "${TEST_OUTCOME_KEY}"}
storage:
  enabled: true
  path: %q
`, e.proxy, upstream.srv.URL, e.control, filepath.Join(dir, "history.db"))
	e.launch(t, dir, cfg)
	call := func(addr, method, path, key, body string, want int) string {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", "run-1")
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
	call(e.proxy, "POST", "/v1/messages", "proxy-only-key", `{"model":"claude-test","messages":[{"role":"user","content":"private-test-input"}]}`, 200)
	call(e.control, "POST", "/control/sessions/team:run-1/kill", "control-only-key", "", 200)
	const path = "/control/outcomes?execution_id=run-1"
	call(e.control, "GET", "/control/history/team:run-1", "ci-only-key", "", 401)
	summary := call(e.control, "GET", path, "ci-only-key", "", 200)
	var view struct {
		Start time.Time `json:"start_time"`
		Count int       `json:"request_count"`
	}
	if err := json.Unmarshal([]byte(summary), &view); err != nil || view.Start.IsZero() || view.Count != 1 || !strings.Contains(summary, `"outcome":null`) {
		t.Fatalf("unexpected summary: %s", summary)
	}
	body := fmt.Sprintf(`{"execution_id":"run-1","start_time":%q,"task_id":"build","agent":"codex","agent_version":"v1","model":"claude-test","config_version":"abc","evaluator_version":"v1","status":"failed","failure_code":"test_failure","score":0}`, view.Start.Format(time.RFC3339Nano))
	result := call(e.control, "POST", "/control/outcomes", "ci-only-key", body, 201)
	if result != call(e.control, "GET", path, "ci-only-key", "", 200) || !strings.Contains(result, `"status":"failed"`) || !strings.Contains(result, `"score":0`) || strings.Contains(result, "private-test-input") {
		t.Fatal("outcome did not round trip safely")
	}
}
