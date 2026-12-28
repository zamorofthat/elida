package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

const catalogSchema = `{"type":"object","properties":{"id":{"type":"string","enum":["dependency-01"]}},"required":["id"],"additionalProperties":false}`
const catalogBody = `{"model":"gemma","messages":[{"role":"user","content":"read"}],"tools":[{"type":"function","function":{"name":"catalog_read","parameters":` + catalogSchema + `}}]}`

func startToolRun(t *testing.T, p *Proxy, path, body string) (*session.AgentRuns, session.NodeView, func(string, string) *http.Request) {
	t.Helper()
	p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "alice", Key: "alice-key"}}}
	p.config.AgentControls.Mode = "enforce"
	p.config.Session.Agreement.Mode = "enforce"
	p.manager.EnableTermsObservation()
	p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true}})
	runs, err := p.manager.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	runs.TrackPolicy(p.policy)
	runs.SetEventSink(func([]session.AgentEvent) error { return nil })
	if err = runs.EnableToolAuthorization(5 * time.Minute); err != nil {
		t.Fatal(err)
	}
	ticket, err := runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "op", Runner: "local", Client: "alice", Profile: "reader"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw := ticket.JobID + ".reader"
	request := func(payload, turn string) *http.Request {
		req := httptest.NewRequest("POST", path, strings.NewReader(payload))
		req.Header.Set("X-Session-ID", raw)
		req.Header.Set("X-Elida-API-Key", "alice-key")
		req.Header.Set("Content-Type", "application/json")
		if turn != "" {
			req.Header.Set("X-Elida-Agent-Turn", turn)
		}
		return req
	}
	if w := serve(p, request(body, "")); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	node, err := runs.RegisterNode(t.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{JobID: ticket.JobID, Ticket: ticket.Ticket, SessionID: raw})
	if err != nil || len(node.Permissions) != 1 {
		t.Fatalf("enforced bootstrap: %v, %v", err, node)
	}
	return runs, node, request
}

func TestToolTurnBinding(t *testing.T) {
	p, primary, _ := stickyPair(t)
	_, _, request := startToolRun(t, p, "/v1/chat/completions", catalogBody)
	for _, ref := range []string{"", "forged"} {
		if w := serve(p, request(catalogBody, ref)); w.Code != 403 || len(primary.seen()) != 1 {
			t.Fatalf("unbound request reached backend: %d", w.Code)
		}
	}
	for _, path := range []string{"/v1/tool-turns", "/v1/tool-operations/authorize", "/v1/tool-operations/receipt", "/v1/tool-operations/id"} {
		req := request(catalogBody, "")
		req.URL.Path = path
		if w := serve(p, req); w.Code != 404 {
			t.Errorf("public route %s got %d", path, w.Code)
		}
	}
}

func TestToolTurnDebugPrivacy(t *testing.T) {
	p, _, _ := stickyPair(t)
	p.config.AgentControls.Mode = "enforce"
	buf := captureLogs(t)
	sid := "alice:ar_test.worker"
	p.logResponse(sid, []byte("private-arguments"))
	p.logStreamingResponse(sid, []string{"data: private-text"}, true)
	p.logResponse("ordinary", []byte("ordinary-preview"))
	p.logResponse("ar_team:ordinary", []byte("named-preview"))
	if !strings.Contains(buf.String(), "named-preview") {
		t.Error("ordinary named client treated as an agent job")
	}
	if strings.Contains(buf.String(), "private-") || !strings.Contains(buf.String(), "ordinary-preview") {
		t.Fatal("incorrect debug preview scope")
	}
}

func TestToolTurnPrivateMetadata(t *testing.T) {
	p, _, _ := stickyPair(t)
	p.config.AgentControls.Mode = "enforce"
	s := session.NewSession("alice:ar_job.worker", "model", "")
	call := ToolCallInfo{Name: "name-marker", Type: "type-marker", ID: "id-marker", Arguments: `{"secret":"private-marker"}`}
	p.recordToolCall(s, call)
	p.recordToolCall(s, call)
	call.Name = "draft_create"
	call.Type = "function"
	call.ID = "second-marker"
	p.recordToolCall(s, call)
	snap := s.Snapshot()
	if snap.ToolCalls != 2 || snap.ToolCallCounts["draft_create"] != 1 || snap.ToolCallCounts["unknown"] != 1 {
		t.Fatal("unexpected private counts")
	}
	for _, tc := range snap.ToolCallHistory {
		if strings.Contains(tc.ToolType+tc.ToolName+tc.RequestID, "marker") || tc.RequestID == "" || len(tc.Arguments) > 0 {
			t.Fatal("untrusted tool metadata in history")
		}
	}
}
