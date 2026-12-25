package fleet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	alphaToken   = "alpha-secret-0123456789abcdef0123456789abcdef"
	betaToken    = "beta-secret-0123456789abcdef0123456789abcdef"
	openAlpha    = `{"id":"alpha","revision":1,"suspended":false,"allowed_models":["org/model:1"]}`
	suspendAlpha = `{"id":"alpha","revision":2,"suspended":true,"allowed_models":[]}`
	helloAlpha   = `{"id":"alpha","applied_revision":0}`
)

func managerConfig(t *testing.T) Config {
	t.Helper()
	t.Setenv("ALPHA_TOKEN", alphaToken)
	t.Setenv("BETA_TOKEN", betaToken)
	return Config{
		Agents:    []AgentConfig{{"alpha", "ALPHA_TOKEN"}, {"beta", "BETA_TOKEN"}},
		StateFile: filepath.Join(t.TempDir(), "fleet.json"),
	}
}

func agentConfig(origin string) Config {
	return Config{ID: "alpha", TokenEnv: "ALPHA_TOKEN", ManagerURL: origin}
}

func mustNew(t *testing.T, c Config) *Fleet {
	t.Helper()
	f, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func call(t *testing.T, handler http.HandlerFunc, method, path, body, key string, want int) string {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	handler(w, req)
	got := w.Body.String()
	if w.Code != want || strings.Contains(got, alphaToken) || strings.Contains(got, betaToken) || strings.Contains(got, "TOKEN") {
		t.Fatalf("%s %s expected %d, got %d or leaked a credential", method, path, want, w.Code)
	}
	return got
}

func list(t *testing.T, f *Fleet) []status {
	t.Helper()
	var result struct {
		Agents []status `json:"agents"`
	}
	body := call(t, f.ServeAdmin, "GET", adminPath, "", "", 200)
	if err := json.Unmarshal([]byte(body), &result); err != nil || len(result.Agents) != 2 {
		t.Fatalf("invalid roster %s", body)
	}
	return result.Agents
}

func TestDisabled(t *testing.T) {
	f := mustNew(t, Config{})
	f.Run(t.Context())
	if !f.Allow("") {
		t.Fatal("disabled fleet must allow local inference")
	}
	call(t, f.ServeAdmin, "GET", adminPath, "", "", 404)
	call(t, f.ServeSync, "POST", syncPath, helloAlpha, alphaToken, 404)
}

func TestConfig(t *testing.T) {
	c := managerConfig(t)
	a := agentConfig("https://manager.example/")
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.ValidateAdminToken(betaToken) == nil || a.ValidateAdminToken(alphaToken) == nil || c.ValidateAdminToken("operator") != nil {
		t.Fatal("operator credential must be distinct from every agent token")
	}
	for _, bad := range []Config{
		{Agents: c.Agents}, {StateFile: c.StateFile}, {ID: "alpha"},
		{Agents: c.Agents, StateFile: c.StateFile, ManagerURL: a.ManagerURL},
		{Agents: []AgentConfig{{"alpha", "ALPHA_TOKEN"}, {"alpha", "BETA_TOKEN"}}, StateFile: c.StateFile},
		{ManagerURL: a.ManagerURL, ID: "alpha", TokenEnv: "$ALPHA_TOKEN"},
		{ManagerURL: a.ManagerURL, ID: "../beta", TokenEnv: a.TokenEnv},
		{ManagerURL: a.ManagerURL, ID: a.ID, TokenEnv: a.TokenEnv, PollInterval: time.Millisecond},
		{ManagerURL: a.ManagerURL, ID: a.ID, TokenEnv: a.TokenEnv, MaxStale: time.Second},
	} {
		if bad.Validate() == nil {
			t.Errorf("accepted bad configuration %+v", bad)
		}
	}
	for _, origin := range []string{"https://manager.example:", "https://manager.example:65536", "http://manager.example", "http://127.0.0.1.evil", "https://user:pass@host", "https://host/path", "https://host?token=bad", "https://host#fragment", "file:///tmp/file"} {
		if err := agentConfig(origin).Validate(); err == nil {
			t.Errorf("accepted invalid origin %q", origin)
		}
	}
	for _, token := range []string{alphaToken, "", "short", betaToken + "\n"} {
		t.Setenv("BETA_TOKEN", token)
		if err := c.Validate(); err == nil || strings.Contains(err.Error(), alphaToken) || strings.Contains(err.Error(), betaToken) {
			t.Error("duplicate, missing or malformed token accepted or leaked")
		}
	}
}

func TestAgentPullAndRestart(t *testing.T) {
	c := managerConfig(t)
	m := mustNew(t, c)
	if !m.Allow("") {
		t.Fatal("manager must not restrict local inference")
	}
	server := httptest.NewTLSServer(http.HandlerFunc(m.ServeSync))
	defer server.Close()
	a := mustNew(t, agentConfig(server.URL+"/"))
	a.agent.client.Transport = server.Client().Transport
	ctx := t.Context()
	if a.Allow("org/model:1") || !a.agent.poll(ctx) || a.Allow("org/model:1") {
		t.Fatal("a new agent must start closed and remain suspended until enabled")
	}
	call(t, m.ServeAdmin, "PUT", adminPath, openAlpha, "", 200)
	call(t, m.ServeAdmin, "PUT", adminPath, openAlpha, "", 409)
	if !a.agent.poll(ctx) || !a.Allow("org/model:1") || a.Allow("") || a.Allow("org/MODEL:1") || a.Allow("org/model:10") {
		t.Fatal("allowlist must require exact model matches")
	}
	if !a.agent.poll(ctx) {
		t.Fatal("failed to report applied revision")
	}
	s := list(t, m)
	if s[0].ID != "alpha" || s[0].LastSeen == nil || s[0].AppliedRevision != 2 || s[0].Revision != 2 ||
		s[1].LastSeen != nil || !*s[1].Suspended || s[1].Revision != 1 {
		t.Fatalf("bad status after sync %+v", s)
	}
	call(t, m.ServeAdmin, "PUT", adminPath, suspendAlpha, "", 200)
	if !a.agent.poll(ctx) || a.Allow("org/model:1") {
		t.Fatal("agent did not apply suspension")
	}

	content, err := os.ReadFile(c.StateFile)
	if err != nil || strings.Contains(string(content), "secret") || strings.Contains(string(content), "last_seen") || strings.Contains(string(content), "TOKEN") {
		t.Fatal("failed to persist policy-only state")
	}
	restarted := mustNew(t, c)
	got := list(t, restarted)[0]
	if got.Revision != 3 || !*got.Suspended || got.LastSeen != nil || got.AppliedRevision != 0 {
		t.Fatalf("bad status after restart %+v", got)
	}
	if err := os.WriteFile(c.StateFile, []byte(`[{"id":"alpha","revision":3}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(c); err == nil {
		t.Fatal("manager must reject damaged policy state")
	}
}

func TestSyncAuthenticationAndBounds(t *testing.T) {
	m := mustNew(t, managerConfig(t))
	call(t, m.ServeSync, "POST", adminPath, helloAlpha, alphaToken, 404)
	call(t, m.ServeSync, "GET", syncPath, "", alphaToken, 405)
	for _, token := range []string{"", "operator", betaToken} {
		call(t, m.ServeSync, "POST", syncPath, helloAlpha, token, 401)
	}
	for _, body := range []string{helloAlpha + helloAlpha, helloAlpha + strings.Repeat(" ", maxMessage), `{"id":"alpha","applied_revision":0,"prompt":"private"}`} {
		call(t, m.ServeSync, "POST", syncPath, body, alphaToken, 400)
	}
	req := httptest.NewRequest("POST", syncPath, strings.NewReader(helloAlpha))
	req.Header.Set("Authorization", "Bearer "+alphaToken)
	req.Header.Set("X-API-Key", "operator")
	w := httptest.NewRecorder()
	m.ServeSync(w, req)
	if w.Code != 401 {
		t.Fatal("ambiguous credentials accepted")
	}
	if list(t, m)[0].LastSeen != nil {
		t.Fatal("invalid sync must not record a heartbeat")
	}
	body := call(t, m.ServeSync, "POST", syncPath, helloAlpha, alphaToken, 200)
	if strings.Contains(body, "beta") || strings.Contains(body, "last_seen") {
		t.Fatal("agent received other fleet metadata")
	}
}

func TestAdminValidationAndFailedWrite(t *testing.T) {
	m := mustNew(t, managerConfig(t))
	call(t, m.ServeAdmin, "GET", syncPath, "", "", 404)
	call(t, m.ServeAdmin, "POST", adminPath, openAlpha, "", 405)
	call(t, m.ServeAdmin, "PUT", adminPath, strings.Replace(openAlpha, "alpha", "unknown", 1), "", 404)
	for _, body := range []string{
		`{"id":"alpha","revision":1,"suspended":false}`,
		`{"id":"alpha","revision":1,"suspended":true,"suspended":false,"allowed_models":[]}`,
		`{"id":"alpha","revision":1,"suspended":true,"Suspended":false,"allowed_models":[]}`,
		`{"id":"alpha","revision":1,"allowed_models":[]}`,
		`{"id":"alpha","revision":1,"suspended":false,"allowed_models":null}`,
		`{"id":"alpha","revision":1,"suspended":false,"allowed_models":[],"url":"https://example.org"}`,
		strings.Replace(openAlpha, "org/model:1", "*", 1),
		strings.Replace(openAlpha, "org/model:1", strings.Repeat("a", 129), 1),
		strings.Replace(openAlpha, "org/model:1", `a","a`, 1),
		openAlpha + strings.Repeat(" ", maxMessage),
	} {
		call(t, m.ServeAdmin, "PUT", adminPath, body, "", 400)
	}
	m.manager.path = t.TempDir() // Atomic rename onto a directory must fail.
	call(t, m.ServeAdmin, "PUT", adminPath, openAlpha, "", 500)
	if got := list(t, m)[0]; got.Revision != 1 || !*got.Suspended {
		t.Fatal("failed save changed effective policy")
	}
}

func TestConcurrentUpdate(t *testing.T) {
	m := mustNew(t, managerConfig(t))
	var wg sync.WaitGroup
	var success, conflicts atomic.Int32
	for range 10 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			m.ServeAdmin(w, httptest.NewRequest("PUT", adminPath, strings.NewReader(openAlpha)))
			switch w.Code {
			case 200:
				success.Add(1)
			case 409:
				conflicts.Add(1)
			}
		})
		wg.Go(func() {
			req := httptest.NewRequest("POST", syncPath, strings.NewReader(helloAlpha))
			req.Header.Set("Authorization", "Bearer "+alphaToken)
			m.ServeSync(httptest.NewRecorder(), req)
		})
	}
	wg.Wait()
	if success.Load() != 1 || conflicts.Load() != 9 {
		t.Fatal("stale operator edits must conflict")
	}
}

func TestReenrollmentStartsSuspended(t *testing.T) {
	cfg := managerConfig(t)
	m := mustNew(t, cfg)
	call(t, m.ServeAdmin, "PUT", adminPath, openAlpha, "", 200)
	betaOnly := cfg
	betaOnly.Agents = betaOnly.Agents[1:]
	m = mustNew(t, betaOnly)
	call(t, m.ServeSync, "POST", syncPath, helloAlpha, alphaToken, 401)
	call(t, m.ServeAdmin, "PUT", adminPath, suspendAlpha, "", 404)
	got := list(t, mustNew(t, cfg))[0]
	if !*got.Suspended || got.Revision != 1 {
		t.Fatal("reenrolled agent inherited old grants")
	}
}
