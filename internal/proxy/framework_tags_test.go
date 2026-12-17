package proxy

import (
	"slices"
	"testing"

	"elida/internal/policy"
)

// A check returns its violations before the engine records them, so a
// block finding takes the rule's tags when the violation has none.
func TestBlockFindingsTakeTheRulesTags(t *testing.T) {
	engine := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{
		{Name: "no_shell", Type: policy.RuleTypeToolBlocked, Patterns: []string{"shell"}, Severity: policy.SeverityCritical,
			Action: "block", Frameworks: []string{"owasp-llm-2026:LLM03", "mitre-atlas:AML.T0053"}},
	}})
	p := &Proxy{policy: engine}
	if got := p.violationFrameworks(policy.Violation{RuleName: "no_shell"}); !slices.Equal(got, []string{"owasp-llm-2026:LLM03", "mitre-atlas:AML.T0053"}) {
		t.Fatalf("untagged violation got %v; want its rule's tags", got)
	}
	own := []string{"owasp-llm-2026:LLM01"}
	if got := p.violationFrameworks(policy.Violation{RuleName: "no_shell", Frameworks: own}); !slices.Equal(got, own) {
		t.Fatalf("tagged violation got %v; its own tags must win", got)
	}
	if got := (&Proxy{}).violationFrameworks(policy.Violation{RuleName: "no_shell"}); got != nil {
		t.Fatalf("no policy engine: got %v, want nil", got)
	}
}
