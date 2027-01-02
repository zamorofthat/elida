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
}

func TestInvalidManagerState(t *testing.T) {
	cfg := managerConfig(t)
	for _, data := range []string{
		`[{"id":"alpha","revision":3}]`,
		`{"policies":[` + openAlpha + `]}`,
		`{"retired_revision":null,"policies":[` + openAlpha + `]}`,
		`{"retired_revision":1,"retired_revision":0,"policies":[` + openAlpha + `]}`,
		`{"retired_revision":1,"policies":[` + openAlpha + `,` + openAlpha + `]}`,
	} {
		if err := os.WriteFile(cfg.StateFile, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := New(cfg); err == nil {
			t.Fatalf("manager accepted damaged state %s", data)
		}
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

func TestReenrollmentWithRunningAgent(t *testing.T) {
	cfg := managerConfig(t)
	// Upgrade a legacy policy array with an already-authorized agent.
	const legacy = `[{"id":"alpha","revision":7,"suspended":false,"allowed_models":["old"]}]`
	if err := os.WriteFile(cfg.StateFile, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	original := mustNew(t, cfg)
	var active atomic.Pointer[Fleet]
	active.Store(original)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := active.Load(); m != nil {
			m.ServeSync(w, r)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	a := mustNew(t, agentConfig(server.URL))
	ctx := t.Context()
	if !a.agent.poll(ctx) || a.agent.current.Revision != 7 || !a.Allow("old") {
		t.Fatal("legacy policy was not preserved")
	}

	betaOnly := cfg
	betaOnly.Agents = betaOnly.Agents[1:]
	removed := mustNew(t, betaOnly)
	active.Store(removed)
	call(t, removed.ServeSync, "POST", syncPath, helloAlpha, alphaToken, 401)
	call(t, removed.ServeAdmin, "PUT", adminPath, suspendAlpha, "", 404)
	if a.agent.poll(ctx) || a.Allow("old") {
		t.Fatal("unenrollment did not revoke access")
	}
	mustNew(t, betaOnly) // A second restart must not forget the removed revision.
	if data, err := os.ReadFile(cfg.StateFile); err != nil || strings.Contains(string(data), "alpha") {
		t.Fatal("removed agent persisted in state")
	}

	// Retiring beta's lower revision must not lower the saved maximum.
	alphaOnly := cfg
	alphaOnly.Agents = alphaOnly.Agents[:1]
	mustNew(t, alphaOnly)
	m := mustNew(t, cfg)
	active.Store(m)
	got := list(t, m)[0]
	if !*got.Suspended || len(got.AllowedModels) != 0 || got.Revision <= 7 {
		t.Fatalf("expected a fresh suspension above the previous revision, got %+v", got)
	}
	if !a.agent.poll(ctx) || a.Allow("old") || a.agent.current.Revision != got.Revision {
		t.Fatal("running agent did not accept the new suspension")
	}
	call(t, m.ServeAdmin, "PUT", adminPath, openAlpha, "", 409)
	p := got.policy
	p.Suspended, p.AllowedModels = new(false), []string{"new"}
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	call(t, m.ServeAdmin, "PUT", adminPath, string(body), "", 200)
	restarted := mustNew(t, cfg)
	active.Store(restarted)
	if !a.agent.poll(ctx) || !a.Allow("new") || a.Allow("old") {
		t.Fatal("running agent did not apply the replacement grant")
	}

	active.Store(nil)
	if a.agent.poll(ctx) || !a.Allow("new") {
		t.Fatal("outage changed a fresh grant")
	}
	active.Store(original)
	if a.agent.poll(ctx) || a.Allow("old") || a.Allow("new") {
		t.Fatal("rollback after outage must close admission")
	}
	active.Store(restarted)
	if !a.agent.poll(ctx) || !a.Allow("new") || a.Allow("old") {
		t.Fatal("current policy did not restore admission")
	}
}

func TestReenrollmentRevisionOverflow(t *testing.T) {
	cfg := managerConfig(t)
	const legacy = `[{"id":"alpha","revision":18446744073709551615,"suspended":false,"allowed_models":[]},{"id":"beta","revision":1,"suspended":true,"allowed_models":[]}]`
	if err := os.WriteFile(cfg.StateFile, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	betaOnly := cfg
	betaOnly.Agents = betaOnly.Agents[1:]
	mustNew(t, betaOnly)
	if _, err := New(cfg); err == nil {
		t.Fatal("reenrollment must not wrap revisions")
	}
}
