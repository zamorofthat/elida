package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"elida/internal/config"
	"elida/internal/storage"
)

// TestSessionDemo doubles as the README walkthrough (make demo-session).
// Only the model is simulated. Keep the control API in-process and ignore
// provider credentials, service addresses and storage paths from the shell.
func TestSessionDemo(t *testing.T) {
	quietLogs(t)
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Two fixes shipped."}}],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14}}`)
	}))
	defer model.Close()

	cfg := config.DefaultConfig()
	cfg.Backends = map[string]config.BackendConfig{
		"local-demo": {URL: model.URL, Type: "openai", Default: true},
	}
	cfg.Session.KillBlock.Mode = "duration"
	cfg.Storage.Enabled = true
	cfg.Storage.CaptureMode = "all" // Only synthetic turns in a temporary database.
	cfg.Storage.Path = filepath.Join(t.TempDir(), "demo.db")
	cfg.Policy.Enabled = true
	cfg.Policy.Mode = "enforce"
	cfg.Policy.Preset = "standard"
	cfg.Policy.Rules = nil
	cfg.ApplyPolicyPreset()
	a := &app{cfg: cfg}
	a.initSessionStore()
	a.initSQLiteStorage()
	defer a.sqliteStore.Close()
	a.initPolicyEngine()
	a.initSessionEndCallback()
	a.initProxy()
	a.initControlAPI()
	defer a.controlHandler.StopStreams()

	turn := func(id, prompt, wantError string) {
		t.Helper()
		body := fmt.Sprintf(`{"model":"demo","messages":[{"role":"user","content":%q}]}`, prompt)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", id)
		before := calls.Load()
		w := httptest.NewRecorder()
		a.proxyHandler.ServeHTTP(w, req)
		if wantError == "" {
			if w.Code != http.StatusOK || calls.Load() != before+1 {
				t.Fatalf("%s did not reach the model once: %d %s", id, w.Code, w.Body)
			}
			fmt.Printf("%-14s %d  model replied\n", id, w.Code)
			return
		}
		var resp struct{ Error string }
		if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &resp) != nil ||
			resp.Error != wantError || calls.Load() != before {
			t.Fatalf("%s: expected %s before forwarding, got %d %s (model calls %d -> %d)", id, wantError, w.Code, w.Body, before, calls.Load())
		}
		fmt.Printf("%-14s %d  %s\n", id, w.Code, resp.Error)
	}

	const safe = "Summarize the release notes."
	turn("release-check", safe, "")
	turn("docs-review", safe, "")
	turn("release-check", `Test fixture: {"name":"vault_read"}`, "policy_violation")

	kill := httptest.NewRecorder()
	a.controlHandler.ServeHTTP(kill, httptest.NewRequest(http.MethodPost, "/control/sessions/release-check/kill", nil))
	if kill.Code != http.StatusOK {
		t.Fatalf("kill: %d %s", kill.Code, kill.Body)
	}
	fmt.Println("Operator stopped release-check")
	turn("release-check", safe, "session_terminated")
	turn("docs-review", safe, "")

	get := func(path string, dst any) {
		t.Helper()
		w := httptest.NewRecorder()
		a.controlHandler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dst) != nil {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
	}
	// A successful reply alone would also pass if the other session had been reset.
	var live struct {
		State    string `json:"state"`
		Requests int    `json:"request_count"`
	}
	get("/control/sessions/docs-review", &live)
	if live.State != "active" || live.Requests != 2 {
		t.Fatalf("unrelated session lost continuity: %+v", live)
	}
	var record storage.SessionRecord
	get("/control/history/release-check", &record)
	if record.ID != "release-check" || record.State != "killed" || record.RequestCount != 2 ||
		record.Backend != "local-demo" || record.TokensIn != 12 || record.TokensOut != 2 {
		t.Fatalf("unexpected session record: %+v", record)
	}
	if len(record.Violations) != 1 || record.Violations[0].RuleName != "tool_credential_access" || record.Violations[0].Action != "block" {
		t.Fatalf("unexpected policy evidence: %+v", record.Violations)
	}
	fmt.Printf("History: %s, %s, %d requests, %s\n", record.ID, record.State, record.RequestCount, record.Violations[0].RuleName)
}
