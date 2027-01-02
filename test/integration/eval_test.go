package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"elida/internal/cli"
	"elida/internal/config"
	"elida/internal/session"
)

// Exercise setup, both launchers, the real proxy, history and second-run
// feedback. Only the test parent can close its own synthetic sessions.
func TestEvalCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses executable script fixtures")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires Python 3")
	}
	upstream := newFakeUpstream(t)
	dir := t.TempDir()
	e := &elidaProcess{proxy: freeAddr(t), control: freeAddr(t), log: filepath.Join(dir, "elida.log")}
	t.Setenv("ELIDA_HOME", dir)
	path := filepath.Join(dir, "config.yaml")
	raw := fmt.Sprintf("listen: %q\nbackend: %q\ncontrol: {enabled: true, listen: %q}\nstorage: {enabled: true, path: %q}\n", e.proxy, upstream.srv.URL, e.control, filepath.Join(dir, "history.db"))
	if err = os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, code := cli.Main([]string{"setup", "--eval", "--no-start"}, "test", &output, &output); code != 0 {
		t.Fatal(output.String())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	e.launch(t, dir, string(data))
	done := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, id, ok := strings.Cut(r.URL.Query().Get("id"), ":")
		if !ok || !session.SafeID(id) || (name != "claude-code" && name != "codex") {
			w.WriteHeader(400)
			return
		}
		req, reqErr := http.NewRequestWithContext(r.Context(), "POST", "http://"+e.control+"/control/sessions/"+name+":"+id+"/kill", nil)
		if reqErr != nil {
			w.WriteHeader(500)
			return
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Control.Auth.APIKey)
		res, sendErr := http.DefaultClient.Do(req)
		if sendErr != nil {
			w.WriteHeader(500)
			return
		}
		_ = res.Body.Close()
		w.WriteHeader(res.StatusCode)
	}))
	defer done.Close()
	const fixture = `
import json,os,sys,urllib.request
assert not os.getenv("ELIDA_CI_REPORTER_KEY") and not os.getenv("ELIDA_CONTROL_API_KEY")
if sys.argv[0].endswith("claude"):
    headers=dict(line.split(": ",1) for line in os.environ["ANTHROPIC_CUSTOM_HEADERS"].splitlines())
    base=os.environ["ANTHROPIC_BASE_URL"]
else:
    headers={"X-Elida-API-Key":os.environ["ELIDA_CODEX_PROXY_KEY"],"X-Session-ID":os.environ["ELIDA_CODEX_SESSION_ID"]}
    base=os.environ["TEST_PROXY"]
    assert base+"/v1" in " ".join(sys.argv)
payload=json.dumps({"model":"claude-test","messages":[{"role":"user","content":sys.argv[-1]}]}).encode()
req=urllib.request.Request(base+"/v1/messages",payload,headers={"Content-Type":"application/json",**headers})
with urllib.request.urlopen(req,timeout=5) as response:
    sid=response.headers["X-Session-ID"]
    response.read()
urllib.request.urlopen(os.environ["TEST_DONE"]+"?id="+sid,timeout=5).close()
with open("received","w") as f: f.write(sys.argv[-1])
`
	for _, tool := range []string{"claude", "codex"} {
		if err = os.WriteFile(filepath.Join(dir, tool), []byte("#!"+python+"\n"+fixture), 0700); err != nil {
			t.Fatal(err)
		}
		var earlier string
		for i := 0; i < 3; i++ {
			args := []string{"eval", "--task", "compile", "--model", "claude-test", "--agent-version", "1", "--revision", fmt.Sprintf("r%d", i), "--wait", "3s"}
			prompt := "private-task"
			var script string
			switch i {
			case 0:
				args = append(args, "--diagnostics")
				script = `import sys;print("boundary_error empty_input entry_count 0 1");sys.exit(1)`
			case 1:
				args = append(args, "--against", earlier, "--diagnostics")
				prompt += " {{ELIDA_PRIOR}} {{ELIDA_DIAGNOSTIC}} {{ELIDA_EVIDENCE}}"
				script = `assert open("received").read()=="private-task failed (test_failure) boundary_error With empty input, expected entry count 0 but observed 1.";print("adjust_bounds")`
			case 2:
				args = append(args, "--against", earlier)
				prompt += " {{ELIDA_CORRECTION}}"
				script = `assert open("received").read()=="private-task adjust_bounds"`
			}
			args = append(args, tool, prompt, "--", python, "-c", script)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "elida"), args...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "ELIDA_HOME=" + dir, "OPENAI_API_KEY=fixture", "TEST_PROXY=http://" + e.proxy, "TEST_DONE=" + done.URL, "ELIDA_CI_REPORTER_KEY=unrelated"}
			var diag bytes.Buffer
			cmd.Stderr = &diag
			out, runErr := cmd.Output()
			cancel()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != max(1-i, 0) || (i > 0 && runErr != nil) {
				t.Fatalf("%s run %d: %v %.240s", tool, i, runErr, diag.String())
			}
			var result struct {
				ID       string `json:"execution_id"`
				Status   string `json:"status"`
				Previous *struct {
					ID string `json:"execution_id"`
				} `json:"previous"`
				Recall bool `json:"recall_used"`
				Count  int  `json:"request_count"`
			}
			if json.Unmarshal(out, &result) != nil || result.Count != 1 || !session.SafeID(result.ID) || result.ID == earlier || strings.Contains(string(out), "private-task") || strings.Contains(string(out), cfg.Control.Auth.APIKey) {
				t.Fatal("missing run or unsafe output")
			}
			if i == 0 && (result.Status != "failed" || result.Previous != nil || result.Recall) || i > 0 && (result.Status != "passed" || result.Previous == nil || result.Previous.ID != earlier || !result.Recall) {
				t.Fatalf("unexpected verdict or prior attribution for %s run %d", tool, i)
			}
			if i == 0 && !bytes.Contains(out, []byte(`"diagnostic":"boundary_error"`)) || i == 1 && !bytes.Contains(out, []byte(`"action":"adjust_bounds"`)) {
				t.Fatal("missing diagnostic or correction")
			}
			earlier = result.ID
		}
	}
	if len(upstream.requests()) != 6 {
		t.Fatalf("wrong request count %d", len(upstream.requests()))
	}
}
