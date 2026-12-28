//go:build unix

package runnerapi

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
	"elida/internal/toolauth"
)

func TestRunnerIsolation(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "elida-runner-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "runner.sock")
	m := session.NewManager(session.NewMemoryStore(), time.Hour)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{"local": "secret", "other": "another"}
	if err = os.Chmod(dir, 0750); err != nil {
		t.Fatal(err)
	}
	if _, err = Listen(socket, toolauth.Service{Runs: runs}, tokens); err == nil {
		t.Fatal("open directory")
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias")
	if err = os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err = Listen(filepath.Join(link, "runner.sock"), toolauth.Service{Runs: runs}, tokens); err == nil {
		t.Fatal("symlink accepted")
	}
	srv, err := Listen(socket, toolauth.Service{Runs: runs}, tokens)
	if err != nil {
		t.Fatal(err)
	}
	if fi, statErr := os.Stat(socket); statErr != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("socket permissions")
	}
	if _, err = Listen(socket, toolauth.Service{Runs: runs}, tokens); err == nil {
		t.Fatal("replaced socket")
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	defer func() {
		if stopErr := srv.Shutdown(t.Context()); stopErr != nil {
			t.Error(stopErr)
		}
		if serveErr := <-done; serveErr != nil {
			t.Error(serveErr)
		}
		if _, statErr := os.Stat(socket); !os.IsNotExist(statErr) {
			t.Error("socket left behind")
		}
	}()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	call := func(method, path, token, body string, want int) string {
		t.Helper()
		req, callErr := http.NewRequestWithContext(t.Context(), method, "http://local"+path, strings.NewReader(body))
		if callErr != nil {
			t.Fatal(callErr)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, callErr := client.Do(req)
		if callErr != nil {
			t.Fatal(callErr)
		}
		defer resp.Body.Close()
		b, callErr := io.ReadAll(resp.Body)
		if callErr != nil || resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s got %d, want %d", method, resp.StatusCode, want)
		}
		return string(b)
	}
	g, err := runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "ops", Runner: "local", Client: "dev", Profile: "supervisor"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw := g.JobID + ".worker"
	s, err := m.AcquireWithClient(session.NamedSessionID("dev", raw, ""), "model", "", "dev")
	if err != nil {
		t.Fatal(err)
	}
	s.TouchAndRecord(1, "model")
	if finish := s.BeginAgentChat(); finish != nil {
		finish(true)
	}
	body := `{"job_id":"` + g.JobID + `","ticket":"` + g.Ticket + `","session_id":"` + raw + `"}`
	for _, token := range []string{"", "operator", "admin-key", "proxy-key"} {
		call("POST", "/v1/nodes", token, body, 401)
	}
	call("POST", "/v1/nodes", "secret", strings.Replace(body, "{", `{"parent":"x",`, 1), 400)
	for _, invalid := range []string{
		`{"job_id":"job","session_id":"job.chat"}`,
		`{"job_id":"job","session_id":"job.chat","parent_id":"p"}`,
		`{"job_id":"job","ticket":"t"}`,
		`{"session_id":"job.chat","ticket":"t"}`,
		`{"job_id":"job","session_id":"job.chat","ticket":"t","parent_id":"p","profile":"reader"}`,
		`{"job_id":"job","session_id":"job.chat","ticket":"t","parent_id":null}`,
	} {
		call("POST", "/v1/nodes", "secret", invalid, 400)
	}
	call("POST", "/v1/nodes", "another", body, 404)
	got := call("POST", "/v1/nodes", "secret", body, 201)
	call("POST", "/v1/nodes", "secret", body, 404)
	lookup := "/v1/jobs/" + g.JobID + "/root"
	if call("GET", lookup, "another", "", 404) != call("GET", "/v1/jobs/missing/root", "another", "", 404) {
		t.Fatal("existence leak")
	}
	var root map[string]string
	if call("GET", lookup, "secret", "", 200) != got || json.Unmarshal([]byte(got), &root) != nil || len(root) != 2 || root["job_id"] != g.JobID || root["node_id"] == "" {
		t.Fatal("unexpected root fields")
	}
}
