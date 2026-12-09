package config

import (
	"slices"
	"testing"

	"elida/internal/framework"
)

func allPresets() [][]PolicyRule {
	return [][]PolicyRule{getMinimalPreset(), getCodingAgentPreset(), getStandardPreset(), getStrictPreset(), getMCPPreset()}
}

func TestEveryPresetRuleIsTagged(t *testing.T) {
	byName := map[string][]string{}
	for _, preset := range allPresets() {
		for _, r := range preset {
			if len(r.Frameworks) == 0 {
				t.Errorf("%s has no framework tags", r.Name)
			}
			for _, tag := range r.Frameworks {
				if _, err := framework.Parse(tag); err != nil {
					t.Errorf("%s: %v", r.Name, err)
				}
			}
			if prev, ok := byName[r.Name]; ok && !slices.Equal(prev, r.Frameworks) {
				t.Errorf("%s is tagged differently in two presets: %v and %v", r.Name, prev, r.Frameworks)
			}
			byName[r.Name] = r.Frameworks
		}
	}
	if len(byName) != 71 {
		t.Errorf("checked %d distinct preset rules; want 71", len(byName))
	}
}

func TestPresetTagSpotChecks(t *testing.T) {
	want := map[string][]string{
		"block_dangerous_tools":              {"owasp-llm-2026:LLM03", "owasp-agentic-2026:ASI02", "mitre-atlas:AML.T0053"},
		"prompt_injection_jailbreak_request": {"owasp-llm-2026:LLM01", "owasp-agentic-2026:ASI01", "mitre-atlas:AML.T0054"},
		"secret_in_request":                  {"owasp-llm-2026:LLM02", "mitre-atlas:AML.T0055"},
		"output_sql_content":                 {"owasp-llm-2026:LLM10"},
		"mcp07_initialize_without_auth":      {"owasp-mcp-2025:MCP07"},
		"rate_limit_high":                    {"owasp-llm-2026:LLM06", "mitre-atlas:AML.T0034"},
	}
	found := map[string]bool{}
	for _, preset := range allPresets() {
		for _, r := range preset {
			if w, ok := want[r.Name]; ok {
				found[r.Name] = true
				if !slices.Equal(r.Frameworks, w) {
					t.Errorf("%s = %v, want %v", r.Name, r.Frameworks, w)
				}
			}
		}
	}
	for name := range want {
		if !found[name] {
			t.Errorf("%s is not in any preset", name)
		}
	}
}
