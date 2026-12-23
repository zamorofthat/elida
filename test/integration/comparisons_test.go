package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual CLI and API with one failed candidate attempt. Only
// this isolated fixture can explicitly end its own synthetic proxy sessions.
func testComparisonRunner(t *testing.T, e *elidaProcess, call func(string, string, string, string, string, int, ...string) string) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("comparison runner needs Python 3")
	}
	_, port, err := net.SplitHostPort(e.control)
	if err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(t.TempDir(), "plan.json")
	err = os.WriteFile(plan, []byte(`{
 "workload_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
 "evaluator_version":"v1","tasks":["compile"],"repeats":3,
 "budget":{"max_requests":2,"max_duration_ms":15000},
 "baseline":{"agent":"cli","agent_version":"1","model":"m1","config_version":"r1"},
 "candidate":{"agent":"cli","agent_version":"2","model":"m2","config_version":"r2"}
 }`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	const adapter = `
import http.client, json, os, sys
job = json.load(sys.stdin)
assert "ELIDA_CI_REPORTER_KEY" not in os.environ
assert "ELIDA_REVIEWER_KEY" not in os.environ
execution = job["execution_id"]
revision = job["revision"]
body = json.dumps({"model":revision["model"],"messages":[{"role":"user","content":"private-input"}]})
for host, path, key in [
    (sys.argv[1], "/v1/messages", "proxy-only-key"),
    (sys.argv[2], "/control/sessions/team:"+execution+"/kill", "control-only-key"),
]:
    conn = http.client.HTTPConnection(host, timeout=5)
    conn.request("POST", path, body if host == sys.argv[1] else "",
                 {"Content-Type":"application/json","X-Session-ID":execution,"Authorization":"Bearer "+key})
    response = conn.getresponse()
    assert response.status == 200
    response.read()
    conn.close()
verdict = dict(**revision, evaluator_version="v1", status="passed",
               isolation="passed", enforcement="passed", cost_usd_micros=2)
if revision["model"] == "m2" and sys.argv[3] == "savings":
    verdict.update(cost_usd_micros=1)
elif revision["model"] == "m2" and job["repeat"] == 2:
    verdict.update(status="failed", failure_code="test_failure")
print(json.dumps(verdict))
`
	runner := filepath.Join("..", "..", "benchmarks", "agent-outcomes", "run.py")
	collect := func(mode string) []byte {
		t.Helper()
		cmd := exec.Command(python, "-B", runner, "--port", port, "--wait", "2", plan, python, "-B", "-c", adapter, e.proxy, e.control, mode)
		cmd.Env = append(os.Environ(), "ELIDA_CI_REPORTER_KEY=ci-only-key")
		data, runErr := cmd.CombinedOutput()
		var exit *exec.ExitError
		if mode == "regression" {
			if !errors.As(runErr, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("expected regression exit 1, got %v: %.250s", runErr, data)
			}
		} else if runErr != nil {
			t.Fatalf("expected clean evidence: %v %.250s", runErr, data)
		}
		return data
	}
	data := collect("regression")
	var result struct {
		Report struct {
			Status                   string
			Matched, Unknown, Losses int
			Candidate                struct {
				Cost float64 `json:"cost_per_success_usd_micros"`
			}
		}
	}
	if json.Unmarshal(data, &result) != nil || result.Report.Status != "regression" || result.Report.Losses != 1 ||
		result.Report.Matched != 3 || result.Report.Unknown != 0 || result.Report.Candidate.Cost != 3 ||
		strings.Contains(string(data), "private-input") || strings.Contains(string(data), "ci-only-key") {
		t.Fatalf("unexpected comparison: %.350s", data)
	}
	// Use a fresh six-attempt suite for qualification and another after
	// human approval. The test simulates the canary without a deployment.
	archive := func(mode, decision string) string {
		t.Helper()
		var suite struct{ Comparison json.RawMessage }
		if json.Unmarshal(collect(mode), &suite) != nil {
			t.Fatal("bad suite")
		}
		payload := fmt.Sprintf(`{
		"experiment_id":%q,"problem_id":"cost","source":"comparison",
		"baseline_revision":"r1","candidate_revision":"r2","workload_sha256":%q,
		"change":"omitted-private-change","hypothesis":"Fewer requests","expected_effect":"Lower cost",
		"selection_criteria":"All checks pass","decision":%q,"reason":"Fixture only",
		"comparison":%s}`, mode, strings.Repeat("a", 64), decision, suite.Comparison)
		response := call(e.control, "POST", "/control/experiments", "ci-only-key", payload, 201)
		var recorded struct {
			Time string `json:"recorded_at"`
		}
		if json.Unmarshal([]byte(response), &recorded) != nil || recorded.Time == "" {
			t.Fatal("missing archive timestamp")
		}
		return fmt.Sprintf(`{"experiment_id":%q,"recorded_at":%q}`, mode, recorded.Time)
	}
	before := archive("savings", "accepted")
	tool := filepath.Join(filepath.Dir(runner), "recommend.py")
	export := exec.Command(python, "-B", tool, "export", "cost", "--port", port)
	export.Env = append(os.Environ(), "ELIDA_CI_REPORTER_KEY=ci-only-key")
	history, exportErr := export.CombinedOutput()
	if exportErr != nil || strings.Contains(string(history), "omitted-private-change") || strings.Contains(string(history), "execution_id") {
		t.Fatal("unsafe or failed export")
	}
	file := filepath.Join(t.TempDir(), "history.json")
	if writeErr := os.WriteFile(file, history, 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	suggest := exec.Command(python, "-B", tool, "suggest", file, "--id", "cost-1", "--rollback", "r1", "--candidate", "r2", "--objective", "cost")
	suggest.Env = []string{"PATH=" + os.Getenv("PATH")}
	proposal, suggestErr := suggest.CombinedOutput()
	if suggestErr != nil {
		t.Fatal(suggestErr)
	}
	pending := call(e.control, "POST", "/control/recommendations", "ci-only-key", string(proposal), 201)
	var created struct {
		Time string `json:"submitted_at"`
	}
	if json.Unmarshal([]byte(pending), &created) != nil || created.Time == "" {
		t.Fatal("missing proposal")
	}
	review := func(action, comparison, want string) {
		t.Helper()
		body := fmt.Sprintf(`{"proposal_id":"cost-1","submitted_at":%q,"action":%q,"percent":1,"comparison":%s}`, created.Time, action, comparison)
		call(e.control, "POST", "/control/recommendations/review", "ci-only-key", body, 401)
		reply := call(e.control, "POST", "/control/recommendations/review", "review-only-key", body, 200)
		if !strings.Contains(reply, `"status":"`+want+`"`) {
			t.Fatalf("expected %s: %s", want, reply)
		}
	}
	review("approve_canary", before, "canary_approved")
	review("check_canary", archive("regression", "rejected"), "rollback_required")
}
