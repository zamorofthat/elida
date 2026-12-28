package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/pdp"
)

// This opt-in test runs Dex, OPA and the real ELIDA entry point as isolated
// child processes. Only the recording model endpoint is simulated.
func TestEnterpriseDexOPA(t *testing.T) {
	if os.Getenv("ELIDA_INTEROP_CHILD") == "1" {
		// Trust the temporary issuer only in this test child. Never modify the
		// machine's trust store or disable certificate checks.
		http.DefaultTransport = issuerTransport(t, "issuer.pem")
		os.Args = []string{os.Args[0], "-config", "elida.yaml"}
		flag.CommandLine = flag.NewFlagSet("elida", flag.ExitOnError)
		main()
		return
	}
	dex, opa := os.Getenv("ELIDA_TEST_DEX"), os.Getenv("ELIDA_TEST_OPA")
	if dex == "" && opa == "" {
		t.Skip("set ELIDA_TEST_DEX and ELIDA_TEST_OPA to run the external-provider test")
	}
	if !filepath.IsAbs(dex) || !filepath.IsAbs(opa) {
		t.Fatal("both test executables must be absolute paths")
	}

	dir := t.TempDir()
	dexAddr, opaAddr := interopAddr(t), interopAddr(t)
	controlAddr, proxyAddr := interopAddr(t), interopAddr(t)
	clientSecret, proxyKey, policyKey := rand.Text(), rand.Text(), rand.Text()
	issuer := "https://" + dexAddr
	writeDex(t, dir, dexAddr, clientSecret)
	transport := issuerTransport(t, filepath.Join(dir, "issuer.pem"))
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	startInterop(t, dir, client, issuer+"/.well-known/openid-configuration", dex, nil, "serve", "dex.yaml")
	t.Log("Dex HTTPS discovery ready")

	// Require real OPA bearer authentication. The decision matches the exact
	// metadata contract so accidentally sending extra fields cannot pass.
	toolKey := rand.Text()
	interopFile(t, dir, "authz.rego", fmt.Sprintf(`package system.authz
default allow := false
allow if input.path == ["health"]
allow if {
 input.identity == %q
 input.method == "POST"
 input.path == ["v1","data","elida","decision"]
}
allow if {
 input.identity == %q
 input.method == "POST"
 input.path == ["v1","data","elida","tool"]
}
`, policyKey, toolKey))
	interopFile(t, dir, "elida.rego", `package elida
valid if {
 object.keys(input) == {"action", "method", "path", "subject", "session_id", "model"}
 input.action == "inference"
 input.subject == "client:dev"
 input.session_id == "dev:interop"
 input.method == "POST"
 input.path == "/v1/chat/completions"
}
decision := "allow" if { valid; input.model == "public" }
decision := "require_approval" if { valid; input.model == "review" }
decision := "deny" if { valid; input.model == "blocked" }
tool := {"decision":"require_approval","revision":"local-1"} if {
 object.keys(input) == {"version","action","client","profile","depth","tool","schema","destination","local_revision"}
 input.version == 1
 input.action == "tool.execute"
 input.client == "dev"
 input.profile == "writer"
 input.depth == 1
 input.tool == "draft.create"
 input.schema == 1
 input.destination == "local-drafts"
 input.local_revision == 2
}
`)
	startOPA := func() func() {
		return startInterop(t, dir, client, "http://"+opaAddr+"/health", opa, nil,
			"run", "--server", "--addr="+opaAddr, "--skip-version-check", "--authentication=token",
			"--authorization=basic", "--log-level=error", "elida.rego", "authz.rego")
	}
	stopOPA := startOPA()
	t.Log("OPA data API ready")
	t.Setenv("ELIDA_TEST_TOOL_PDP_TOKEN", toolKey)
	toolPolicy, policyErr := pdp.New(pdp.Config{Enabled: true, Endpoint: "http://" + opaAddr + "/v1/data/elida/tool", TokenEnv: "ELIDA_TEST_TOOL_PDP_TOKEN"})
	if policyErr != nil {
		t.Fatal(policyErr)
	}
	toolResult, policyErr := toolPolicy.DecideTool(t.Context(), pdp.ToolInput{Client: "dev", Profile: "writer", Depth: 1, Tool: "draft.create", Schema: 1, Destination: "local-drafts", LocalRevision: 2})
	if policyErr != nil || toolResult.Decision != pdp.RequireApproval || toolResult.Revision != "local-1" {
		t.Fatal("tool policy contract", policyErr)
	}
	t.Log("OPA accepted only scoped tool metadata and returned a versioned review requirement")

	var forwarded atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		if r.Header.Get(approval.Header) != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Elida-API-Key") != "" {
			t.Error("internal credential reached the model")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer backend.Close()
	interopFile(t, dir, "elida.yaml", fmt.Sprintf(`listen: %q
backend: %q
proxy:
  auth:
    enabled: true
    keys: [{name: dev, key: %q}]
control:
  listen: %q
  enabled: true
  auth:
    enabled: true
    oidc:
      enabled: true
      issuer: %q
      client_id: elida
      group_roles: {audit: viewer, ops: operator, reviews: approver, admins: admin}
approvals:
  enabled: true
  actions: [session.resume]
external_policy:
  enabled: true
  token_env: TEST_POLICY_BEARER
  endpoint: http://%s/v1/data/elida/decision
`, proxyAddr, backend.URL, proxyKey, controlAddr, issuer, opaAddr))
	control := "http://" + controlAddr + "/control/"
	// The child starts in the fixture directory, so argv[0] may no longer resolve.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	startInterop(t, dir, client, control+"ready", executable, []string{"ELIDA_INTEROP_CHILD=1", "TEST_POLICY_BEARER=" + policyKey}, "-test.run=^TestEnterpriseDexOPA$")

	request := func(method, endpoint, token, body, id string, want int) []byte {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Session-ID", "interop")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if id != "" {
			r.Header.Set(approval.Header, id)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d (read error %v)", method, r.URL.Path, resp.StatusCode, want, err)
		}
		return raw
	}
	// Issue each role token just before use. Dex gives this fixture a
	// ten-second lifetime so the stream expiry check can run quickly.
	token := func(name string) string {
		t.Helper()
		return dexToken(t, client, issuer, "elida", clientSecret, name)
	}
	request("GET", control+"stats", "", "", "", 401)
	wrongAudience := dexToken(t, client, issuer, "other", clientSecret, "audit")
	request("GET", control+"stats", wrongAudience, "", "", 401)
	request("GET", control+"stats", token("unmapped"), "", "", 403)
	request("GET", control+"stats", token("conflict"), "", "", 403)
	request("GET", control+"stats", token("audit"), "", "", 200)
	request("GET", control+"sessions", token("audit"), "", "", 403)
	request("GET", control+"sessions", token("ops"), "", "", 200)
	request("GET", control+"settings", token("ops"), "", "", 403)
	request("GET", control+"settings", token("admins"), "", "", 200)
	request("GET", control+"sessions", token("reviews"), "", "", 403)
	t.Log("Verified viewer, operator, admin and approver roles. Missing tokens, wrong audiences and unmapped or conflicting groups were rejected.")

	// Cross a real token expiry before approval and resume. Those calls must
	// work even when all tokens from the initial role checks have expired.
	op := token("ops")
	verifyStreamExpiry(t, client, control+"sessions/events", op)
	request("GET", control+"stats", op, "", "", 401)
	request("GET", control+"stats", token("ops"), "", "", 200)
	t.Log("The live feed closed on expiry. ELIDA rejected the old token and accepted a fresh one.")

	infer := func(model, id string, want int) []byte {
		t.Helper()
		payload := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"synthetic-only"}]}`, model)
		return request("POST", "http://"+proxyAddr+"/v1/chat/completions", proxyKey, payload, id, want)
	}
	infer("public", "", 200)
	infer("blocked", "", 403)
	infer("undefined", "", 503)
	pending := func(raw []byte) string {
		t.Helper()
		var data struct {
			ID string `json:"approval_id"`
		}
		if json.Unmarshal(raw, &data) != nil || data.ID == "" {
			t.Fatal("expected a pending approval")
		}
		return data.ID
	}
	id := pending(infer("review", "", 403))
	queue := request("GET", control+"approvals", token("reviews"), "", "", 200)
	if !bytes.Contains(queue, []byte(id)) || bytes.Contains(queue, []byte("synthetic-only")) || forwarded.Load() != 1 {
		t.Fatal("incorrect review metadata or premature forwarding")
	}
	approve := control + "approvals/" + id + "/approve"
	request("POST", approve, token("admins"), "", "", 403)
	request("POST", approve, token("reviews"), "", "", 200)
	infer("review", id, 200)
	infer("review", id, 403)
	rejected := pending(infer("review", "", 403))
	request("POST", control+"approvals/"+rejected+"/deny", token("reviews"), "", "", 200)
	infer("review", rejected, 403)
	t.Log("OPA allow, deny, undefined and human review verified, including rejection and replay")

	session := control + "sessions/dev:interop/"
	request("POST", session+"kill", token("ops"), "", "", 200)
	if !bytes.Contains(infer("public", "", 403), []byte("session_terminated")) {
		t.Fatal("killed session was not rejected locally")
	}
	resume := pending(request("POST", session+"resume", token("ops"), "", "", 403))
	request("POST", control+"approvals/"+resume+"/approve", token("reviews"), "", "", 200)
	request("POST", session+"resume", token("ops"), "", resume, 200)
	stopOPA()
	infer("public", "", 503)
	if got := forwarded.Load(); got != 2 {
		t.Fatalf("got %d model requests, expected only direct allow and approved retry", got)
	}
	t.Log("Verified session kill and approved resume. During the OPA outage ELIDA returned 503 with no additional model calls.")
	startOPA()
	infer("public", "", 200)
	if forwarded.Load() != 3 {
		t.Fatal("expected exactly one additional model call after OPA recovered")
	}
	t.Log("OPA recovered without restarting ELIDA. Exactly three requests reached the model.")
}

func verifyStreamExpiry(t *testing.T, client *http.Client, endpoint, token string) {
	t.Helper()
	stream := *client
	stream.Timeout = 25 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), "GET", endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := stream.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	events, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(events, []byte("event: ready")) {
		t.Fatalf("expected a live stream ending in EOF, status %d, error %v", resp.StatusCode, err)
	}
}

func interopAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err = ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func interopFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func issuerTransport(t *testing.T, path string) *http.Transport {
	t.Helper()
	data, err := os.ReadFile(path)
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(data) {
		t.Fatal("cannot trust temporary Dex certificate")
	}
	return &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}
}

func writeDex(t *testing.T, dir, addr, secret string) {
	t.Helper()
	cert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	interopFile(t, dir, "issuer.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})))
	interopFile(t, dir, "issuer.key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})))
	// Only these isolated, synthetic accounts use Dex's password grant.
	// Deployment clients acquire ID tokens through their own OIDC flow.
	var cfg strings.Builder
	fmt.Fprintf(&cfg, `issuer: https://%s
storage: {type: memory}
expiry: {idTokens: 10s}
web:
  https: %s
  tlsCert: issuer.pem
  tlsKey: issuer.key
oauth2:
  grantTypes: [password]
  passwordConnector: local
staticClients:
  - {id: elida, name: ELIDA, secret: %q, redirectURIs: ["https://127.0.0.1/callback"]}
  - {id: other, name: Other, secret: %q, redirectURIs: ["https://127.0.0.1/callback"]}
enablePasswordDB: true
staticPasswords:
`, addr, addr, secret, secret)
	for _, name := range []string{"audit", "ops", "admins", "reviews", "unmapped", "conflict"} {
		groups := name
		if name == "conflict" {
			groups = "admins, audit"
		}
		fmt.Fprintf(&cfg, `  - email: %s@example.invalid
    username: %s
    userID: %s
    groups: [%s]
    hash: '$2y$10$ZGCYQRxDq/1Zur0RvqpgsOnm9EcRjzF3Ymu0J1YHW60j0.jitIYZC'
`, name, name, name, groups)
	}
	interopFile(t, dir, "dex.yaml", cfg.String())
}

func dexToken(t *testing.T, client *http.Client, issuer, clientID, secret, name string) string {
	t.Helper()
	form := url.Values{"grant_type": {"password"}, "username": {name + "@example.invalid"}, "password": {"local-fixture-only"}, "scope": {"openid email groups"}}
	r, err := http.NewRequestWithContext(t.Context(), "POST", issuer+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	r.SetBasicAuth(clientID, secret)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var data struct {
		ID   string `json:"id_token"`
		Code string `json:"error"`
	}
	if json.NewDecoder(resp.Body).Decode(&data) != nil || resp.StatusCode != 200 || data.ID == "" {
		t.Fatalf("Dex token for %s failed, HTTP %d (%s)", name, resp.StatusCode, data.Code)
	}
	return data.ID
}

// No credentials or network settings from the developer's environment are
// inherited by the fixtures. The parent owns and reaps only its own children.
func startInterop(t *testing.T, dir string, client *http.Client, probe, bin string, env []string, args ...string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"HOME=" + dir, "TMPDIR=" + dir}, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stop := sync.OnceFunc(func() {
		cancel()
		<-done
		if bytes.Contains(stderr.Bytes(), []byte("WARNING: DATA RACE")) {
			t.Errorf("race in %s", filepath.Base(bin))
		}
	})
	t.Cleanup(stop)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatalf("%s exited during startup: %.450s", filepath.Base(bin), stderr.String())
		default:
		}
		req, err := http.NewRequestWithContext(ctx, "GET", probe, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return stop
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	t.Fatalf("%s readiness failed: %.450s", filepath.Base(bin), stderr.String())
	return nil
}
