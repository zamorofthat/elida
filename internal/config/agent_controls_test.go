package config

import (
	"strings"
	"testing"

	"elida/internal/identity"
)

func TestAgentRunConfiguration(t *testing.T) {
	t.Setenv("TEST_RUNNER_TOKEN", "runner-token")
	c := defaults()
	c.Control.Enabled = true
	c.Control.Auth.Enabled = true
	c.Control.Auth.APIKey = "control-token"
	c.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://id.example", ClientID: "elida", SubjectRoles: map[string]string{"ops": "operator"}}
	c.Proxy.Auth = ProxyAuthConfig{Enabled: true, Keys: []ProxyAuthKey{{Name: "dev", Key: "proxy-token"}}}
	r := AgentRunner{Name: "local", Client: "dev", TokenEnv: "TEST_RUNNER_TOKEN", Operators: []string{"ops"}, Profiles: []string{"supervisor"}}
	c.AgentControls = AgentControlsConfig{Mode: "observe", Socket: "/private/runner.sock", Runners: []AgentRunner{r}}
	if err := c.ValidateEnterprise(); err != nil || c.GovernsInference() {
		t.Fatal("observe should permit ordinary inference", err)
	}
	for name, edit := range map[string]func(*Config){
		"enforce":         func(b *Config) { b.AgentControls.Mode = "enforce" },
		"typo":            func(b *Config) { b.AgentControls.Mode = "audit" },
		"event size":      func(b *Config) { b.AgentControls.MaxEventBytes = -1 },
		"relative socket": func(b *Config) { b.AgentControls.Socket = "runner.sock" },
		"redis":           func(b *Config) { b.Session.Store = "redis" },
		"disabled":        func(b *Config) { b.Control.Auth.OIDC.Enabled = false },
		"no client":       func(b *Config) { b.AgentControls.Runners[0].Client = "other" },
		"no profile":      func(b *Config) { b.AgentControls.Runners[0].Profiles = nil },
		"no assignment":   func(b *Config) { b.AgentControls.Runners[0].Operators = nil },
		"duplicate":       func(b *Config) { b.AgentControls.Runners = append(b.AgentControls.Runners, r) },
		"shared":          func(b *Config) { b.Proxy.Auth.APIKey = "fallback" },
		"bypass":          func(b *Config) { b.Proxy.Auth.TrustedNetworks = []string{"127.0.0.0/8"} },
	} {
		b := *c
		b.AgentControls.Runners = []AgentRunner{r}
		edit(&b)
		if b.ValidateEnterprise() == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, value := range []string{"", "bad token", "proxy-token", "control-token"} {
		t.Setenv("TEST_RUNNER_TOKEN", value)
		if err := c.ValidateEnterprise(); err == nil || value != "" && strings.Contains(err.Error(), value) {
			t.Fatal("runner token accepted or disclosed")
		}
	}
}
