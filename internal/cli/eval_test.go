package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
)

func TestSetupEval(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	var out bytes.Buffer
	setup := func(flags ...string) string {
		t.Helper()
		_, code := Main(append([]string{"setup", "--no-start"}, flags...), "test", &out, &out)
		if code != 0 {
			t.Fatal(out.String())
		}
		raw, err := os.ReadFile(h.ConfigPath())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if strings.Contains(setup(), "outcome_reporters") {
		t.Fatal("reporting must be opt-in")
	}
	first := setup("--eval")
	if setup("--eval") != first {
		t.Fatal("repeat setup changed keys")
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil || !cfg.Control.Auth.Enabled || len(cfg.Control.OutcomeReporters) != 2 {
		t.Fatal("missing control auth or reporters")
	}
	keys := map[string]bool{}
	for _, key := range []string{cfg.Control.Auth.APIKey, namedKey(cfg, "claude-code"), namedKey(cfg, "codex"), cfg.Control.OutcomeReporters[0].Key, cfg.Control.OutcomeReporters[1].Key} {
		if len(key) != 64 || keys[key] || strings.Contains(out.String(), key) {
			t.Fatal("missing, repeated or disclosed credentials")
		}
		keys[key] = true
	}
	for _, name := range []string{"claude-code", "codex"} {
		found := false
		for _, r := range cfg.Control.OutcomeReporters {
			if r.Client == name && r.Name == "eval" {
				found = true
			}
		}
		if !found {
			t.Fatal(name)
		}
	}
}

func TestSetupEvalPreservesConfig(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	t.Setenv("ADMIN_FOR_TEST", "private-admin")
	for _, tc := range []struct {
		control string
		storage bool
		want    int
	}{
		{"127.0.0.1:9421", true, 0}, {"0.0.0.0:9421", true, 1}, {"127.0.0.1:9421", false, 1},
	} {
		raw := fmt.Sprintf("listen: 127.0.0.1:8421\ncontrol:\n  enabled: true\n  listen: %s\n  auth: {enabled: true, api_key: \"\x24{ADMIN_FOR_TEST}\"}\nstorage: {enabled: %t}\n", tc.control, tc.storage)
		if err := os.WriteFile(h.ConfigPath(), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, code := Main([]string{"setup", "--eval", "--no-start"}, "test", &buf, &buf)
		after, err := os.ReadFile(h.ConfigPath())
		if code != tc.want || err != nil || strings.Contains(string(after), "private-admin") || !strings.Contains(string(after), "ADMIN_FOR_TEST") || code != 0 && string(after) != raw {
			t.Fatalf("unsafe setup, exit %d", code)
		}
	}
}

// Run a real child to check exit-code handling, argument boundaries and credential isolation.
func TestEvalVerifierHelper(t *testing.T) {
	if os.Getenv("TEST_CLI_CHECK") != "yes" {
		return
	}
	for _, name := range []string{"ELIDA_CI_REPORTER_KEY", "ELIDA_CONTROL_API_KEY", "ELIDA_REVIEWER_KEY", "OPENAI_API_KEY", "ANTHROPIC_CUSTOM_HEADERS", "ALIAS_FOR_REPORTER"} {
		if os.Getenv(name) != "" {
			os.Exit(21)
		}
	}
	if os.Args[len(os.Args)-1] != "one argument" {
		os.Exit(22)
	}
	fmt.Println("PRIVATE_VERIFIER_OUTPUT")
	if os.Getenv("TEST_CLI_FAIL") == "1" {
		os.Exit(8)
	}
	os.Exit(0)
}

func TestEvalCI(t *testing.T) {
	clearElidaEnv(t)
	for _, tc := range []struct {
		fail, status, reason string
		code                 int
	}{
		{"0", "passed", "", 0}, {"1", "failed", "test_failure", 1},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Setenv("TEST_CLI_CHECK", "yes")
			t.Setenv("TEST_CLI_FAIL", tc.fail)
			t.Setenv("ELIDA_CI_REPORTER_KEY", "report-key")
			t.Setenv("ALIAS_FOR_REPORTER", "report-key")
			t.Setenv("ELIDA_CONTROL_API_KEY", "admin-key")
			t.Setenv("ELIDA_REVIEWER_KEY", "review-key")
			t.Setenv("OPENAI_API_KEY", "upstream")
			t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "secret")
			const stamp = "2026-12-23T01:02:03.123456789Z"
			var posted map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer report-key" || r.URL.Path != "/control/outcomes" {
					t.Error("wrong scope")
					w.WriteHeader(401)
					return
				}
				id := r.URL.Query().Get("execution_id")
				var outcome any
				if r.Method == "POST" {
					if json.NewDecoder(r.Body).Decode(&posted) != nil || posted["execution_id"] != "run-2" || posted["start_time"] != stamp || posted["task_id"] != "build" || posted["config_version"] != "r2" || posted["agent_version"] != "1" || posted["status"] != tc.status || posted["trial"] != nil {
						t.Error("incorrect verdict")
					}
					if tc.reason != "" && posted["failure_code"] != tc.reason {
						t.Error("missing failure code")
					}
					id = "run-2"
					outcome = posted
					w.WriteHeader(201)
				} else if id == "run-1" {
					outcome = map[string]string{"task_id": "build", "agent": "codex", "agent_version": "1", "model": "model-v1", "config_version": "r1", "evaluator_version": "tests-v1", "status": "failed", "failure_code": "test_failure"}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"client": "team", "evaluator": "ci", "execution_id": id, "start_time": stamp, "outcome": outcome, "state": "completed", "request_count": 2, "tokens_in": 25, "tokens_out": 8})
			}))
			defer srv.Close()
			addr, _ := url.Parse(srv.URL)
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			var out, diag bytes.Buffer
			_, code := Main([]string{"eval", "--port", addr.Port(), "--execution", "run-2", "--start-time", stamp, "--against", "run-1", "--task", "build", "--model", "model-v1", "--revision", "r2", "--agent-version", "1", "--evaluator-version", "tests-v1", "--wait", "0", "codex", "--", bin, "-test.run=^TestEvalVerifierHelper$", "--", "one argument"}, "test", &out, &diag)
			if code != tc.code || posted == nil {
				t.Fatalf("exit %d: %s", code, diag.String())
			}
			var result struct {
				Status   string `json:"status"`
				Previous struct {
					Status string `json:"status"`
				} `json:"previous"`
			}
			if json.Unmarshal(out.Bytes(), &result) != nil || result.Status != tc.status || result.Previous.Status != "failed" || strings.Contains(out.String(), "PRIVATE_") || strings.Contains(out.String(), "report-key") {
				t.Fatalf("bad summary %s", out.String())
			}
		})
	}
}

func TestEvalRejectsUnsafeOrUnavailableEvidence(t *testing.T) {
	clearElidaEnv(t)
	t.Setenv("ELIDA_CI_REPORTER_KEY", "secret")
	for _, kind := range []string{"redirect", "missing", "unverified", "mismatch", "evaluated", "wrong-task", "bad-label", "no-check", "changed-client", "changed-evaluator", "changed-start"} {
		t.Run(kind, func(t *testing.T) {
			check := filepath.Join(t.TempDir(), "ran")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/control/outcomes" || kind == "bad-label" || kind == "no-check" {
					t.Error("unexpected request")
					w.WriteHeader(400)
					return
				}
				id := r.URL.Query().Get("execution_id")
				switch kind {
				case "redirect":
					http.Redirect(w, r, "/forbidden", http.StatusFound)
					return
				case "missing":
					http.Error(w, "PRIVATE_ERROR", 404)
					return
				case "mismatch":
					id = "another"
				}
				var verdict any
				if kind == "evaluated" || kind == "wrong-task" && id == "old" {
					verdict = map[string]string{"task_id": "different", "status": "passed"}
				}
				client, evaluator := "team", "ci"
				if id == "old" && (kind == "changed-client" || kind == "changed-evaluator") {
					verdict = map[string]string{"task_id": "build", "agent": "codex", "agent_version": "1", "config_version": "v1", "model": "m", "evaluator_version": "exit-v1", "status": "passed"}
					if kind == "changed-client" {
						client = "other"
					} else {
						evaluator = "other"
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"execution_id": id, "client": client, "evaluator": evaluator, "state": "completed", "request_count": 1, "start_time": "2026-12-23T01:02:03Z", "has_failover": kind == "unverified", "outcome": verdict})
			}))
			defer srv.Close()
			addr, _ := url.Parse(srv.URL)
			args := []string{"eval", "--port", addr.Port(), "--execution", "new", "--wait", "0", "--task", "build", "--model", "m", "--agent-version", "1", "--revision", "v2"}
			if kind == "bad-label" {
				args = append(args, "--task", "bad label")
			}
			if kind == "changed-start" {
				args = append(args, "--start-time", "2026-12-23T00:02:03Z")
			}
			if kind == "wrong-task" || kind == "changed-client" || kind == "changed-evaluator" {
				args = append(args, "--against", "old")
			}
			args = append(args, "codex", "--")
			if kind != "no-check" {
				args = append(args, "touch", check)
			}
			var out, diag bytes.Buffer
			_, code := Main(args, "test", &out, &diag)
			if code != 2 || out.Len() != 0 || strings.Contains(diag.String(), "PRIVATE") || strings.Contains(diag.String(), "secret") {
				t.Fatalf("exit %d %s", code, diag.String())
			}
			if _, err := os.Stat(check); !os.IsNotExist(err) {
				t.Error("verifier should not run")
			}
		})
	}
}
func TestEvalAgentHeaders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	t.Setenv("OPENAI_API_KEY", "provider")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Session-ID: old\nX-Other: keep")
	t.Setenv("ELIDA_REVIEWER_KEY", "review")
	t.Setenv("ELIDA_CI_REPORTER_KEY", "other-key")
	t.Setenv("PATH", h.Dir)
	var out bytes.Buffer
	_, code := Main([]string{"setup", "--eval", "--no-start"}, "test", &out, &out)
	if code != 0 {
		t.Fatal(out.String())
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex"} {
		script := `#!/bin/sh
[ -z "$ELIDA_REVIEWER_KEY$ELIDA_CI_REPORTER_KEY" ] || exit 9
printf '%s\n' "$ANTHROPIC_CUSTOM_HEADERS" "$ELIDA_CODEX_SESSION_ID"`
		if err = os.WriteFile(filepath.Join(h.Dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		cmd, err := evalClientCommand(t.Context(), cfg, name, nil, "exec-123")
		if err != nil {
			t.Fatal(err)
		}
		data, err := cmd.Output()
		if err != nil || !bytes.Contains(data, []byte("exec-123")) || name == "claude" && (bytes.Contains(data, []byte("old")) || !bytes.Contains(data, []byte("X-Other: keep"))) {
			t.Fatalf("bad launch of %s, %v", name, err)
		}
	}
}

func TestEvalRecall(t *testing.T) {
	args := []string{"-p", "Prior: {{ELIDA_PRIOR}}"}
	if _, err := recallArgs(args, nil); err == nil {
		t.Fatal("accepted missing baseline")
	}
	prev := &evalPrevious{Status: "failed", FailureCode: "test_failure", ExecutionID: "do-not-include", Revision: "private-revision"}
	given, err := recallArgs(args, prev)
	if err != nil || given[1] != "Prior: failed (test_failure)" || args[1] != "Prior: {{ELIDA_PRIOR}}" {
		t.Fatalf("bad recall %v %v", given, err)
	}
	prev.FailureCode = "PRIVATE_TEXT"
	if _, err = recallArgs(args, prev); err == nil {
		t.Fatal("forwarded arbitrary text")
	}
}

func TestEvalMissingVerifierDoesNotLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixture")
	}
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	var out bytes.Buffer
	if _, code := Main([]string{"setup", "--eval", "--no-start"}, "test", &out, &out); code != 0 {
		t.Fatal(out.String())
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(h.Dir, "ran")
	t.Setenv("PATH", h.Dir)
	t.Setenv("MARKER", marker)
	if err = os.WriteFile(filepath.Join(h.Dir, "claude"), []byte("#!/bin/sh\n: > \"$MARKER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	o := evalOptions{execution: "first", timeout: time.Second, check: []string{filepath.Join(h.Dir, "nonexistent")}}
	o.outcome.Agent = "claude"
	if _, err = o.runCommands(cfg, true, nil, nil, &out); err == nil {
		t.Fatal("missing verifier accepted")
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ran agent before checking verifier")
	}
}
