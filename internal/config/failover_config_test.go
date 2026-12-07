package config

import (
	"os"
	"path/filepath"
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
