// Package fleet adds a restrictive, pull-only policy to customer-hosted
// proxies. An agent reports just its ID and applied revision. The manager
// records the time of receipt and can suspend the agent or limit its models.
// Local proxy checks still apply. One manager owns its policy file.
package fleet

import (
	"errors"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxAgents = 1024

var (
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	envPattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	tokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

// Config selects either the manager (agents and state_file) or a polling
// agent (manager_url, id and token_env). The zero value disables both.
type Config struct {
	Agents    []AgentConfig `yaml:"agents,omitempty" json:"agents,omitempty"`
	StateFile string        `yaml:"state_file,omitempty" json:"state_file,omitempty"`

	ManagerURL   string        `yaml:"manager_url,omitempty" json:"manager_url,omitempty"`
	ID           string        `yaml:"id,omitempty" json:"id,omitempty"`
	TokenEnv     string        `yaml:"token_env,omitempty" json:"token_env,omitempty"`
	PollInterval time.Duration `yaml:"poll_interval,omitempty" json:"poll_interval,omitempty"`
	MaxStale     time.Duration `yaml:"max_stale,omitempty" json:"max_stale,omitempty"`
}

// AgentConfig enrolls a single proxy. Only environment variable names
// belong in configuration, never the bearer tokens themselves.
type AgentConfig struct {
	ID       string `yaml:"id" json:"id"`
	TokenEnv string `yaml:"token_env" json:"token_env"`
}

func (c Config) IsManager() bool { return len(c.Agents) > 0 }
func (c Config) IsAgent() bool   { return c.ManagerURL != "" }

func (c *Config) defaults() {
	if c.PollInterval == 0 {
		c.PollInterval = 15 * time.Second
	}
	if c.MaxStale == 0 {
		c.MaxStale = 4 * c.PollInterval
	}
}

// Validate checks both configuration and availability of the credentials.
func (c Config) Validate() error {
	_, err := c.credentials()
	return err
}

// ValidateAdminToken prevents an agent credential from granting control access.
func (c Config) ValidateAdminToken(key string) error {
	if key == "" {
		return nil
	}
	if os.Getenv(c.TokenEnv) == key {
		return errors.New("fleet tokens must be distinct from other service credentials")
	}
	for _, a := range c.Agents {
		if os.Getenv(a.TokenEnv) == key {
			return errors.New("fleet tokens must be distinct from other service credentials")
		}
	}
	return nil
}

func (c Config) credentials() (map[string]string, error) {
	agents := c.Agents
	switch {
	case c.IsManager():
		if c.IsAgent() || c.ID != "" || c.TokenEnv != "" || c.PollInterval != 0 || c.MaxStale != 0 {
			return nil, errors.New("fleet manager and agent settings cannot be combined")
		}
		if len(agents) > maxAgents || strings.TrimSpace(c.StateFile) == "" {
			return nil, errors.New("fleet manager requires state_file and at most 1024 agents")
		}
	case c.IsAgent():
		if c.StateFile != "" || !validOrigin(c.ManagerURL) {
			return nil, errors.New("fleet agent requires an HTTPS manager_url origin and no state_file")
		}
		c.defaults()
		if c.PollInterval < time.Second || c.PollInterval > time.Hour ||
			c.MaxStale <= c.PollInterval || c.MaxStale > 24*time.Hour {
			return nil, errors.New("fleet poll_interval must be 1s–1h and max_stale must exceed it and be at most 24h")
		}
		agents = []AgentConfig{{ID: c.ID, TokenEnv: c.TokenEnv}}
	case c.ID != "" || c.TokenEnv != "" || c.PollInterval != 0 || c.MaxStale != 0 || c.StateFile != "":
		return nil, errors.New("incomplete fleet configuration")
	default:
		return nil, nil
	}

	tokens := make(map[string]string, len(agents))
	seen := make(map[string]bool, len(agents))
	for _, a := range agents {
		if !idPattern.MatchString(a.ID) || tokens[a.ID] != "" || !envPattern.MatchString(a.TokenEnv) {
			return nil, errors.New("fleet requires unique valid agent IDs and token_env variable names")
		}
		token := os.Getenv(a.TokenEnv)
		if len(token) < 32 || len(token) > 512 || !tokenPattern.MatchString(token) || seen[token] {
			return nil, errors.New("fleet requires a distinct 32–512 character bearer token in each token_env")
		}
		tokens[a.ID], seen[token] = token, true
	}
	return tokens, nil
}

func validOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(origin, "?#") ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() != "" {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return false
		}
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" || (u.Scheme == "http" && ip.IsLoopback())
}
