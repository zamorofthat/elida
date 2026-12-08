package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFailoverConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Failover.Enabled {
		t.Error("failover must default to disabled")
	}
	if cfg.Failover.MaxRetries != 2 {
		t.Errorf("MaxRetries default = %d, want 2", cfg.Failover.MaxRetries)
	}
}

func TestFailoverConfigLoadsFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "elida.yaml")
	yaml := "listen: \"127.0.0.1:0\"\nbackend: \"http://127.0.0.1:1\"\n" +
		"failover:\n  enabled: true\n  max_retries: 3\n  fallback_order: [local, nemotron]\n" +
		"backends:\n  local:\n    url: \"http://127.0.0.1:1\"\n    type: openai\n    default: true\n" +
		"  nemotron:\n    url: \"https://integrate.api.nvidia.com/v1\"\n    type: openai\n" +
		"    model: \"nvidia/llama-3.3-nemotron-super-49b-v1\"\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Failover.Enabled || cfg.Failover.MaxRetries != 3 {
		t.Errorf("failover block not loaded: %+v", cfg.Failover)
	}
	if got := cfg.Failover.FallbackOrder; len(got) != 2 || got[0] != "local" {
		t.Errorf("fallback_order = %v", got)
	}
	if cfg.Backends["nemotron"].Model != "nvidia/llama-3.3-nemotron-super-49b-v1" {
		t.Errorf("backend model not loaded: %q", cfg.Backends["nemotron"].Model)
	}
}

func TestFailoverDetectionSettingsLoadFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "elida.yaml")
	yaml := "listen: \"127.0.0.1:0\"\nbackend: \"http://127.0.0.1:1\"\n" +
		"failover:\n  enabled: true\n  first_byte_timeout: 30s\n  max_retry_after: 10s\n" +
		"backends:\n  local:\n    url: \"http://127.0.0.1:1\"\n    type: openai\n    default: true\n" +
		"    context_window: 128000\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Failover.FirstByteTimeout != 30*time.Second || cfg.Failover.MaxRetryAfter != 10*time.Second {
		t.Errorf("failover detection settings not loaded: %+v", cfg.Failover)
	}
	if got := cfg.Backends["local"].ContextWindow; got != 128000 {
		t.Errorf("context_window = %d, want 128000", got)
	}
}

// Both limits are off unless set, so enabling failover alone changes nothing
// about what counts as a failure.
func TestFailoverDetectionSettingsDefaultToOff(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Failover.FirstByteTimeout != 0 || cfg.Failover.MaxRetryAfter != 0 {
		t.Errorf("first_byte_timeout=%v max_retry_after=%v, want both 0", cfg.Failover.FirstByteTimeout, cfg.Failover.MaxRetryAfter)
	}
}

func crossFormatConfig(t *testing.T, crossFormat, fallback string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "elida.yaml")
	yaml := "listen: \"127.0.0.1:0\"\nbackend: \"http://127.0.0.1:1\"\n" +
		"failover:\n  enabled: true\n  cross_format:\n" + crossFormat +
		"backends:\n  claude:\n    url: \"http://127.0.0.1:1\"\n    type: anthropic\n    default: true\n" +
		"  local:\n    url: \"http://127.0.0.1:2\"\n" + fallback
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestCrossFormatFailoverLoadsFromYAML(t *testing.T) {
	cfg, err := crossFormatConfig(t, "    enabled: true\n    allow: [local]\n",
		"    type: openai\n    api_key: k\n    model: m\n    max_output_tokens: 8192\n")
	if err != nil {
		t.Fatal(err)
	}
	cf := cfg.Failover.CrossFormat
	if !cf.Enabled || len(cf.Allow) != 1 || cf.Allow[0] != "local" {
		t.Errorf("cross_format = %+v, want enabled with local allowed", cf)
	}
	if got := cfg.Backends["local"].MaxOutputTokens; got != 8192 {
		t.Errorf("max_output_tokens = %d, want 8192", got)
	}
	if DefaultConfig().Failover.CrossFormat.Enabled {
		t.Error("cross-format failover is on by default")
	}
}

// A name in allow that is no backend is a typo that would leave the
// operator believing a fallback is in place.
func TestCrossFormatAllowMustNameBackends(t *testing.T) {
	_, err := crossFormatConfig(t, "    enabled: true\n    allow: [locl]\n", "    type: openai\n    api_key: k\n")
	if err == nil || !strings.Contains(err.Error(), "locl") {
		t.Errorf("err = %v, want one naming the unknown backend", err)
	}
}

// An allowed backend that can never be used is reported, not refused: the
// rest of the configuration still works.
func TestCrossFormatAllowWarnsAboutUnusableBackends(t *testing.T) {
	cases := map[string]struct{ fallback, want string }{
		"no key of its own":    {"    type: openai\n    model: m\n", "api_key"},
		"a format not covered": {"    type: ollama\n    api_key: k\n    model: m\n", "ollama"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := crossFormatConfig(t, "    enabled: true\n    allow: [local]\n", c.fallback)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, w := range cfg.Validate().Warnings {
				found = found || (w.Field == "failover.cross_format.allow" && strings.Contains(w.Message, c.want))
			}
			if !found {
				t.Errorf("no warning mentioning %q: %+v", c.want, cfg.Validate().Warnings)
			}
		})
	}
}
