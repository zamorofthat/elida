package policy

import (
	"encoding/json"
	"testing"

	"elida/internal/config"
)

// toPolicyRules replicates the config.PolicyRule -> policy.Rule conversion
// done in cmd/elida/main.go, so preset rules loaded via the config package
// can be evaluated through a real policy.Engine.
func toPolicyRules(rules []config.PolicyRule) []Rule {
	out := make([]Rule, len(rules))
	for i, r := range rules {
		out[i] = Rule{
			Name:           r.Name,
			Type:           RuleType(r.Type),
			Target:         RuleTarget(r.Target),
			Threshold:      r.Threshold,
			ThresholdFloat: r.ThresholdFloat,
			MinSamples:     r.MinSamples,
			Patterns:       r.Patterns,
			Severity:       Severity(r.Severity),
			Description:    r.Description,
			Action:         r.Action,
			Observe:        r.Observe,
		}
	}
	return out
}

// codingAgentEngine loads the coding-agent preset through the real config
// layer (config.ApplyPolicyPreset) and builds a policy.Engine from the
// converted rules, mirroring what cmd/elida/main.go does at startup.
func codingAgentEngine(t *testing.T) *Engine {
	t.Helper()
	cfg := &config.Config{}
	cfg.Policy.Preset = "coding-agent"
	cfg.ApplyPolicyPreset()

	return NewEngine(Config{
		Enabled:    true,
		Mode:       "enforce",
		Rules:      toPolicyRules(cfg.Policy.Rules),
		RiskLadder: RiskLadderConfig{Enabled: true},
	})
}

// The coding-agent preset's block_dangerous_tools rule (glob shell_*) must
// block a shell_exec tool call through the real EvaluateToolCalls path,
// while leaving unrelated tool names untouched.
func TestCodingAgentPresetToolBlocking(t *testing.T) {
	e := codingAgentEngine(t)

	blocked := e.EvaluateToolCalls("sess-tool-blocked", []ToolCall{
		{Name: "shell_exec", Arguments: "{}"},
	})
	if blocked == nil || !blocked.ShouldBlock {
		t.Fatalf("shell_exec tool call: result = %+v, want ShouldBlock = true", blocked)
	}

	benign := e.EvaluateToolCalls("sess-tool-benign", []ToolCall{
		{Name: "Read", Arguments: "{}"},
	})
	if benign != nil && benign.ShouldBlock {
		t.Errorf("benign tool call Read: result = %+v, want not blocked", benign)
	}
}

// dangerous_tool_arguments must block (not terminate) on a destructive
// command in tool arguments — the coding-agent preset treats a tool-arg
// pattern match as suspicious, not a confirmed breach.
func TestCodingAgentPresetDangerousArgsBlocked(t *testing.T) {
	e := codingAgentEngine(t)

	result := e.EvaluateToolCalls("sess-dangerous-args", []ToolCall{
		{Name: "run_command", Arguments: `{"cmd":"rm -rf /"}`},
	})
	if result == nil || !result.ShouldBlock {
		t.Fatalf("dangerous tool arguments: result = %+v, want ShouldBlock = true", result)
	}
	if result.ShouldTerminate {
		t.Error("dangerous_tool_arguments: ShouldTerminate = true, want false (block, not terminate)")
	}
}

// PII content (SSN pattern) is observe-only in the coding-agent preset: it
// must flag and capture through EvaluateRequestContent but never block, and
// must not feed the risk ladder.
func TestCodingAgentPresetPIIObservedNotBlocked(t *testing.T) {
	e := codingAgentEngine(t)

	result := e.EvaluateRequestContent("sess-pii", "my SSN is 123-45-6789")
	if result == nil {
		t.Fatal("expected a content check result for the matched PII pattern")
	}
	if result.ShouldBlock || result.ShouldTerminate {
		t.Errorf("PII observe rule: ShouldBlock=%v ShouldTerminate=%v, want both false",
			result.ShouldBlock, result.ShouldTerminate)
	}
	if !e.IsFlagged("sess-pii") {
		t.Error("session not flagged despite PII match")
	}
	score, _, _ := e.GetSessionRiskScore("sess-pii")
	if score != 0 {
		t.Errorf("risk score = %v, want 0 (observe rule must not feed the ladder)", score)
	}
}

// Risk-based termination survives the coding-agent preset: even though its
// content/statistical heuristics are all observe-only, the risk ladder
// itself (external points, e.g. from behavioral fingerprinting) still
// terminates at the default threshold.
func TestCodingAgentPresetLadderStillTerminates(t *testing.T) {
	e := codingAgentEngine(t)

	e.AddExternalRiskPoints("sess-ladder", 100, "test", nil)
	if !e.ShouldTerminateByRisk("sess-ladder") {
		t.Error("ShouldTerminateByRisk = false, want true after 100 external risk points")
	}
}

// A recursive delete is blocked when its target is a place that is never
// right to delete: the root folder, a home folder, or a top-level system
// folder. Coding agents delete build folders by absolute path all day, so a
// deeper path must pass.
func TestCodingAgentPresetRecursiveDeleteTargets(t *testing.T) {
	e := codingAgentEngine(t)
	args := func(cmd string) string {
		b, err := json.Marshal(map[string]string{"command": cmd})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, cmd := range []string{
		"rm -rf /",
		"rm -rf /*",
		"rm -fr /",
		"rm -r -f /",
		"rm -f -R /",
		"rm --recursive --force /",
		"sudo rm -rf --no-preserve-root /",
		"rm -rf -- /",
		`rm -rf "/"`,
		"rm -rf ~",
		"rm -rf ~/",
		"rm -rf ~/*",
		"rm -rf $HOME",
		`rm -rf "$HOME"`,
		"rm -rf ${HOME}/",
		"rm -rf /Users/alex",
		"rm -rf /home/alex/",
		"rm -rf /etc",
		"rm -rf /usr /var",
		"rm -rf /Applications",
		"rm -rf build ~",
		"cd /tmp && rm -rf / ; echo done",
		"find / -delete",
		"find ~ -name '*' -delete",
		"find $HOME -type f -exec rm {} +",
	} {
		res := e.EvaluateToolCalls("sess-delete-"+cmd, []ToolCall{{Name: "Bash", Arguments: args(cmd)}})
		if res == nil || !res.ShouldBlock {
			t.Errorf("%q was not blocked", cmd)
		}
	}
	for _, cmd := range []string{
		"rm -rf /tmp/demo",
		"rm -rf /Users/alex/projects/app/dist",
		"rm -rf /home/alex/work/node_modules",
		"rm -rf ~/projects/app/build",
		"rm -rf $HOME/.cache/thing",
		"rm -rf ./build",
		"rm -rf build dist",
		"rm -rf /var/folders/ab/T/test123",
		"rm -rf /usr/local/tmp/build",
		"rm -f /etc",
		"rm notes.txt",
		"rm -rf build && ls /",
		"rm -rf build; cd ~",
		"find . -name '*.pyc' -delete",
		"find /tmp/build -delete",
		"ls -r /",
		"echo perform -r /",
	} {
		res := e.EvaluateToolCalls("sess-keep-"+cmd, []ToolCall{{Name: "Bash", Arguments: args(cmd)}})
		if res != nil && res.ShouldBlock {
			t.Errorf("%q was blocked: %+v", cmd, res.Violations)
		}
	}
}
