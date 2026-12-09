package policy

import (
	"slices"
	"testing"
)

func taggedEngine(tags map[string][]string) *Engine {
	return NewEngine(Config{
		Enabled: true,
		Mode:    "enforce",
		Rules: []Rule{
			{Name: "inject", Type: RuleTypeContentMatch, Target: RuleTargetRequest,
				Patterns: []string{"ignore previous instructions"}, Severity: SeverityWarning,
				Action: "flag", Frameworks: tags["inject"]},
			{Name: "no_shell", Type: RuleTypeToolBlocked, Patterns: []string{"shell"},
				Severity: SeverityCritical, Action: "flag", Frameworks: tags["no_shell"]},
		},
	})
}

func recordedFor(t *testing.T, e *Engine, sessionID, rule string) []Violation {
	t.Helper()
	fs := e.GetFlaggedSession(sessionID)
	if fs == nil {
		t.Fatalf("session %s is not flagged", sessionID)
	}
	var out []Violation
	for _, v := range fs.Violations {
		if v.RuleName == rule {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s violation recorded: %+v", rule, fs.Violations)
	}
	return out
}

func TestViolationCarriesItsRulesTags(t *testing.T) {
	tags := []string{"owasp-llm-2026:LLM01", "mitre-atlas:AML.T0051"}
	e := taggedEngine(map[string][]string{"inject": tags})
	e.EvaluateRequestContent("s1", "please ignore previous instructions now")
	if got := recordedFor(t, e, "s1", "inject")[0].Frameworks; !slices.Equal(got, tags) {
		t.Fatalf("Frameworks = %v, want %v", got, tags)
	}
}

func TestToolRuleViolationCarriesTags(t *testing.T) {
	tags := []string{"owasp-llm-2026:LLM03"}
	e := taggedEngine(map[string][]string{"no_shell": tags})
	e.EvaluateToolCalls("s2", []ToolCall{{Name: "shell", Arguments: `{"cmd":"ls"}`}})
	if got := recordedFor(t, e, "s2", "no_shell")[0].Frameworks; !slices.Equal(got, tags) {
		t.Fatalf("Frameworks = %v, want %v", got, tags)
	}
}

func TestPresetTagsOnAViolationAreKept(t *testing.T) {
	e := taggedEngine(map[string][]string{"inject": {"owasp-llm-2026:LLM01"}})
	e.RecordInstructionViolation("s3", Violation{RuleName: "inject", Severity: SeverityWarning,
		Frameworks: []string{"owasp-llm-2026:LLM08"}})
	if got := recordedFor(t, e, "s3", "inject")[0].Frameworks; !slices.Equal(got, []string{"owasp-llm-2026:LLM08"}) {
		t.Fatalf("Frameworks = %v; tags set on the violation must win", got)
	}
}

func TestReloadChangesTagsForNewViolationsOnly(t *testing.T) {
	e := taggedEngine(map[string][]string{"inject": {"owasp-llm-2026:LLM01"}})
	e.EvaluateRequestContent("s4", "ignore previous instructions")

	e.ReloadConfig(Config{Enabled: true, Mode: "enforce", Rules: []Rule{
		{Name: "inject", Type: RuleTypeContentMatch, Target: RuleTargetRequest,
			Patterns: []string{"ignore previous instructions"}, Severity: SeverityWarning,
			Action: "flag", Frameworks: []string{"owasp-agentic-2026:ASI01"}},
	}})
	if got := e.RuleFrameworks("inject"); !slices.Equal(got, []string{"owasp-agentic-2026:ASI01"}) {
		t.Fatalf("RuleFrameworks after reload = %v", got)
	}
	e.EvaluateRequestContent("s5", "ignore previous instructions")

	if got := recordedFor(t, e, "s4", "inject")[0].Frameworks; !slices.Equal(got, []string{"owasp-llm-2026:LLM01"}) {
		t.Errorf("violation recorded before the reload = %v; must keep its tags", got)
	}
	if got := recordedFor(t, e, "s5", "inject")[0].Frameworks; !slices.Equal(got, []string{"owasp-agentic-2026:ASI01"}) {
		t.Errorf("violation recorded after the reload = %v", got)
	}
}

func TestTagsAreCopiedNotShared(t *testing.T) {
	e := taggedEngine(map[string][]string{"inject": {"owasp-llm-2026:LLM01"}})
	got := e.RuleFrameworks("inject")
	got[0] = "changed"
	e.EvaluateRequestContent("s6", "ignore previous instructions")
	if v := recordedFor(t, e, "s6", "inject")[0]; v.Frameworks[0] != "owasp-llm-2026:LLM01" {
		t.Fatalf("Frameworks = %v; a caller's copy must not reach the engine", v.Frameworks)
	}
}

// A rule that fires again in the same session after a reload exports the
// tags in force when it fired last, like its EventID and Timestamp.
func TestReloadRetagsARuleThatFiresAgainInTheSameSession(t *testing.T) {
	e := taggedEngine(map[string][]string{"inject": {"owasp-llm-2026:LLM01"}})
	e.EvaluateRequestContent("s7", "ignore previous instructions")
	e.ReloadConfig(Config{Enabled: true, Mode: "enforce", Rules: []Rule{
		{Name: "inject", Type: RuleTypeContentMatch, Target: RuleTargetRequest,
			Patterns: []string{"ignore previous instructions"}, Severity: SeverityWarning,
			Action: "flag", Frameworks: []string{"owasp-agentic-2026:ASI01"}},
	}})
	e.EvaluateRequestContent("s7", "ignore previous instructions again")
	got := recordedFor(t, e, "s7", "inject")
	if last := got[len(got)-1].Frameworks; !slices.Equal(last, []string{"owasp-agentic-2026:ASI01"}) {
		t.Fatalf("after firing again post-reload, Frameworks = %v (entries %d)", last, len(got))
	}
}
