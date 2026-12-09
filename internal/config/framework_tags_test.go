package config

import (
	"strings"
	"testing"
)

func validationErrorFor(res *ValidationResult, field string) *ValidationError {
	for i := range res.Errors {
		if res.Errors[i].Field == field {
			return &res.Errors[i]
		}
	}
	return nil
}

func TestValidateRejectsAnUnknownFrameworkTag(t *testing.T) {
	c := defaults()
	c.Policy.Rules = []PolicyRule{{Name: "r", Type: "content_match", Patterns: []string{"x"}, Severity: "warning",
		Frameworks: []string{"owasp-llm-2026:LLM01", "owasp-llm-2026:LLM99"}}}
	res := c.Validate()
	e := validationErrorFor(res, "policy.rules[0].frameworks[1]")
	if e == nil || !strings.Contains(e.Message, `"LLM99" is not in owasp-llm-2026`) || e.Hint == "" {
		t.Fatalf("errors = %+v", res.Errors)
	}
	if validationErrorFor(res, "policy.rules[0].frameworks[0]") != nil {
		t.Fatal("a known tag must not be reported")
	}
}

func TestValidateAcceptsKnownFrameworkTags(t *testing.T) {
	c := defaults()
	c.Policy.Rules = []PolicyRule{{Name: "r", Type: "content_match", Patterns: []string{"x"}, Severity: "warning",
		Frameworks: []string{"owasp-llm-2026:LLM01", "mitre-atlas:AML.T0051.000"}}}
	for _, e := range c.Validate().Errors {
		if strings.Contains(e.Field, "frameworks") {
			t.Fatalf("unexpected error %+v", e)
		}
	}
}
