package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"elida/internal/fleet"
	"elida/internal/identity"
)

func TestEnterpriseContract(t *testing.T) {
	c := defaults()
	c.Control.Enabled = true
	c.Control.Auth.Enabled = true
	c.Control.Listen = "0.0.0.0:9421"
	c.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://login.example", ClientID: "elida", SubjectRoles: map[string]string{"ops": "operator", "pat": "approver"}}
	c.Approvals.Enabled = true
	c.Approvals.Actions = []string{"session.resume"}
	if err := c.Validate().Error(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSecurityConfig(c); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*Config){
		func(c *Config) { c.Control.Auth.Enabled = false },
		func(c *Config) { c.Control.Auth.APIKey = "${UNRESOLVED}" },
		func(c *Config) { c.Control.Auth.OIDC.SubjectRoles = map[string]string{"ops": "operator"} },
		func(c *Config) { c.Approvals.Actions = []string{"inference"} },
		func(c *Config) { c.Approvals.Actions = []string{"fleet.write"} },
		func(c *Config) { c.Approvals.Actions = []string{"typo"} },
		func(c *Config) { c.ExternalPolicy.Enabled = true; c.ExternalPolicy.Endpoint = "https://pdp.example" },
	} {
		bad := *c
		edit(&bad)
		if bad.Validate().Valid {
			t.Error("accepted incomplete enterprise configuration")
		}
	}
}

func TestExternalPolicyValidation(t *testing.T) {
	c := defaults()
	c.Proxy.Auth = ProxyAuthConfig{Enabled: true, Keys: []ProxyAuthKey{{Name: "dev", Key: "proxy-token"}}}
	c.ExternalPolicy.Enabled = true
	c.ExternalPolicy.Endpoint = "https://pdp.example"
	c.ExternalPolicy.TokenEnv = "ELIDA_TEST_PDP_TOKEN"

	// Exercise the same standalone validation as -validate, before proxy startup.
	for _, tc := range []struct {
		token   string
		wantErr string
	}{
		{"", "missing or invalid bearer token"},
		{"bad token", "missing or invalid bearer token"},
		{"proxy-token", "governance credentials must be distinct"},
		{"policy-token", ""},
	} {
		t.Setenv(c.ExternalPolicy.TokenEnv, tc.token)
		err := c.Validate().Error()
		if tc.wantErr == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("expected %q, got %v", tc.wantErr, err)
		}
	}
	c.ExternalPolicy.Endpoint = "http://pdp.example"
	if err := c.Validate().Error(); err == nil || !strings.Contains(err.Error(), "endpoint requires HTTPS") {
		t.Fatalf("invalid policy endpoint: %v", err)
	}
}

func TestFleetManagerRequiresIndependentControlAuth(t *testing.T) {
	c := defaults()
	t.Setenv("TEST_AGENT_KEY", strings.Repeat("a", 40))
	c.Fleet = fleet.Config{StateFile: "state.json", Agents: []fleet.AgentConfig{{ID: "east", TokenEnv: "TEST_AGENT_KEY"}}}
	c.Control.Enabled = true
	if c.Validate().Valid {
		t.Fatal("anonymous manager")
	}
	c.Control.Auth = ControlAuthConfig{Enabled: true, APIKey: os.Getenv("TEST_AGENT_KEY")}
	if c.Validate().Valid {
		t.Fatal("agent can administer manager")
	}
	c.Control.Auth.APIKey = "unrelated"
	if err := c.Validate().Error(); err != nil {
		t.Fatal(err)
	}
}

func TestEnterpriseYAML(t *testing.T) {
	f := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("TEST_PROXY_KEY", "test-credential")
	if err := os.WriteFile(f, []byte(`control:
  enabled: true
  auth:
    enabled: true
    oidc:
      enabled: true
      issuer: https://login.example
      client_id: elida
      group_roles: {reviews: approver, admins: admin}
proxy:
  auth:
    enabled: true
    keys: [{name: dev, key: "${TEST_PROXY_KEY}"}]
approvals:
  enabled: true
  ttl: 3m
  actions: [inference]
external_policy:
  enabled: true
  endpoint: https://pdp.example/v1/data/elida/decision
`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(f)
	if err != nil || !c.GovernsInference() || !c.Control.Auth.OIDC.Enabled || !c.Approvals.Requires("inference") || !c.ExternalPolicy.Enabled {
		t.Fatalf("enterprise load: %v", err)
	}
}
