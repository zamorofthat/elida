package config

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func TestKVValidation(t *testing.T) {
	t.Setenv("KV_TEST_SECRET", strings.Repeat("s", 32))
	socket := filepath.Join(t.TempDir(), "tokenizer.sock")
	for _, tc := range []struct {
		want   string
		change func(*Config)
	}{
		{"", func(c *Config) {}},
		{"negative", func(c *Config) { c.KV.TTL = -1 }},
		{"fingerprint_messages", func(c *Config) { c.KV.FingerprintMessages = 65 }},
		{"weight", func(c *Config) { c.KV.Weights.Queue = math.NaN() }},
		{"tokens requires", func(c *Config) { c.KV.TokenizerSocket = "relative" }},
		{"event settings", func(c *Config) { c.KV.Events.Endpoints = nil }},
		{"event backend", func(c *Config) { c.KV.Events.Endpoints["a"] = "tcp://user@localhost:8888" }},
		{"unknown KV", func(c *Config) { c.KV.Levels = []string{"typo"} }},
		{"prefix routing", func(c *Config) { c.Isolation.Enabled = false }},
		{"explicit models", func(c *Config) {
			c.Isolation.Enabled = false
			c.KV.Levels = nil
			c.Backends["a"] = BackendConfig{KVGroup: "g"}
		}},
		{"metrics URL", func(c *Config) { b := c.Backends["a"]; b.MetricsURL = "file:///tmp/data"; c.Backends["a"] = b }},
		{"requires backend", func(c *Config) { c.Isolation.Enabled = false; c.KV.Levels = nil; c.Backends = nil }},
		{"isolation mode", func(c *Config) { c.Isolation.Mode = "typo" }},
		{"threshold", func(c *Config) { c.Isolation.SessionRisk = math.Inf(1) }},
		{"proxy credentials", func(c *Config) { c.Proxy.Auth.APIKey = "${UNSET}" }},
		{"named proxy keys", func(c *Config) { c.Proxy.Auth.Enabled = false; c.Proxy.Auth.Keys = nil }},
		{"identity", func(c *Config) { c.Isolation.Mode = "zone" }},
		{"verified backends", func(c *Config) { c.Backends = nil }},
		{"lacks verified", func(c *Config) { c.Backends["a"] = BackendConfig{Type: "openai"} }},
	} {
		t.Run(tc.want, func(t *testing.T) {
			c := &Config{
				Backends:  map[string]BackendConfig{"a": {Type: "openai", Models: []string{"m"}, KVGroup: "g", CacheSaltVerified: true, MetricsURL: "http://localhost:8000/metrics"}},
				KV:        KVConfig{Enabled: true, Weights: &KVWeights{Affinity: 1}, Levels: []string{"session", "prefix", "tokens", "events"}, BlockSize: 16, TokenizerSocket: socket, Events: KVEvents{Endpoints: map[string]string{"a": "tcp://localhost:5557"}}},
				Isolation: IsolationConfig{Enabled: true, Deployment: "test", SaltSecretRef: "env:KV_TEST_SECRET", Clients: map[string]CacheIdentity{"client": {Tenant: "team"}}},
			}
			c.Proxy.Auth.Enabled = true
			c.Proxy.Auth.Keys = []ProxyAuthKey{{Name: "client", Key: "test-key"}}
			tc.change(c)
			err := c.ValidateKV()
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}
