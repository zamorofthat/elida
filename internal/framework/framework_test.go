package framework_test

import (
	"fmt"
	"strings"
	"testing"

	"elida/internal/framework"
)

func TestParseKnownTags(t *testing.T) {
	cases := map[string]string{
		"owasp-llm-2026:LLM03":      "Excessive Agency",
		"owasp-agentic-2026:ASI02":  "Tool Misuse and Exploitation",
		"owasp-mcp-2025:MCP07":      "Insufficient Authentication & Authorization",
		"mitre-atlas:AML.T0051.000": "Direct",
	}
	for in, title := range cases {
		tag, err := framework.Parse(in)
		if err != nil || tag.Title != title || tag.String() != in {
			t.Errorf("Parse(%q) = %+v, %v; want title %q", in, tag, err, title)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for in, want := range map[string]string{
		"owasp-llm-2025:LLM01": `unknown framework "owasp-llm-2025" (known: mitre-atlas, owasp-agentic-2026, owasp-llm-2026, owasp-mcp-2025)`,
		"owasp-llm-2026:LLM11": `"LLM11" is not in owasp-llm-2026`,
		"LLM01":                `want <framework>:<id>`,
		"":                     `want <framework>:<id>`,
	} {
		if _, err := framework.Parse(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) err = %v; want it to contain %q", in, err, want)
		}
	}
}

func TestATLASSubTechniqueParent(t *testing.T) {
	sub, _ := framework.Parse("mitre-atlas:AML.T0051.000")
	parent, ok := sub.ParentTechnique()
	if !ok || parent.ID != "AML.T0051" || parent.Title != "LLM Prompt Injection" || !sub.ATLAS() {
		t.Fatalf("parent = %+v, %v", parent, ok)
	}
	top, _ := framework.Parse("mitre-atlas:AML.T0054")
	if _, ok := top.ParentTechnique(); ok {
		t.Fatal("a technique has no parent")
	}
	llm, _ := framework.Parse("owasp-llm-2026:LLM01")
	if llm.ATLAS() {
		t.Fatal("an OWASP tag is not an ATLAS tag")
	}
}

func TestOWASPListsAreComplete(t *testing.T) {
	prefixes := map[string]string{"owasp-llm-2026": "LLM", "owasp-agentic-2026": "ASI", "owasp-mcp-2025": "MCP"}
	for fam, prefix := range prefixes {
		for i := 1; i <= 10; i++ {
			id := fmt.Sprintf("%s%02d", prefix, i)
			if _, err := framework.Parse(fam + ":" + id); err != nil {
				t.Errorf("%s missing %s", fam, id)
			}
		}
	}
}
