package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"elida/internal/identity"
)

func catalogConfig() *Config {
	c := defaults()
	c.Control.Enabled, c.Control.Auth.Enabled = true, true
	c.Control.Auth.OIDC = identity.Config{Enabled: true, Issuer: "https://id.example", ClientID: "elida", SubjectRoles: map[string]string{"ops": "operator"}}
	c.Proxy.Auth = ProxyAuthConfig{Enabled: true, Keys: []ProxyAuthKey{{Name: "dev", Key: "proxy-token"}, {Name: "other", Key: "other-proxy"}}}
	c.Session.Agreement.Mode = "enforce"
	c.Policy.Mode = "enforce"
	c.Policy.Enabled, c.Storage.Enabled, c.WebSocket.Enabled = true, true, false
	c.AgentControls = AgentControlsConfig{Mode: "enforce", Socket: "/private/runner.sock"}
	return c
}

func TestMCPCatalogRegistration(t *testing.T) {
	t.Setenv("TEST_CATALOG_TOKEN", "catalog-token")
	t.Setenv("TEST_OTHER_TOKEN", "other-token")
	const registration = `name: catalog
client: dev
token_env: TEST_CATALOG_TOKEN
operators: [ops]
profiles: [reader]
mcp_catalog:
  server_id: catalog-local
  revision: 1
  protocol_version: "2026-07-28"
  schema_sha256: ec1e27d9de301dd632a401f1ec8d2fca2bd00286642d9ec55f72223569f3c2cb
  binary_sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  resource_sha256: bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
`
	c := catalogConfig()
	check := func(raw, mode string, second bool) error {
		var r AgentRunner
		if err := yaml.Unmarshal([]byte(raw), &r); err != nil {
			return err
		}
		c.AgentControls.Mode = mode
		c.AgentControls.Runners = []AgentRunner{r}
		if second {
			r.Name, r.Client, r.TokenEnv = "second", "other", "TEST_OTHER_TOKEN"
			c.AgentControls.Runners = append(c.AgentControls.Runners, r)
		}
		return c.ValidateEnterprise()
	}
	if err := check(registration, "enforce", false); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "observe", ""} {
		if check(registration, mode, false) == nil {
			t.Errorf("catalog outside enforcement in %q", mode)
		}
	}
	if check(registration, "enforce", true) == nil {
		t.Error("two runners shared the catalog")
	}
	for _, tc := range []struct{ from, to string }{
		{"[reader]", "[supervisor]"}, {"catalog-local", "other"}, {"revision: 1", "revision: 0"},
		{"revision: 1", "revision: 1.5"}, {"revision: 1", "revision: 1e2"},
		{"2026-07-28", "2025-11-25"}, {"ec1e27", "ec1e28"}, {"aaaaaa", "A"}, {"bbbbbb", "xxxxxx"},
		{"mcp_catalog:", "mcp_catalog:\n  executable: /untrusted"},
		{"mcp_catalog:", "mcp_catalog:\n  resource: alternate"},
		{"mcp_catalog:", "mcp_catalog:\n  revision: 2"},
	} {
		if check(strings.Replace(registration, tc.from, tc.to, 1), "enforce", false) == nil {
			t.Errorf("accepted replacement %q", tc.to)
		}
	}
	prefix := strings.Split(registration, "mcp_catalog:")[0]
	if err := check(prefix, "enforce", false); err != nil {
		t.Fatal("ordinary local reader rejected", err)
	}
	for _, bad := range []string{"mcp-catalog", "MCP_Catalog", "mcp_catalogs"} {
		if check(strings.Replace(registration, "mcp_catalog", bad, 1), "enforce", false) == nil {
			t.Errorf("%q silently became local", bad)
		}
		if check(prefix+"<<: {"+bad+": {}}\n", "enforce", false) == nil {
			t.Errorf("merged %q silently became local", bad)
		}
	}
	if check(prefix+"<<: {mcp_catalog: null}\n", "enforce", false) == nil {
		t.Error("merged null fell back to a local runner")
	}
	if check(prefix+"mcp_catalog: null\n", "enforce", false) == nil {
		t.Error("explicit null fell back to a local runner")
	}
}
