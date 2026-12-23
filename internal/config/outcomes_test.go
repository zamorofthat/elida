package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOutcomeReporterValidation(t *testing.T) {
	const base = `listen: "127.0.0.1:8080"
backend: http://localhost:11434
proxy:
  auth:
    enabled: true
    keys: [{name: a, key: agent-key}]
storage: {enabled: true}
control:
  enabled: true
  auth: {enabled: true, api_key: admin-key}
  outcome_reporters:
    - {client: a, name: ci, key: "${TEST_REPORTER}"}
`
	t.Setenv("TEST_REPORTER", "scoped-report-key")
	t.Setenv("TEST_REVIEWER", "private-review-key")
	for _, tc := range []struct{ name, old, new string }{
		{"valid", "", ""},
		{"review enabled", "name: ci", `name: ci, reviewer: owner, reviewer_key: "${TEST_REVIEWER}"`},
		{"no reviewer", "name: ci", "name: ci, reviewer_key: review-only"},
		{"no reviewer key", "name: ci", "name: ci, reviewer: owner"},
		{"invalid reviewer", "name: ci", "name: ci, reviewer: bad name, reviewer_key: review-only"},
		{"reporter reuse", "name: ci", "name: ci, reviewer: owner, reviewer_key: scoped-report-key"},
		{"admin reuse", "name: ci", "name: ci, reviewer: owner, reviewer_key: admin-key"},
		{"proxy reuse", "name: ci", "name: ci, reviewer: owner, reviewer_key: agent-key"},
		{"shared review key", "", "    - {client: a, name: other, key: unique-key, reviewer: owner, reviewer_key: scoped-report-key}\n"},
		{"missing client", "client: a", "client: missing"},
		{"no control auth", "enabled: true, api_key", "enabled: false, api_key"},
		{"no storage", "storage: {enabled: true}", "storage: {enabled: false}"},
		{"empty key", "${TEST_REPORTER}", ""},
		{"unresolved", "${TEST_REPORTER}", "${TEST_REPORTER_MISSING}"},
		{"control key", "${TEST_REPORTER}", "admin-key"},
		{"agent key", "${TEST_REPORTER}", "agent-key"},
		{"duplicate key", "", "    - {client: a, name: other, key: scoped-report-key}\n"},
		{"duplicate identity", "", "    - {client: a, name: ci, key: different}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := base + tc.new
			if tc.old != "" {
				raw = strings.Replace(base, tc.old, tc.new, 1)
			}
			path := filepath.Join(t.TempDir(), "cfg.yaml")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.name == "valid" || tc.name == "review enabled" {
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "review enabled" && cfg.Control.OutcomeReporters[0].ReviewerKey != "private-review-key" {
					t.Fatal("reviewer key was not resolved")
				}
				if len(cfg.Control.OutcomeReporters) != 1 || cfg.Control.OutcomeReporters[0].Key != "scoped-report-key" {
					t.Fatal("reporter key was not resolved")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "control.outcome_reporters") {
				t.Fatalf("expected reporter validation failure, got %v", err)
			}
			if strings.Contains(err.Error(), "scoped-report-key") {
				t.Fatal("validation exposed key")
			}
		})
	}
}
