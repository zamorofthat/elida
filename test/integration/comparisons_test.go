package integration

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual CLI and API with one failed candidate attempt. Only
// this isolated fixture can explicitly end its own synthetic proxy sessions.
func testComparisonRunner(t *testing.T, e *elidaProcess) {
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
if revision["model"] == "m2" and job["repeat"] == 2:
    verdict.update(status="failed", failure_code="test_failure")
print(json.dumps(verdict))
`
	runner := filepath.Join("..", "..", "benchmarks", "agent-outcomes", "run.py")
	cmd := exec.Command(python, "-B", runner, "--port", port, "--wait", "2", plan, python, "-B", "-c", adapter, e.proxy, e.control)
	cmd.Env = append(os.Environ(), "ELIDA_CI_REPORTER_KEY=ci-only-key")
	data, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("expected regression exit 1, got %v: %.250s", err, data)
	}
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
}
