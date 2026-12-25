package pdp

import (
	"strings"
	"testing"
	"time"
)

func TestDisabledByDefault(t *testing.T) {
	if c, err := New(Config{}); c != nil || err != nil {
		t.Fatalf("disabled client = %v, %v", c, err)
	}
}

func TestValidateConfig(t *testing.T) {
	for _, endpoint := range []string{
		"https://pdp.example/v1/data/elida", "http://127.0.0.1:8181", "http://[::1]/x", "http://localhost:8181",
	} {
		cfg := Config{Enabled: true, Endpoint: endpoint}
		if err := cfg.Validate(); err != nil {
			t.Errorf("valid endpoint %q rejected: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"", "/relative", "https://:443", "ftp://127.0.0.1", "http://pdp.example",
		"http://localhost.example", "http://0.0.0.0", "https://pdp.example:65536",
		"https://user:secret@pdp.example", "https://pdp.example?token=secret",
		"https://pdp.example/#secret", "https://pdp.example/%secret",
	} {
		cfg := Config{Enabled: true, Endpoint: endpoint}
		if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected sanitized error for %q, got %v", endpoint, err)
		}
	}
	for _, timeout := range []time.Duration{-1, 31 * time.Second} {
		cfg := Config{Enabled: true, Endpoint: "https://pdp.example", Timeout: timeout}
		if _, err := New(cfg); err == nil {
			t.Errorf("accepted timeout %s", timeout)
		}
	}
}

func TestValidateAndResolveToken(t *testing.T) {
	cfg := Config{Enabled: true, Endpoint: "https://pdp.example", TokenEnv: "ELIDA_TEST_PDP_TOKEN"}
	t.Setenv(cfg.TokenEnv, "")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("static validation should not require a token: %v", err)
	}
	if _, err := cfg.ValidateAndResolveToken(); err == nil {
		t.Fatal("accepted missing token")
	}
	t.Setenv(cfg.TokenEnv, "policy-token")
	if token, err := cfg.ValidateAndResolveToken(); err != nil || token != "policy-token" {
		t.Fatalf("expected resolved token, got error %v", err)
	}
	cfg.Enabled = false
	if token, err := cfg.ValidateAndResolveToken(); err != nil || token != "" {
		t.Fatalf("disabled policy should ignore token, got error %v", err)
	}
}

func TestRejectInvalidTokenConfiguration(t *testing.T) {
	cfg := Config{Enabled: true, Endpoint: "https://pdp.example", TokenEnv: "secret=value"}
	if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("expected sanitized token_env error, got %v", err)
	}
	cfg.TokenEnv = "ELIDA_TEST_PDP_TOKEN"
	for _, token := range []string{"", "secret\r\nX-Untrusted: 1", "  "} {
		t.Setenv(cfg.TokenEnv, token)
		if _, err := New(cfg); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected sanitized token error, got %v", err)
		}
	}
}
