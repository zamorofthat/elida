package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

// These clients use the ordinary proxy, never a runner reservation. The
// governed pilot's one-call rule and fixed vocabulary must stay local to it.
func TestOrdinaryToolCalls(t *testing.T) {
	const openCall = `{"id":"call_1","type":"function","function":{"name":"search_repo","arguments":"{\"term\":\"paths\"}"}}`
	const openReply = `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` + openCall + `,{"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	const block = `{"type":"tool_use","name":"search_repo","id":"call_1","input":{"term":"paths"}}`
	const claudeReply = `{"type":"message","role":"assistant","content":[` + block + `,{"type":"tool_use","name":"read_file","id":"call_2","input":{}}],"stop_reason":"tool_use"}`
	const openStream = "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"search_repo","arguments":"{\"term\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"paths\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	const claudeStream = "event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"search_repo","input":{}}}` + "\n\n" +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"term\":\"paths\"}"}}` + "\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, mode := range []string{"off", "observe", "enforce"} {
		for _, tc := range []struct {
			name, api, reply string
			stream, blocked  bool
		}{
			{"parallel", "openai", openReply, false, false},
			{"parallel", "anthropic", claudeReply, false, false},
			{"stream", "openai", openStream, true, false},
			{"stream", "anthropic", claudeStream, true, false},
			{"policy", "openai", openReply, false, true},
		} {
			t.Run(mode+"/"+tc.api+"/"+tc.name, func(t *testing.T) {
				path := "/v1/chat/completions"
				body := `{"model":"demo","messages":[{"role":"user","content":"search"}],"tools":[{"type":"function","function":{"name":"search_repo","parameters":{"type":"object"}}},{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`
				if tc.api == "anthropic" {
					path = "/v1/messages"
					body = `{"model":"demo","max_tokens":128,"messages":[{"role":"user","content":"search"}],"tools":[{"name":"search_repo","input_schema":{"type":"object"}},{"name":"read_file","input_schema":{"type":"object"}}]}`
				}
				media := "application/json"
				if tc.stream {
					media = "text/event-stream"
					body = strings.Replace(body, "{", `{"stream":true,`, 1)
				}
				next := body
				if !tc.stream && !tc.blocked {
					// Return both results on the same session. The assistant calls
					// in history must not count again on the follow-up.
					history := `,{"role":"assistant","tool_calls":[` + openCall + `,{"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"found"},{"role":"tool","tool_call_id":"call_2","content":"ok"}`
					if tc.api == "anthropic" {
						history = `,{"role":"assistant","content":[` + block + `,{"type":"tool_use","name":"read_file","id":"call_2","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"found"},{"type":"tool_result","tool_use_id":"call_2","content":"ok"}]}`
					}
					next = strings.Replace(body, `],"tools":`, history+`],"tools":`, 1)
				}
				var seen atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, err := io.ReadAll(r.Body)
					want := body
					if seen.Add(1) == 2 {
						want = next
					}
					if err != nil || string(data) != want || r.URL.Path != path || r.Header.Get("X-Elida-Agent-Turn") != "" {
						t.Error("upstream request changed")
					}
					w.Header().Set("Content-Type", media)
					_, _ = io.WriteString(w, tc.reply)
				}))
				defer up.Close()
				p := newFailoverProxy(t, []failoverBackend{{name: "test", srv: up, cfg: config.BackendConfig{Default: true, Type: tc.api, URL: up.URL}}})
				p.config.AgentControls.Mode = mode
				p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "dev", Key: "test-key"}}}
				p.config.Session.Agreement.Mode = "enforce"
				p.manager.EnableTermsObservation()
				pc := policy.Config{Mode: "enforce", Enabled: true}
				if tc.blocked {
					pc.Rules = []policy.Rule{{Name: "deny", Type: policy.RuleTypeToolBlocked, Patterns: []string{"read_file"}, Action: "block"}}
				}
				p.policy = policy.NewEngine(pc)
				enableOrdinaryFixture(t, p, mode)
				for _, payload := range []string{body, next} {
					r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("X-Elida-API-Key", "test-key")
					r.Header.Set("X-Session-ID", "ordinary")
					w := serve(p, r)
					if tc.blocked {
						if w.Code != 403 || strings.Contains(w.Body.String(), "call_1") {
							t.Fatal("existing policy failed", w.Code)
						}
						break
					}
					if w.Code != 200 || w.Body.String() != tc.reply {
						t.Fatalf("tool reply changed: %d %q", w.Code, w.Body.String())
					}
				}
				s, ok := p.manager.Get(session.NamedSessionID("dev", "ordinary", ""))
				if !ok {
					t.Fatal("ordinary session missing")
				}
				counts := s.GetToolCallCounts()
				if counts["search_repo"] != 1 || !tc.stream && counts["read_file"] != 1 {
					t.Fatal("tool accounting changed", counts)
				}
			})
		}
	}
}

func enableOrdinaryFixture(t *testing.T, p *Proxy, mode string) {
	t.Helper()
	if mode != "off" {
		runs, err := p.manager.EnableAgentRuns()
		if err != nil {
			t.Fatal(err)
		}
		runs.TrackPolicy(p.policy)
		runs.SetEventSink(func([]session.AgentEvent) error { t.Fatal("ordinary tool reached pilot history"); return nil })
		if mode == "enforce" {
			if err = runs.EnableToolAuthorization(time.Minute); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Codex-style Responses clients also need their tool output to round-trip
// without a runner header or an explicitly named session.
func TestOrdinaryToolCallsResponses(t *testing.T) {
	const offer = `{"model":"demo","input":"find files","tools":[{"type":"function","name":"search_repo","parameters":{"type":"object"}}]}`
	const output = `{"model":"demo","previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"call_1","output":"found"}]}`
	const reply = `{"id":"resp_1","output":[{"type":"function_call","call_id":"call_1","name":"search_repo","arguments":"{}"}]}`
	for _, mode := range []string{"off", "observe", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			server, seen := replyingBackend(t, 200, "application/json", reply)
			p := newFailoverProxy(t, []failoverBackend{{name: "test", srv: server, cfg: config.BackendConfig{Default: true, Type: "openai", URL: server.URL}}})
			p.config.AgentControls.Mode = mode
			p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "dev", Key: "test-key"}}}
			p.config.Session.Agreement.Mode = "enforce"
			p.manager.EnableTermsObservation()
			p.policy = policy.NewEngine(policy.Config{Mode: "enforce", Enabled: true})
			enableOrdinaryFixture(t, p, mode)
			for i, body := range []string{offer, output} {
				r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Elida-API-Key", "test-key")
				w := serve(p, r)
				requests := seen()
				if w.Code != 200 || w.Body.String() != reply || len(requests) != i+1 || requests[i].body != body || requests[i].path != "/v1/responses" {
					t.Fatal("Responses tool round trip changed", i, w.Code)
				}
			}
		})
	}
}
