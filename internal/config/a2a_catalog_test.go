package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"elida/internal/mcpcatalog"
)

func TestA2ACatalogEnrollment(t *testing.T) {
	t.Setenv("TEST_CATALOG_TOKEN", "catalog-token")
	const runner = `name: stock
client: dev
token_env: TEST_CATALOG_TOKEN
operators: [ops]
profiles: [reader]
backends_after_catalog_read: [private]
`
	const pin = `a2a_catalog:
  agent_id: stock
  policy_sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  expires_at: "2030-01-01T00:00:00Z"
`
	check := func(raw, mode string) error {
		var r AgentRunner
		if err := yaml.Unmarshal([]byte(raw), &r); err != nil {
			return err
		}
		c := catalogConfig()
		c.Backends = map[string]BackendConfig{"private": {}}
		c.AgentControls.Mode = mode
		c.AgentControls.Runners = []AgentRunner{r}
		return c.ValidateEnterprise()
	}
	const valid = runner + pin
	if err := check(valid, "enforce"); err != nil {
		t.Fatal(err)
	}
	if err := check(strings.ReplaceAll(valid, `"`, ""), "enforce"); err != nil {
		t.Fatal("canonical YAML timestamp", err)
	}
	for _, mode := range []string{"", "off", "observe"} {
		if check(valid, mode) == nil {
			t.Errorf("accepted mode %q", mode)
		}
	}
	for _, bad := range []string{
		runner + "a2a_catalog: null", runner + "a2a_catalog: {}", runner + "<<: {a2a_catalog: null}",
		runner + "a2a_catalog: []", runner + pin + "  endpoint: https://example.invalid",
		runner + pin + "  agent_id: second", runner + pin + "  <<: {url: other}",
		strings.Replace(valid, "a2a_catalog", "a2a-catalog", 1),
		strings.Replace(valid, "agent_id: stock", "endpoint: stock", 1),
		strings.Replace(valid, "agent_id: stock", "agent_id: 123", 1),
		strings.Replace(valid, "aaaaaa", "BBBBBB", 1),
		strings.Replace(valid, "2030-01-01T00:00:00Z", "never", 1),
		strings.Replace(valid, "[reader]", "[reader, writer]", 1),
		strings.Replace(valid, "[private]", "[other]", 1),
		strings.Replace(valid, "backends_after_catalog_read: [private]", "", 1),
	} {
		if check(bad, "enforce") == nil {
			t.Errorf("accepted malformed registration %q", bad)
		}
	}
	var r AgentRunner
	if err := yaml.Unmarshal([]byte(valid), &r); err != nil || r.A2ACatalog == nil || r.A2ACatalog.AgentID != "stock" {
		t.Fatal("lost reviewed pin", err)
	}
	c := catalogConfig()
	c.Backends = map[string]BackendConfig{"private": {}}
	c.AgentControls.Runners = []AgentRunner{r, {Name: "local", Client: "dev-local"}, {Name: "mcp", Client: "dev-mcp", MCPCatalog: &mcpcatalog.Registration{}}}
	if clients := c.AgentControls.LocalDraftClients(); len(clients) != 1 || clients["local"] != "dev-local" {
		t.Fatal("draft lookup crossed adapter boundary", clients)
	}
	r.MCPCatalog = &mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 7, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: strings.Repeat("a", 64), ResourceSHA256: strings.Repeat("b", 64)}
	c.AgentControls.Runners = []AgentRunner{r}
	if c.ValidateEnterprise() == nil {
		t.Fatal("accepted two adapters on one runner")
	}
}
