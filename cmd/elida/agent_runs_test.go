//go:build unix

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/toolauth"
	"elida/internal/toolrunner"
)

func TestAgentRunEndToEnd(t *testing.T) {
	for _, mode := range []string{"observe", "enforce"} {
		t.Run(mode, func(t *testing.T) { agentRunEndToEnd(t, mode) })
	}
}

func agentRunEndToEnd(t *testing.T, mode string) {
	dir, dirErr := os.MkdirTemp("/tmp", "elida-test-")
	if dirErr != nil {
		t.Fatal(dirErr)
	}
	defer os.RemoveAll(dir)
	t.Setenv("TEST_RUNNER", "runner-token")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Elida-Agent-Turn") != "" || r.Header.Get("X-Elida-Agent-Parent") != "" || r.Header.Get("X-Elida-API-Key") != "" || r.Header.Get("X-Session-ID") != "" {
			t.Error("private header reached provider")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"verified_call","type":"function","function":{"name":"catalog_read","arguments":"{\"id\":\"dependency-01\"}"}}]},"finish_reason":"tool_calls"}]}`)
	}))
	defer provider.Close()
	a := &app{cfg: config.DefaultConfig()}
	a.cfg.Backend = provider.URL
	a.cfg.Session.Agreement.Mode = "enforce"
	a.cfg.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "dev", Key: "proxy-key"}}}
	a.cfg.WebSocket.Enabled = false
	a.cfg.Policy.Enabled = true
	a.cfg.Storage.Enabled = true
	a.cfg.Policy.Mode = "enforce"
	a.cfg.AgentControls = config.AgentControlsConfig{Mode: mode, Socket: filepath.Join(dir, "runner.sock"), Runners: []config.AgentRunner{
		{Name: "local", Client: "dev", TokenEnv: "TEST_RUNNER", Operators: []string{"alice"}, Profiles: []string{"supervisor"}},
	}}
	operator := enterpriseToken(t, a, "alice", "operator")
	a.initSessionStore()
	a.cfg.Storage.Path = filepath.Join(dir, "runs.db")
	a.initSQLiteStorage()
	defer func() { _ = a.sqliteStore.Close() }()
	a.policyEngine = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", RiskLadder: policy.RiskLadderConfig{Enabled: true}})
	defer a.shutdownToolLane(t.Context())
	a.initProxy()
	a.cfg.TLS = config.TLSConfig{Enabled: true, CertFile: filepath.Join(dir, "missing.pem"), KeyFile: filepath.Join(dir, "missing.key")}
	if err := a.initListeners(); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatal("invalid TLS configuration did not stop startup", err)
	}
	if _, err := os.Lstat(a.cfg.AgentControls.Socket); !os.IsNotExist(err) {
		t.Fatal("failed startup left a runner socket", err)
	}
	a.cfg.TLS.AutoCert = true
	if err := a.initListeners(); err != nil {
		t.Fatal(err)
	}
	if a.proxyServer.TLSConfig == nil {
		t.Fatal("proxy lost TLS on retry")
	}
	a.initControlAPI()
	defer a.controlHandler.StopStreams()
	go func() {
		if err := a.runnerServer.Serve(); err != nil {
			t.Error(err)
		}
	}()
	defer func() {
		if err := a.runnerServer.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	r := httptest.NewRequest("POST", "/control/agent-runs", strings.NewReader(`{"runner":"local","profile":"supervisor"}`))
	r.Header.Set("Authorization", "Bearer "+operator)
	w := httptest.NewRecorder()
	a.controlHandler.ServeHTTP(w, r)
	var grant session.AgentTicket
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &grant) != nil {
		t.Fatal("ticket issuance", w.Code)
	}

	chat := func(id, model, tools string) {
		t.Helper()
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"tools":[` + tools + `]}`
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("X-Elida-API-Key", "proxy-key")
		req.Header.Set("X-Session-ID", id)
		req.Header.Set("X-Elida-Agent-Parent", "fake")
		rec := httptest.NewRecorder()
		a.proxyHandler.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatal("chat", rec.Code)
		}
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", a.cfg.AgentControls.Socket)
	}}}
	defer client.CloseIdleConnections()
	register := func(token, payload string, want int) string {
		t.Helper()
		req, requestErr := http.NewRequestWithContext(t.Context(), "POST", "http://local/v1/nodes", strings.NewReader(payload))
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		reply, callErr := client.Do(req)
		if callErr != nil {
			t.Fatal(callErr)
		}
		defer reply.Body.Close()
		if reply.StatusCode != want {
			t.Fatalf("registration got %d want %d", reply.StatusCode, want)
		}
		if want != 201 {
			return ""
		}
		var node map[string]string
		if json.NewDecoder(reply.Body).Decode(&node) != nil || len(node) != 2 || node["job_id"] != grant.JobID || node["node_id"] == "" {
			t.Fatal("registration response")
		}
		return node["node_id"]
	}

	const read = `{"type":"function","function":{"name":"catalog_read","parameters":{
		"type":"object","properties":{"id":{"type":"string","enum":["dependency-01"]}},
		"required":["id"],"additionalProperties":false}}}`
	const write = `{"type":"function","function":{"name":"draft_create","parameters":{
		"type":"object","properties":{
			"template":{"type":"string","enum":["dependency-review-v1"]},
			"target":{"type":"string","enum":["local-drafts"]}},
		"required":["template","target"],"additionalProperties":false}}}`
	id := grant.JobID + ".first"
	chat(id, "test", read+","+write)
	body := `{"job_id":"` + grant.JobID + `","ticket":"` + grant.Ticket + `","session_id":"` + id + `"}`
	register("runner-token", `{"profile":"writer",`+body[1:], 404)
	root := register("runner-token", body, 201)

	// A different model and reordered keys still describe the same read operation.
	childID := grant.JobID + ".research"
	chat(childID, "small", `{"type":"function","function":{"name":"catalog_read","parameters":{
		"required":["id"],"additionalProperties":false,
		"properties":{"id":{"enum":["dependency-01"],"type":"string"}},"type":"object"}}}`)
	childBody := `{"job_id":"` + grant.JobID + `","session_id":"` + childID + `","parent_id":"` + root + `","profile":"researcher"}`
	register("proxy-key", childBody, 401)
	for _, extra := range []string{`"client":"dev"`, `"depth":0`, `"profile":"writer"`, `"ticket":"other"`, `"ticket":null`, `"root_id":"fake"`} {
		register("runner-token", "{"+extra+","+childBody[1:], 400)
	}
	child := register("runner-token", childBody, 201)
	if child == root || register("runner-token", childBody, 201) != child {
		t.Fatal("child retry changed identity")
	}
	r = httptest.NewRequest("GET", "/control/agent-runs/"+grant.JobID, nil)
	r.Header.Set("Authorization", "Bearer "+operator)
	w = httptest.NewRecorder()
	a.controlHandler.ServeHTTP(w, r)
	var tree session.RunView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &tree) != nil || len(tree.Nodes) != 2 {
		t.Fatal("redacted tree", w.Code)
	}
	first, second := tree.Nodes[0], tree.Nodes[1]
	if string(first.NodeID) != root || string(second.NodeID) != child || second.ParentID != first.NodeID || first.Allowed != 1 {
		t.Fatal("tree identity or retry count")
	}
	if len(first.Permissions) != 2 || !first.Permissions[1].ReviewRequired || len(second.Permissions) != 1 || second.Permissions[0].Tool != "catalog.read" {
		t.Fatal("unexpected permissions")
	}

	wantEvents := "registered,closed"
	if mode == "enforce" {
		const path = "/v1/chat/completions"
		payload := `{"model":"small","messages":[{"role":"user","content":"read"}],"tools":[` + read + `]}`
		reads := 0
		runner := toolrunner.New(a.cfg.AgentControls.Socket, "runner-token", grant.JobID, second.NodeID, func(_ context.Context, item string) error {
			if item != "dependency-01" {
				t.Fatal("unexpected item")
			}
			reads++
			return nil
		})
		for i := range 3 {
			turn, reserveErr := runner.Reserve(t.Context(), path, []byte(payload))
			if reserveErr != nil {
				t.Fatal("reserve", reserveErr)
			}
			req := httptest.NewRequest("POST", path, strings.NewReader(payload))
			req.Header.Set("X-Session-ID", childID)
			req.Header.Set("X-Elida-API-Key", "proxy-key")
			req.Header.Set("X-Elida-Agent-Turn", turn.TurnID)
			rec := httptest.NewRecorder()
			a.proxyHandler.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatal("governed chat", rec.Code)
			}
			if i == 2 {
				sid := session.NamedSessionID("dev", childID, "")
				a.policyEngine.AddExternalRiskPoints(sid, 100, "late finding")
				if !a.policyEngine.ShouldBlockByRisk(sid) {
					t.Fatal("expected a live block")
				}
			}
			_, dispatchErr := runner.Dispatch(t.Context(), toolauth.NewRead(grant.JobID, second.NodeID, turn.TurnID, "verified_call"))
			if (dispatchErr == nil) != (i < 2) || reads != min(i+1, 2) {
				t.Fatalf("turn %d got %d reads, err %v", i, reads, dispatchErr)
			}
		}
		wantEvents = "registered," + strings.Repeat("read_intent,read_authorized,read_succeeded,", 2) + "read_intent,read_denied,closed"
	}
	// An audit interval invalidates existing bindings even with no intervening chats.
	a.policyEngine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
	register("runner-token", childBody, 201)
	a.policyEngine.ReloadConfig(policy.Config{Enabled: true, Mode: "audit"})
	a.policyEngine.ReloadConfig(policy.Config{Enabled: true, Mode: "enforce"})
	register("runner-token", childBody, 404)
	var kinds string
	if err := a.sqliteStore.DB().QueryRow(`SELECT group_concat(kind, ',' ORDER BY sequence)
		FROM agent_events WHERE job_id=? AND root_id=? AND node_id=? AND parent_id=?`,
		grant.JobID, root, child, root).Scan(&kinds); err != nil || kinds != wantEvents {
		t.Errorf("events %s, want %s, error %v", kinds, wantEvents, err)
	}
	var reason string
	if err := a.sqliteStore.DB().QueryRow(`SELECT reason FROM agent_events
		WHERE job_id=? AND node_id=? AND kind='closed'`, grant.JobID, root).Scan(&reason); err != nil || reason != "policy_downgrade" {
		t.Fatal("root policy downgrade absent from history", err)
	}
}
