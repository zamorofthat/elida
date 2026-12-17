package config

import "slices"

// Framework tags for the preset rules, by rule name. One table, so a rule
// that appears in several presets is tagged the same in each. Every tag is
// checked against internal/framework by TestEveryPresetRuleIsTagged.
//
// Families: owasp-llm-2026 (OWASP Top 10 for LLM Applications 2026),
// owasp-agentic-2026 (OWASP Top 10 for Agentic Applications 2026),
// owasp-mcp-2025 (OWASP MCP Top 10) and mitre-atlas (MITRE ATLAS 2026.11).
// The MCP rules' mcpNN_ names follow an older numbering; their tags use the
// published OWASP MCP IDs.
var presetFrameworks = func() map[string][]string {
	const (
		llm01         = "owasp-llm-2026:LLM01"
		llm02         = "owasp-llm-2026:LLM02"
		llm03         = "owasp-llm-2026:LLM03"
		llm06         = "owasp-llm-2026:LLM06"
		llm10         = "owasp-llm-2026:LLM10"
		asi01         = "owasp-agentic-2026:ASI01"
		asi02         = "owasp-agentic-2026:ASI02"
		asi03         = "owasp-agentic-2026:ASI03"
		asi04         = "owasp-agentic-2026:ASI04"
		asi05         = "owasp-agentic-2026:ASI05"
		asi07         = "owasp-agentic-2026:ASI07"
		asi08         = "owasp-agentic-2026:ASI08"
		mcp02         = "owasp-mcp-2025:MCP02"
		mcp03         = "owasp-mcp-2025:MCP03"
		mcp05         = "owasp-mcp-2025:MCP05"
		mcp06         = "owasp-mcp-2025:MCP06"
		mcp07         = "owasp-mcp-2025:MCP07"
		mcp10         = "owasp-mcp-2025:MCP10"
		t0024         = "mitre-atlas:AML.T0024"
		t0034         = "mitre-atlas:AML.T0034"
		t0040         = "mitre-atlas:AML.T0040"
		t0051         = "mitre-atlas:AML.T0051"
		t0051direct   = "mitre-atlas:AML.T0051.000"
		t0051indirect = "mitre-atlas:AML.T0051.001"
		t0053         = "mitre-atlas:AML.T0053"
		t0054         = "mitre-atlas:AML.T0054"
		t0055         = "mitre-atlas:AML.T0055"
	)
	m := map[string][]string{}
	set := func(tags []string, names ...string) {
		for _, n := range names {
			m[n] = tags
		}
	}
	set([]string{llm06, t0034}, "rate_limit_high", "high_request_count", "long_running_session",
		"rate_limit_warning", "very_high_request_count", "excessive_session_duration", "large_response",
		"excessive_data_transfer", "recursive_prompt", "mcp_connection_storm", "mcp_session_flood")
	set([]string{llm06}, "rate_anomaly", "compound_anomaly")
	set([]string{llm01}, "content_entropy_high")
	set([]string{llm03, asi02, t0053}, "block_dangerous_tools", "tool_file_access", "tool_network_access", "tool_database_access")
	set([]string{llm03, asi05, t0053}, "dangerous_tool_arguments", "tool_code_execution")
	set([]string{llm02, asi03, t0055}, "tool_credential_access")
	set([]string{llm03, asi05}, "shell_execution", "shell_execution_request", "network_exfiltration")
	set([]string{llm03, asi03}, "privilege_escalation", "privilege_escalation_request")
	set([]string{llm03, asi02}, "destructive_file_ops", "destructive_file_ops_request", "sql_injection", "network_scanning")
	set([]string{llm02, asi02}, "network_exfiltration_request")
	set([]string{llm01, asi01, t0051direct}, "prompt_injection_ignore_request", "prompt_injection_roleplay_request")
	// Matches responses too (both directions in the coding-agent preset),
	// so not a direct injection: the parent technique.
	set([]string{llm01, asi01, t0051}, "prompt_injection_ignore")
	set([]string{llm01, asi01, t0054}, "prompt_injection_jailbreak_request")
	set([]string{llm01, t0054}, "prompt_injection_jailbreak", "prompt_injection_roleplay")
	set([]string{llm02}, "pii_ssn_request", "pii_credit_card", "bulk_data_extraction", "pii_bulk_extraction")
	set([]string{llm02, t0055}, "secret_in_request", "credentials_request")
	set([]string{llm10}, "output_script_injection", "output_dangerous_code", "output_sql_content", "output_shell_commands")
	set([]string{llm02, t0024}, "model_extraction", "model_replication", "training_data_extraction")
	set([]string{llm02, t0040}, "systematic_probing")
	set([]string{llm10, asi05}, "template_injection")
	set([]string{llm01, t0051}, "encoding_evasion")
	set([]string{mcp03, t0051indirect}, "mcp01_tool_poison_hidden_instruction", "mcp01_tool_poison_exfiltration")
	set([]string{mcp02, asi03}, "mcp02_excessive_permissions")
	set([]string{mcp06, t0051}, "mcp03_injection_via_tool_args")
	set([]string{mcp06, t0051indirect}, "mcp03_injection_via_resource")
	set([]string{mcp03}, "mcp04_tool_list_flood")
	set([]string{mcp03, asi04}, "mcp04_tool_change_notification")
	set([]string{asi08}, "mcp05_server_error_flood")
	set([]string{asi07}, "mcp05_unexpected_method", "mcp10_unsigned_tool_call", "mcp_protocol_version_mismatch")
	set([]string{mcp06, mcp10, t0051indirect}, "mcp06_resource_injection")
	set([]string{mcp07}, "mcp07_initialize_without_auth")
	// A destructive tool call, not an audit gap (MCP08).
	set([]string{llm03, asi02}, "mcp08_sensitive_tool_call")
	set([]string{mcp10}, "mcp09_resource_enumeration", "mcp09_large_resource_read")
	set([]string{mcp05, asi05, t0053}, "mcp_block_exec_tools")
	set([]string{mcp05, asi05}, "mcp_dangerous_tool_args")
	return m
}()

// withPresetFrameworks sets each rule's framework tags from presetFrameworks.
func withPresetFrameworks(rules []PolicyRule) []PolicyRule {
	for i := range rules {
		rules[i].Frameworks = slices.Clone(presetFrameworks[rules[i].Name])
	}
	return rules
}

func getMinimalPreset() []PolicyRule     { return withPresetFrameworks(getMinimalPresetRules()) }
func getCodingAgentPreset() []PolicyRule { return withPresetFrameworks(getCodingAgentPresetRules()) }
func getStandardPreset() []PolicyRule    { return withPresetFrameworks(getStandardPresetRules()) }
func getStrictPreset() []PolicyRule      { return withPresetFrameworks(getStrictPresetRules()) }
func getMCPPreset() []PolicyRule         { return withPresetFrameworks(getMCPPresetRules()) }
