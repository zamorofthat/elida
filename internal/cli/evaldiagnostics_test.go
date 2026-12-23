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
		{"private", "1"}, {"", "1"}, {"boundary_error\nprivate", "1"}, {"boundary_error", "0"}, {"adjust_bounds", "0"}, {"passed", "1"}, {"boundary_error", "2"}, {strings.Repeat("private", 1024), "1"},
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
	for _, kind := range []string{"valid", "expired", "reused", "other-task", "other-client", "failover", "out-of-order", "wrong-action", "no-marker"} {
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
	for _, value := range []string{"passed", "passed\r\n", "boundary_error\n", "passed\n\n", "private", strings.Repeat("a", 65)} {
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
	for _, marker := range []string{"{{ELIDA_DIAGNOSTIC}}", "{{ELIDA_CORRECTION}}"} {
		for _, prev := range []*evalPrevious{nil, {Status: "passed", Correction: &storage.Correction{Action: "private"}}, {Status: "failed", FailureCode: "test_failure", Diagnostic: "private"}} {
			if _, err := recallArgs([]string{marker}, prev); err == nil {
				t.Fatal("missing or untrusted data interpolated")
			}
		}
	}
}
