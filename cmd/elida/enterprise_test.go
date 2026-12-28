package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"elida/internal/approval"
	"elida/internal/config"
	"elida/internal/fleet"
	"elida/internal/identity"
	"elida/internal/pdp"
)

// Run the actual startup wiring with a local TLS issuer. No external identity
// provider, customer data or credentials are used.
func enterpriseToken(t *testing.T, a *app, subject, role string) string {
	t.Helper()
	return enterpriseTokens(t, a, map[string]string{subject: role})(subject)
}

func enterpriseTokens(t *testing.T, a *app, roles map[string]string) func(string) string {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"issuer":"https://%s","jwks_uri":"https://%s/keys","id_token_signing_alg_values_supported":["EdDSA"]}`, r.Host, r.Host)
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, Algorithm: "EdDSA", Use: "sig"}}})
	})
	issuer := httptest.NewTLSServer(mux)
	t.Cleanup(issuer.Close)
	a.cfg.Control.Auth = config.ControlAuthConfig{Enabled: true, OIDC: identity.Config{Enabled: true, Issuer: issuer.URL, ClientID: "elida", SubjectRoles: roles}}
	// This non-parallel test scopes trust in the test CA to discovery. The
	// verifier retains that transport for JWKS refresh.
	old := http.DefaultTransport
	http.DefaultTransport = issuer.Client().Transport
	defer func() { http.DefaultTransport = old }()
	if err = a.initEnterprise(t.Context()); err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	return func(subject string) string {
		now := time.Now()
		raw, err := json.Marshal(map[string]any{"iss": issuer.URL, "aud": "elida", "sub": subject, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		signed, err := signer.Sign(raw)
		if err != nil {
			t.Fatal(err)
		}
		token, err := signed.CompactSerialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
}

func TestEnterpriseFleetToHumanReview(t *testing.T) {
	const admin = "central-admin"
	token := strings.Repeat("t", 40)
	t.Setenv("FLEET_EAST", token)
	central := &app{cfg: config.DefaultConfig()}
	central.cfg.Control.Auth = config.ControlAuthConfig{Enabled: true, APIKey: admin}
	central.cfg.Fleet = fleet.Config{StateFile: filepath.Join(t.TempDir(), "fleet.json"), Agents: []fleet.AgentConfig{{ID: "east", TokenEnv: "FLEET_EAST"}}}
	if err := central.initEnterprise(t.Context()); err != nil {
		t.Fatal(err)
	}
	central.initSessionStore()
	central.initProxy()
	central.initControlAPI()
	defer central.controlHandler.StopStreams()
	manager := httptest.NewServer(central.controlHandler)
	defer manager.Close()
	var inferred atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inferred.Add(1)
		if r.Header.Get(approval.Header) != "" || r.Header.Get("X-Elida-API-Key") != "" {
			t.Error("credential reached backend")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer backend.Close()
	policy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"result":"require_approval"}`)
	}))
	defer policy.Close()
	edge := &app{cfg: config.DefaultConfig()}
	edge.cfg.Backend = backend.URL
	edge.cfg.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "dev", Key: "client-key"}}}
	edge.cfg.Fleet = fleet.Config{ManagerURL: manager.URL, ID: "east", TokenEnv: "FLEET_EAST", PollInterval: time.Second}
	edge.cfg.ExternalPolicy = pdp.Config{Enabled: true, Endpoint: policy.URL}
	edge.cfg.Approvals.Enabled = true
	reviewer := enterpriseToken(t, edge, "reviewer", "approver")
	edge.initSessionStore()
	edge.initProxy()
	edge.initControlAPI()
	defer edge.controlHandler.StopStreams()
	call := func(h http.Handler, method, path, key, body, id string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		if id != "" {
			r.Header.Set(approval.Header, id)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	infer := func(model, id string, want int) string {
		return call(edge.proxyHandler, "POST", "/v1/chat/completions", "client-key", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"private"}]}`, model), id, want)
	}
	if strings.Contains(infer("local", "", 403), "approval_required") {
		t.Fatal("admitted before sync")
	}
	const path = "/control/fleet"
	call(central.controlHandler, "GET", path, token, "", "", 401)
	call(central.controlHandler, "PUT", path, admin, `{"id":"east","revision":1,"suspended":false,"allowed_models":["local"]}`, "", 200)
	go edge.proxyHandler.RunFleet(t.Context())
	waitApplied := func(rev int) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			body := call(central.controlHandler, "GET", path, admin, "", "", 200)
			if strings.Contains(body, "private") {
				t.Fatal("fleet received prompt")
			}
			if strings.Contains(body, fmt.Sprintf(`"applied_revision":%d`, rev)) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("proxy did not acknowledge fleet policy")
	}
	waitApplied(2)
	infer("other", "", 403)
	var pending struct {
		ID string `json:"approval_id"`
	}
	if json.Unmarshal([]byte(infer("local", "", 403)), &pending) != nil || pending.ID == "" || inferred.Load() != 0 {
		t.Fatal("unexpected approval state")
	}
	const reviews = "/control/approvals"
	call(edge.controlHandler, "GET", reviews, "invalid", "", "", 401)
	list := call(edge.controlHandler, "GET", reviews, reviewer, "", "", 200)
	if !strings.Contains(list, pending.ID) || strings.Contains(list, "private") {
		t.Fatal("incorrect review metadata")
	}
	call(edge.controlHandler, "POST", reviews+"/"+pending.ID+"/approve", reviewer, "", "", 200)
	infer("local", pending.ID, 200)
	infer("local", pending.ID, 403)
	call(central.controlHandler, "PUT", path, admin, `{"id":"east","revision":2,"suspended":true,"allowed_models":[]}`, "", 200)
	waitApplied(3)
	if strings.Contains(infer("local", "", 403), "approval_required") || inferred.Load() != 1 {
		t.Fatal("suspended agent admitted inference")
	}
}
