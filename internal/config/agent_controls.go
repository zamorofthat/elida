package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"elida/internal/approval"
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
	Name      string   `yaml:"name"`
	Client    string   `yaml:"client"`
	TokenEnv  string   `yaml:"token_env"`
	Operators []string `yaml:"operators"`
	Profiles  []string `yaml:"profiles"`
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
