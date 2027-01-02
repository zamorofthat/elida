package config

import (
	"testing"

	"elida/internal/identity"
)

func TestToolEnforcementProfile(t *testing.T) {
	t.Setenv("RUNNER_TOKEN", "runner-secret")
	c := defaults()
	c.Proxy.Auth = ProxyAuthConfig{Enabled: true, Keys: []ProxyAuthKey{{Name: "dev", Key: "proxy-secret"}}}
	c.Control.Enabled = true
	c.Control.Auth.Enabled = true
	c.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://id.example", ClientID: "elida", SubjectRoles: map[string]string{"ops": "operator"}}
	c.AgentControls = AgentControlsConfig{Mode: "enforce", Socket: "/private/runner.sock", Runners: []AgentRunner{{Name: "local", Client: "dev", TokenEnv: "RUNNER_TOKEN", Operators: []string{"ops"}, Profiles: []string{"supervisor"}}}}
	c.Policy.Enabled = true
	c.Policy.Mode = "enforce"
	c.Storage.Enabled = true
	c.Session.Agreement.Mode = "enforce"
	c.WebSocket.Enabled = false
	if err := c.ValidateEnterprise(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Config){
		func(b *Config) { b.Session.Agreement.Mode = "audit" },
		func(b *Config) { b.Policy.Mode = "audit" },
		func(b *Config) { b.Policy.Enabled = false },
		func(b *Config) { b.Storage.Enabled = false },
		func(b *Config) { b.WebSocket.Enabled = true },
		func(b *Config) { b.Session.Header = "X-Elida-Agent-Turn" },
	} {
		b := *c
		change(&b)
		if b.ValidateEnterprise() == nil {
			t.Fatal("accepted unsafe configuration")
		}
	}
}
