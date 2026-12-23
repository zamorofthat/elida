package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"elida/internal/storage"
)

func TestDiagnosticHelper(t *testing.T) {
	if os.Getenv("TEST_DIAGNOSTIC") == "" {
		return
	}
	_, _ = os.Stdout.WriteString(os.Getenv("TEST_OUTPUT"))
	code, _ := strconv.Atoi(os.Getenv("TEST_EXIT"))
	os.Exit(code)
}

func TestEvalRejectsInvalidDiagnostic(t *testing.T) {
	clearElidaEnv(t)
	t.Setenv("ELIDA_CI_REPORTER_KEY", "reporter")
	t.Setenv("TEST_DIAGNOSTIC", "yes")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("invalid evidence submitted")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"client": "a", "evaluator": "ci", "start_time": "2026-12-01T00:00:01Z", "state": "completed", "execution_id": "new", "request_count": 1})
	}))
	defer srv.Close()
	addr, _ := url.Parse(srv.URL)
	for _, tc := range []struct{ output, code string }{
		{"boundary_error empty_input entry_count 0 private", "1"}, {"private", "1"}, {"", "1"}, {"boundary_error\nprivate", "1"}, {"boundary_error", "0"}, {"adjust_bounds", "0"}, {"passed", "1"}, {"boundary_error", "2"}, {strings.Repeat("private", 1024), "1"},
	} {
		t.Setenv("TEST_OUTPUT", tc.output)
		t.Setenv("TEST_EXIT", tc.code)
		var out, diag bytes.Buffer
		_, code := Main([]string{"eval", "--port", addr.Port(), "--execution", "new", "--task", "build", "--model", "m", "--revision", "r1", "--agent-version", "1", "--diagnostics", "codex", "--", bin, "-test.run=^TestDiagnosticHelper$"}, "test", &out, &diag)
		if code != 2 || out.Len() != 0 || strings.Contains(diag.String(), "private") || !strings.Contains(diag.String(), "elida eval: execution new") {
			t.Fatalf("invalid diagnostic leaked, was accepted, or check not started: %d %.120s", code, diag.String())
		}
	}
}

func TestEvalCorrectionRequiresLiveEvidence(t *testing.T) {
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	task := storage.TaskOutcome{Agent: "codex", Model: "m", TaskID: "t", ConfigVersion: "r1", EvaluatorVersion: "e", AgentVersion: "a"}
	for _, kind := range []string{"valid", "expired", "reused", "other-task", "other-client", "failover", "out-of-order", "wrong-action", "invalid-evidence", "no-marker"} {
		t.Run(kind, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := r.URL.Query().Get("execution_id")
				report := task
				v := storage.OutcomeView{Client: "c", Evaluator: "eval", State: "completed", ExecutionID: id, StartTime: first, RequestCount: 1, Outcome: &report}
				switch id {
				case "success":
					v.StartTime = first.Add(time.Minute)
					report.Status = "passed"
					report.Correction = &storage.Correction{Failure: storage.RunReference{ExecutionID: "failure", StartTime: first}, Action: "adjust_bounds"}
					if kind == "wrong-action" {
						report.Correction.Action = "sort_values"
					}
					if kind == "out-of-order" {
						v.StartTime = first.Add(-time.Minute)
					}
				case "failure":
					report.Status = "failed"
					report.FailureCode = "test_failure"
					report.Diagnostic = "boundary_error"
					switch kind {
					case "invalid-evidence":
						report.Evidence = &storage.FailureEvidence{Condition: "empty_input", Subject: "entry_count", Expected: "0", Observed: "private"}
					case "no-marker":
						t.Error("unexpected lookup without opt-in")
					case "expired":
						w.WriteHeader(404)
						return
					case "reused":
						v.StartTime = first.Add(time.Second)
					case "other-task":
						report.TaskID = "other"
					case "other-client":
						v.Client = "other"
					case "failover":
						v.HasFailover = true
					}
				default:
					t.Error("unexpected execution ID")
				}
				_ = json.NewEncoder(w).Encode(v)
			}))
			defer srv.Close()
			o := evalOptions{outcome: task, against: "success", args: []string{"repair {{ELIDA_CORRECTION}}"}}
			if kind == "no-marker" {
				o.args = []string{"repair"}
			}
			reporter := &evalReporter{endpoint: srv.URL, key: "test", client: "c", evaluator: "eval", http: srv.Client()}
			prev, err := o.previous(t.Context(), reporter)
			if kind != "valid" && kind != "no-marker" {
				if err == nil {
					t.Fatal("accepted invalid correction")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := recallArgs(o.args, prev)
			if err != nil || kind == "valid" && got[0] != "repair adjust_bounds" || kind == "no-marker" && got[0] != "repair" {
				t.Fatalf("%v %v", got, err)
			}
		})
	}
}

func TestEvalDiagnosticProtocol(t *testing.T) {
	for _, value := range []string{"passed", "passed\r\n", "boundary_error\n", "passed\n\n", "private", strings.Repeat("a", 161)} {
		var output diagnosticOutput
		for _, b := range []byte(value) {
			_, _ = output.Write([]byte{b})
		}
		var out storage.TaskOutcome
		err := output.apply(0, nil, &out)
		if (err == nil) != (value == "passed" || value == "passed\r\n") || out.Correction != nil || out.Diagnostic != "" {
			t.Fatal("invalid success handling")
		}
	}
	for _, marker := range []string{"{{ELIDA_DIAGNOSTIC}}", "{{ELIDA_EVIDENCE}}", "{{ELIDA_CORRECTION}}"} {
		for _, prev := range []*evalPrevious{nil, {Status: "passed", Correction: &storage.Correction{Action: "private"}}, {Status: "failed", FailureCode: "test_failure", Diagnostic: "private"}} {
			if _, err := recallArgs([]string{marker}, prev); err == nil {
				t.Fatal("missing or untrusted data interpolated")
			}
		}
	}
}

func TestEvalFailureEvidenceProtocol(t *testing.T) {
	const line = "state_error after_copy_write original_semantic_model unchanged changed"
	for _, tc := range []struct {
		text string
		exit int
		ok   bool
	}{
		{line, 1, true}, {line + "\r\n", 1, true}, {"boundary_error", 1, true},
		{line, 0, false}, {line, 2, false}, {line + "\nprivate", 1, false},
		{line + "\n" + strings.Repeat(" ", 200), 1, false},
		{strings.Replace(line, " ", "  ", 1), 1, false}, {strings.Replace(line, " ", "\t", 1), 1, false},
		{strings.Replace(line, "state_error", "passed", 1), 1, false},
		{"boundary_error empty_input entry_count 0", 1, false},
		{"boundary_error empty_input entry_count 0 0", 1, false},
	} {
		var output diagnosticOutput
		for _, b := range []byte(tc.text) {
			if n, err := output.Write([]byte{b}); err != nil || n != 1 {
				t.Fatal("did not drain verifier output")
			}
		}
		var out storage.TaskOutcome
		err := output.apply(tc.exit, nil, &out)
		if (err == nil) != tc.ok {
			t.Errorf("exit %d, text %q, error %v", tc.exit, tc.text, err)
		}
		if !tc.ok {
			if out.Diagnostic != "" || out.Evidence != nil || out.Correction != nil || err != nil && strings.Contains(err.Error(), "private") {
				t.Error("invalid verifier output retained")
			}
			continue
		}
		if tc.text == "boundary_error" {
			if out.Diagnostic != tc.text || out.Evidence != nil {
				t.Error("code-only report changed")
			}
		} else if out.Diagnostic != "state_error" || out.Evidence == nil || !out.Evidence.Valid() {
			t.Error("missing structured failure")
		}
	}
}

func TestEvalFailureEvidenceRecall(t *testing.T) {
	const marker = "{{ELIDA_EVIDENCE}}"
	prior := &evalPrevious{Status: "failed", FailureCode: "test_failure", Diagnostic: "boundary_error", Revision: "private"}
	if _, err := recallArgs([]string{marker}, prior); err == nil {
		t.Fatal("invented an observation for a code-only failure")
	}
	prior.Evidence = &storage.FailureEvidence{Condition: "empty_input", Subject: "entry_count", Expected: "0", Observed: "1"}
	got, err := recallArgs([]string{"unchanged", "{{ELIDA_DIAGNOSTIC}}", marker}, prior)
	if err != nil || got[0] != "unchanged" || got[1] != "boundary_error" || got[2] != "With empty input, expected entry count 0 but observed 1." {
		t.Fatalf("%v %v", got, err)
	}
	prior.FailureCode = "tool_error"
	if _, err := recallArgs([]string{marker}, prior); err == nil {
		t.Fatal("used a tool failure")
	}
	prior.FailureCode = "test_failure"
	prior.Evidence.Observed = "private"
	if _, err := recallArgs([]string{marker}, prior); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("invalid stored observation leaked")
	}
}
