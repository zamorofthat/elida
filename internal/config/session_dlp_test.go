package config

import (
	"testing"

	"gopkg.in/yaml.v3"

	"elida/internal/identity"
)

func TestSessionDLPConfiguration(t *testing.T) {
	t.Setenv("DLP_RUNNER_TOKEN", "runner-token")
	c := defaults()
	c.Control.Enabled, c.Control.Auth.Enabled = true, true
	c.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://id.example", ClientID: "elida", SubjectRoles: map[string]string{"ops": "operator"}}
	c.Proxy.Auth = ProxyAuthConfig{Enabled: true, Keys: []ProxyAuthKey{{Name: "dev", Key: "dev-token"}}}
	c.Backends = map[string]BackendConfig{"private": {URL: "http://localhost:8000"}, "backup": {URL: "http://localhost:8001"}}
	c.Session.Agreement.Mode, c.Policy.Mode = "enforce", "enforce"
	c.Policy.Enabled, c.Storage.Enabled, c.WebSocket.Enabled = true, true, false
	check := func(mode, extra string) error {
		var runner AgentRunner
		if err := yaml.Unmarshal([]byte(`name: local
client: dev
token_env: DLP_RUNNER_TOKEN
operators: [ops]
profiles: [reader]
`+extra), &runner); err != nil {
			return err
		}
		c.AgentControls = AgentControlsConfig{Mode: mode, Socket: "/private/runner.sock", Runners: []AgentRunner{runner}}
		return c.ValidateEnterprise()
	}
	const field = "backends_after_catalog_read: "
	for _, extra := range []string{"", field + "[private, backup]"} {
		if err := check("enforce", extra); err != nil {
			t.Error(err)
		}
	}
	for _, v := range []string{"null", "[]", "[unknown]", "[private, private]", "[private, null]", "[true]", "['*']", "private", "[' private']"} {
		if check("enforce", field+v) == nil {
			t.Errorf("accepted %s", v)
		}
	}
	if check("enforce", "<<: {backends_after_catalog_read: null}") == nil || check("enforce", "backend_after_catalog_read: [private]") == nil {
		t.Error("silently disabled DLP")
	}
	for _, mode := range []string{"off", "observe"} {
		if check(mode, field+"[private]") == nil {
			t.Errorf("accepted DLP in %s", mode)
		}
	}
}
