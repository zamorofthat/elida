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
	"elida/internal/session"
)

func TestAgentRunEndToEnd(t *testing.T) {
	dir, dirErr := os.MkdirTemp("/tmp", "elida-test-")
	if dirErr != nil {
		t.Fatal(dirErr)
	}
	defer os.RemoveAll(dir)
	t.Setenv("TEST_RUNNER", "runner-token")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Elida-Agent-Parent") != "" || r.Header.Get("X-Elida-API-Key") != "" || r.Header.Get("X-Session-ID") != "" {
			t.Error("private header reached provider")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer provider.Close()
	a := &app{cfg: config.DefaultConfig()}
	a.cfg.Backend = provider.URL
	a.cfg.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "dev", Key: "proxy-key"}}}
	a.cfg.AgentControls = config.AgentControlsConfig{Mode: "observe", Socket: filepath.Join(dir, "runner.sock"), Runners: []config.AgentRunner{
		{Name: "local", Client: "dev", TokenEnv: "TEST_RUNNER", Operators: []string{"alice"}, Profiles: []string{"supervisor"}},
	}}
	operator := enterpriseToken(t, a, "alice", "operator")
	a.initSessionStore()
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
	id := grant.JobID + ".first"
	r = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"test","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("X-Elida-API-Key", "proxy-key")
	r.Header.Set("X-Session-ID", id)
	r.Header.Set("X-Elida-Agent-Parent", "fake")
	w = httptest.NewRecorder()
	a.proxyHandler.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal("chat", w.Code)
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", a.cfg.AgentControls.Socket)
	}}}
	defer client.CloseIdleConnections()
	body := `{"job_id":"` + grant.JobID + `","ticket":"` + grant.Ticket + `","session_id":"` + id + `"}`
	r, err := http.NewRequestWithContext(t.Context(), "POST", "http://local/v1/nodes", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer runner-token")
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var root session.AgentRoot
	if resp.StatusCode != 201 || json.NewDecoder(resp.Body).Decode(&root) != nil || root.JobID != grant.JobID || root.NodeID == "" {
		t.Fatal("registration", resp.StatusCode)
	}
}
