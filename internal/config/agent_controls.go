package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"elida/internal/a2a"
	"elida/internal/approval"
	"elida/internal/mcpcatalog"
	"elida/internal/pdp"
)

type AgentControlsConfig struct {
	ToolPolicy    pdp.Config    `yaml:"tool_policy,omitempty"`
	MaxEventBytes int           `yaml:"max_event_bytes,omitempty"`
	Mode          string        `yaml:"mode"`
	Socket        string        `yaml:"socket"`
	Runners       []AgentRunner `yaml:"runners"`
}

type AgentRunner struct {
	A2ACatalog               *a2a.CatalogRoute        `yaml:"a2a_catalog,omitempty" json:"a2a_catalog,omitempty"`
	BackendsAfterCatalogRead []string                 `yaml:"backends_after_catalog_read,omitempty" json:"backends_after_catalog_read,omitempty"`
	MCPCatalog               *mcpcatalog.Registration `yaml:"mcp_catalog,omitempty" json:"mcp_catalog,omitempty"`
	Name                     string                   `yaml:"name"`
	Client                   string                   `yaml:"client"`
	TokenEnv                 string                   `yaml:"token_env"`
	Operators                []string                 `yaml:"operators"`
	Profiles                 []string                 `yaml:"profiles"`
}

// LocalDraftClients excludes managed readers even when a runner reuses a
// previous local writer's name and client after a restart.
func (c AgentControlsConfig) LocalDraftClients() map[string]string {
	clients := make(map[string]string)
	for _, r := range c.Runners {
		if r.MCPCatalog == nil && r.A2ACatalog == nil {
			clients[r.Name] = r.Client
		}
	}
	return clients
}

// Reject unknown catalog settings instead of silently accepting a path or
// a second target. An explicit null must not opt the runner into local tools.
func (r *AgentRunner) UnmarshalYAML(n *yaml.Node) error {
	type plain AgentRunner
	if err := n.Decode((*plain)(r)); err != nil {
		return err
	}
	// Inspect the merged mapping before YAML type coercion can hide nulls or
	// turn a fractional revision into an integer.
	var fieldsByName map[string]yaml.Node
	if err := n.Decode(&fieldsByName); err != nil {
		return err
	}
	for key := range fieldsByName {
		switch key {
		case "a2a_catalog":
			pin := fieldsByName[key]
			if pin.Kind != yaml.MappingNode || r.A2ACatalog == nil || len(pin.Content) != 6 {
				return errors.New("expected an A2A catalog route")
			}
			for i := 0; i < len(pin.Content); i += 2 {
				name, value := pin.Content[i].Value, pin.Content[i+1]
				if name != "agent_id" && name != "policy_sha256" && name != "expires_at" {
					return errors.New("unknown A2A catalog setting")
				}
				if name == "expires_at" && value.Tag == "!!timestamp" {
					continue
				}
				if value.Tag != "!!str" {
					return errors.New("invalid A2A catalog value")
				}
			}
		case "backends_after_catalog_read":
			list := fieldsByName[key]
			if list.Kind != yaml.SequenceNode || len(list.Content) == 0 {
				return errors.New("backends_after_catalog_read requires a nonempty list")
			}
			for _, item := range list.Content {
				if item.Tag != "!!str" {
					return errors.New("backends_after_catalog_read accepts only backend names")
				}
			}
		case "name", "client", "token_env", "operators", "profiles", "mcp_catalog":
		default:
			return errors.New("unknown agent runner setting")
		}
	}
	catalog, present := fieldsByName["mcp_catalog"]
	if !present && r.MCPCatalog == nil {
		return nil
	}
	if catalog.Kind != yaml.MappingNode || r.MCPCatalog == nil {
		return errors.New("expected an MCP catalog registration")
	}
	fields := catalog.Content
	for i := 0; i < len(fields); i += 2 {
		switch fields[i].Value {
		case "revision":
			if fields[i+1].Tag != "!!int" || fields[i+1].Value != strconv.FormatUint(r.MCPCatalog.Revision, 10) {
				return errors.New("expected a decimal MCP catalog revision")
			}
		case "server_id", "protocol_version", "schema_sha256", "binary_sha256", "resource_sha256":
		default:
			return errors.New("unknown MCP catalog setting")
		}
	}
	return nil
}

var runnerTokenEnv = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ResolveRunnerTokens returns only the exact values checked for collisions.
// Secrets never enter the config object or its serialized representations.
func (c *Config) ResolveRunnerTokens() (map[string]string, error) {
	tokens := make(map[string]string)
	if err := c.validateEnterprise(tokens); err != nil {
		return nil, err
	}
	return tokens, nil
}

func (c *Config) validateAgentControls(tokens map[string]string) error {
	cfg := c.AgentControls
	registered := false
	for _, runner := range cfg.Runners {
		if names := runner.BackendsAfterCatalogRead; names != nil {
			if cfg.Mode != "enforce" || len(names) == 0 {
				return errors.New("backends_after_catalog_read requires enforce mode and at least one backend")
			}
			seen := make(map[string]bool, len(names))
			for _, name := range names {
				if _, ok := c.Backends[name]; !ok || name == "" || name == "*" || strings.TrimSpace(name) != name || seen[name] {
					return errors.New("backends_after_catalog_read requires distinct configured backend names")
				}
				seen[name] = true
			}
		}
		if a := runner.A2ACatalog; a != nil {
			if cfg.Mode != "enforce" || !a.Valid() || runner.MCPCatalog != nil || len(runner.Profiles) != 1 || runner.Profiles[0] != "reader" || len(runner.BackendsAfterCatalogRead) == 0 {
				return errors.New("A2A catalog requires a dedicated pinned reader in enforce mode with backends_after_catalog_read")
			}
		}
		if r := runner.MCPCatalog; r != nil {
			if registered || cfg.Mode != "enforce" || !r.Valid() || len(runner.Profiles) != 1 || runner.Profiles[0] != "reader" {
				return errors.New("MCP catalog requires one pinned reader runner in enforce mode")
			}
			registered = true
		}
	}
	if cfg.MaxEventBytes < 0 {
		return errors.New("agent_controls.max_event_bytes cannot be negative")
	}
	if cfg.Mode != "enforce" && (cfg.ToolPolicy.Enabled || c.Approvals.Requires(approval.ToolAction)) {
		return errors.New("tool policy and tool reviews require agent_controls.mode enforce")
	}
	switch cfg.Mode {
	case "", "off":
		return nil
	case "observe":
	case "enforce":
		if !c.Policy.Enabled || c.Policy.Mode == "audit" || c.Session.Agreement.EffectiveMode() != "enforce" || !c.Storage.Enabled || c.WebSocket.Enabled || strings.EqualFold(c.Session.Header, "X-Elida-Agent-Turn") || strings.EqualFold(c.Session.Header, approval.Header) {
			return errors.New("tool authorization requires enforced policy and session agreements, history, a distinct session header and WebSocket disabled")
		}
	default:
		return errors.New("agent_controls.mode must be off, observe or enforce")
	}
	auth := c.Proxy.Auth
	oidc := c.Control.Auth.OIDC
	if !oidc.Enabled || c.Session.Store != "memory" || !auth.Enabled || len(validateProxyAuthKeys(auth)) != 0 || auth.APIKey != "" || len(auth.TrustedNetworks) != 0 {
		return errors.New("agent controls require OIDC, memory sessions and named proxy keys without bypass")
	}
	if !filepath.IsAbs(cfg.Socket) || filepath.Clean(cfg.Socket) != cfg.Socket || len(cfg.Runners) == 0 {
		return errors.New("agent controls require an absolute socket path and at least one runner")
	}
	clients := map[string]bool{}
	for _, key := range auth.Keys {
		if !usableCredential(key.Key) {
			return errors.New("agent controls require resolved proxy credentials")
		}
		clients[key.Name] = true
	}
	groupOperator := false
	for _, role := range oidc.GroupRoles {
		groupOperator = groupOperator || role == "operator"
	}
	for _, r := range cfg.Runners {
		if !proxyClientName.MatchString(r.Name) || tokens[r.Name] != "" || !clients[r.Client] || len(r.Operators) == 0 || len(r.Profiles) == 0 {
			return errors.New("each runner needs a unique name, a distinct named proxy client, operators and profiles")
		}
		delete(clients, r.Client)
		for _, sub := range r.Operators {
			role := oidc.SubjectRoles[sub]
			if sub == "" || strings.TrimSpace(sub) != sub || role != "operator" && (role != "" || !groupOperator) {
				return errors.New("runner requires assigned OIDC operators")
			}
		}
		for _, profile := range r.Profiles {
			if !proxyClientName.MatchString(profile) {
				return errors.New("invalid runner profile")
			}
		}
		token := os.Getenv(r.TokenEnv)
		if !runnerTokenEnv.MatchString(r.TokenEnv) || !usableCredential(token) || strings.IndexFunc(token, func(c rune) bool { return c < 33 || c > 126 }) >= 0 {
			return errors.New("runner token_env must reference a resolved bearer credential")
		}
		for _, b := range c.Backends {
			if token == b.APIKey {
				return errors.New("runner credentials must differ from backend credentials")
			}
		}
		tokens[r.Name] = token
	}
	return nil
}
