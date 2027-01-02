package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type KVWeights struct {
	Affinity float64 `yaml:"affinity"`
	Queue    float64 `yaml:"queue"`
	Usage    float64 `yaml:"kv_usage"`
}
type KVEvents struct {
	Endpoints  map[string]string `yaml:"endpoints"`
	Topic      string            `yaml:"topic"`
	StaleAfter time.Duration     `yaml:"stale_after"`
}
type KVConfig struct {
	TokenizerSocket     string        `yaml:"tokenizer_socket"`
	TokenizerTimeout    time.Duration `yaml:"tokenizer_timeout"`
	BlockSize           int           `yaml:"block_size"`
	Events              KVEvents      `yaml:"events"`
	Levels              []string      `yaml:"levels"`
	FingerprintMessages int           `yaml:"fingerprint_messages"`
	Weights             *KVWeights    `yaml:"weights"`
	Enabled             bool          `yaml:"enabled"`
	SpillQueueDepth     int           `yaml:"spill_queue_depth"`
	MetricsInterval     time.Duration `yaml:"metrics_interval"`
	TTL                 time.Duration `yaml:"ttl"`
	MaxEntries          int           `yaml:"prefix_index_max_entries"`
}

func (c *Config) ValidateKV() error {
	if err := c.validateIsolation(); err != nil {
		return err
	}
	k := c.KV
	if !k.Enabled {
		return nil
	}
	if k.SpillQueueDepth < 0 || k.MaxEntries < 0 || k.TTL < 0 || k.MetricsInterval < 0 {
		return fmt.Errorf("negative KV routing limit")
	}
	if k.FingerprintMessages < 0 || k.FingerprintMessages > 64 {
		return fmt.Errorf("fingerprint_messages must be between 0 and 64")
	}
	if k.Weights != nil {
		for _, w := range []float64{k.Weights.Affinity, k.Weights.Queue, k.Weights.Usage} {
			if w < 0 || math.IsNaN(w) || math.IsInf(w, 0) {
				return fmt.Errorf("invalid KV weight")
			}
		}
	}
	for _, level := range k.Levels {
		switch level {
		case "tokens":
			if !c.Isolation.Enabled || !filepath.IsAbs(k.TokenizerSocket) || k.TokenizerTimeout < 0 || k.BlockSize < 1 || k.BlockSize > 4096 {
				return fmt.Errorf("tokens requires isolation, an absolute tokenizer_socket, valid timeout and block_size between 1 and 4096")
			}
		case "events":
			if len(k.Events.Endpoints) == 0 || k.Events.StaleAfter < 0 {
				return fmt.Errorf("invalid KV event settings")
			}
			for name, endpoint := range k.Events.Endpoints {
				u, err := url.Parse(endpoint)
				if c.Backends[name].KVGroup == "" || err != nil || u.Scheme != "tcp" || u.Hostname() == "" || u.Port() == "" || u.User != nil {
					return fmt.Errorf("invalid event backend or endpoint %q", name)
				}
			}
		case "session":
		case "prefix":
			if !c.Isolation.Enabled {
				return fmt.Errorf("prefix routing requires enabled cache isolation")
			}
		default:
			return fmt.Errorf("unknown KV routing level %q", level)
		}
	}
	groups := 0
	for name, b := range c.Backends {
		if b.KVGroup == "" {
			continue
		}
		groups++
		if b.Type != "openai" || len(b.Models) == 0 {
			return fmt.Errorf("KV backend %s requires openai format and explicit models", name)
		}
		if b.MetricsURL != "" {
			u, err := url.Parse(b.MetricsURL)
			if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
				return fmt.Errorf("invalid metrics URL for %s", name)
			}
		}
	}
	if groups == 0 {
		return fmt.Errorf("kv_routing requires backend kv_group")
	}
	return nil
}

// CacheIdentity is an operator mapping from a named proxy key to a domain.
type CacheIdentity struct {
	Tenant string `yaml:"tenant"`
	Zone   string `yaml:"zone"`
}
type IsolationConfig struct {
	Enabled       bool                     `yaml:"enabled"`
	Mode          string                   `yaml:"mode"`
	Deployment    string                   `yaml:"deployment"`
	SaltSecretRef string                   `yaml:"salt_secret_ref"`
	Clients       map[string]CacheIdentity `yaml:"clients"`
	SessionRisk   float64                  `yaml:"session_risk_threshold"`
}

func (c *Config) validateIsolation() error {
	i := c.Isolation
	if !i.Enabled {
		return nil
	}
	switch i.Mode {
	case "", "tenant", "shared", "zone", "session":
	default:
		return fmt.Errorf("invalid cache isolation mode")
	}
	if i.Deployment == "" || !strings.HasPrefix(i.SaltSecretRef, "env:") || len(os.Getenv(strings.TrimPrefix(i.SaltSecretRef, "env:"))) < 32 {
		return fmt.Errorf("cache isolation requires deployment and env: salt_secret_ref with at least 32 bytes")
	}
	if i.SessionRisk < 0 || math.IsNaN(i.SessionRisk) || math.IsInf(i.SessionRisk, 0) {
		return fmt.Errorf("invalid session risk threshold")
	}
	if len(validateProxyAuthKeys(c.Proxy.Auth)) != 0 || strings.Contains(c.Proxy.Auth.APIKey, "${") {
		return fmt.Errorf("invalid proxy credentials for cache isolation")
	}
	for _, key := range c.Proxy.Auth.Keys {
		if strings.Contains(key.Key, "${") {
			return fmt.Errorf("unresolved proxy credential for %q", key.Name)
		}
	}
	if i.Mode != "shared" || i.SessionRisk > 0 {
		if !c.Proxy.Auth.Enabled || len(c.Proxy.Auth.Keys) == 0 {
			return fmt.Errorf("cache isolation requires named proxy keys")
		}
		for _, key := range c.Proxy.Auth.Keys {
			id := i.Clients[key.Name]
			if key.Key == "" || key.Name == "" || (i.Mode != "shared" && id.Tenant == "") || (i.Mode == "zone" && id.Zone == "") {
				return fmt.Errorf("missing cache identity or credential for %q", key.Name)
			}
		}
	}
	if len(c.Backends) == 0 {
		return fmt.Errorf("cache isolation requires verified backends")
	}
	for name, b := range c.Backends {
		if b.Type != "openai" || !b.CacheSaltVerified {
			return fmt.Errorf("backend %s lacks verified chat cache salt support", name)
		}
	}
	return nil
}
