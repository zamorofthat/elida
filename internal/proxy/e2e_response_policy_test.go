package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
)

// Exercise both HTTP hops. A recorder alone cannot detect an upstream
// Content-Length that prevents the client reading a replacement error.
func TestE2EResponsePolicy(t *testing.T) {
	marker := policy.Rule{Name: "marker", Type: "content_match", Target: "response", Action: "block", Severity: "critical", Patterns: []string{"private_marker"}}
	tool := policy.Rule{Name: "tool", Type: "tool_blocked", Action: "block", Severity: "critical", Patterns: []string{"restricted_tool"}}
	entropy := policy.Rule{Name: "entropy", Type: "content_entropy", Target: "response", Action: "block", Severity: "critical", ThresholdFloat: 5.5, MinSamples: 100}
	toolTerminate := tool
	toolTerminate.Action = "terminate"
	const toolReply = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"restricted_tool","arguments":"{}"}}]}}]}`
	terminate := entropy
	terminate.Action = "terminate"
	requestOnly := entropy
	requestOnly.Target = "request"
	const restricted = `{"content":"private_marker"}`
	const call = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"restricted_"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"tool","arguments":"{}"}}]}}]}

data: [DONE]

`
	dense := "data: {\"text\":\"" + strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/", 12) + "\"}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name                    string
		failover, stream, audit bool
		rules                   []policy.Rule
		body                    string
		want                    int
		terminated              bool
	}{
		{name: "primary_block", rules: []policy.Rule{marker}, body: restricted, want: 403},
		{name: "fallback_block", failover: true, rules: []policy.Rule{marker}, body: restricted, want: 403},
		{name: "fallback_allowed", failover: true, rules: []policy.Rule{marker}, body: `{"content":"welcome"}`, want: 200},
		{name: "primary_tool_terminate", rules: []policy.Rule{toolTerminate}, body: toolReply, want: 403, terminated: true},
		{name: "fallback_split_tool", failover: true, stream: true, rules: []policy.Rule{tool}, body: call, want: 403},
		{name: "fallback_entropy", failover: true, stream: true, rules: []policy.Rule{entropy}, body: dense, want: 403},
		{name: "primary_entropy_terminate", stream: true, rules: []policy.Rule{terminate}, body: dense, want: 403, terminated: true},
		{name: "entropy_with_other_block_rule", stream: true, rules: []policy.Rule{marker, entropy}, body: dense, want: 403},
		{name: "entropy_audit", stream: true, audit: true, rules: []policy.Rule{entropy}, body: dense, want: 200},
		{name: "request_only_entropy", stream: true, rules: []policy.Rule{requestOnly}, body: dense, want: 200},
		{name: "below_entropy_threshold", stream: true, rules: []policy.Rule{entropy}, body: "data: " + strings.Repeat("a", 256) + "\n\n", want: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct := "application/json"
			if tc.stream {
				ct = "text/event-stream"
			}
			primaryStatus, primaryBody := 200, tc.body
			if tc.failover {
				primaryStatus, primaryBody = 500, `{"error":"primary unavailable"}`
			}
			primary, first := recordingBackendWithType(t, primaryStatus, ct, primaryBody)
			backup, second := recordingBackendWithType(t, 200, ct, tc.body)
			p := newFailoverProxy(t, []failoverBackend{
				{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
				{name: "backup", srv: backup, cfg: config.BackendConfig{URL: backup.URL, Type: "openai", Model: "backup-model"}},
			})
			mode := "enforce"
			if tc.audit {
				mode = "audit"
			}
			p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: mode, Rules: tc.rules})
			p.config.Policy.Streaming.Mode = "chunked"
			server := httptest.NewServer(p)
			defer server.Close()
			client := server.Client()
			client.Timeout = 5 * time.Second
			payload := fmt.Sprintf(`{"model":"gemma","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, tc.stream)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-ID", "e2e-policy")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("incomplete HTTP response: %v", err)
			}
			wantBackup := 0
			if tc.failover {
				wantBackup = 1
			}
			if len(first()) != 1 || len(second()) != wantBackup {
				t.Fatalf("primary/backup requests = %d/%d", len(first()), len(second()))
			}
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == 200 {
				if string(body) != tc.body || resp.Header.Get("X-Elida-Blocked") != "" {
					t.Fatal("allowed response changed")
				}
				return
			}
			var result struct {
				Error      string `json:"error"`
				Terminated bool   `json:"session_terminated"`
			}
			if err := json.Unmarshal(body, &result); err != nil {
				t.Fatalf("expected one complete JSON error with no stream bytes: %v", err)
			}
			if resp.Header.Get("X-Elida-Blocked") != "true" || result.Error != "response_blocked" || result.Terminated != tc.terminated {
				t.Fatalf("wrong block response: %s", body)
			}
		})
	}
}
