// Package framework is the catalog of security-framework IDs a policy rule
// can be tagged with. A tag is "<framework>:<id>", where the framework key
// names the edition, so IDs from different editions of the same list (the
// 2023 and 2026 OWASP LLM Top 10 number the same risks differently) cannot
// be confused.
//
// Only entries checked against the published source are listed. Adding one
// means checking it against the source named above its family.
package framework

import (
	"fmt"
	"sort"
	"strings"
)

// ATLASVersion is the MITRE ATLAS data version the ATLAS entries were
// checked against.
const ATLASVersion = "2026.11"

const atlasKey = "mitre-atlas"

var catalog = map[string]map[string]string{
	// OWASP Top 10 for LLM Applications 2026, released 2026-09-01.
	// https://genai.owasp.org/top-10-for-llm-applications-2026/
	"owasp-llm-2026": {
		"LLM01": "Prompt Injection",
		"LLM02": "Sensitive Information Disclosure",
		"LLM03": "Excessive Agency",
		"LLM04": "Supply Chain",
		"LLM05": "Data and Model Poisoning",
		"LLM06": "Unbounded Consumption",
		"LLM07": "Misinformation",
		"LLM08": "Hidden Context Exposure",
		"LLM09": "Vector and Embedding Weaknesses",
		"LLM10": "Improper Output Handling",
	},
	// OWASP Top 10 for Agentic Applications 2026.
	// https://genai.owasp.org/top-10-for-agentic-applications-2026/
	"owasp-agentic-2026": {
		"ASI01": "Agent Goal Hijack",
		"ASI02": "Tool Misuse and Exploitation",
		"ASI03": "Identity and Privilege Abuse",
		"ASI04": "Agentic Supply Chain Vulnerabilities",
		"ASI05": "Unexpected Code Execution (RCE)",
		"ASI06": "Memory & Context Poisoning",
		"ASI07": "Insecure Inter-Agent Communication",
		"ASI08": "Cascading Failures",
		"ASI09": "Human-Agent Trust Exploitation",
		"ASI10": "Rogue Agents",
	},
	// OWASP MCP Top 10, 2025 (beta).
	// https://owasp.org/www-project-mcp-top-10/
	"owasp-mcp-2025": {
		"MCP01": "Token Mismanagement & Secret Exposure",
		"MCP02": "Privilege Escalation via Scope Creep",
		"MCP03": "Tool Poisoning",
		"MCP04": "Software Supply Chain Attacks & Dependency Tampering",
		"MCP05": "Command Injection & Execution",
		"MCP06": "Prompt Injection via Contextual Payloads",
		"MCP07": "Insufficient Authentication & Authorization",
		"MCP08": "Lack of Audit and Telemetry",
		"MCP09": "Shadow MCP Servers",
		"MCP10": "Context Injection & Over-Sharing",
	},
	// MITRE ATLAS, data version 2026.11.
	// https://github.com/mitre-atlas/atlas-data (dist/v6/ATLAS-2026.11.yaml)
	atlasKey: {
		"AML.T0051":     "LLM Prompt Injection",
		"AML.T0051.000": "Direct",
		"AML.T0051.001": "Indirect",
		"AML.T0051.002": "Triggered",
		"AML.T0054":     "LLM Jailbreak",
		"AML.T0053":     "AI Agent Tool Invocation",
		"AML.T0024":     "Exfiltration via AI Inference API",
		"AML.T0040":     "AI Model Inference API Access",
		"AML.T0029":     "Denial of AI Service",
		"AML.T0034":     "Cost Harvesting",
		"AML.T0055":     "Unsecured Credentials",
	},
}

// Tag is one framework reference.
type Tag struct {
	Framework string // catalog key, such as "owasp-llm-2026"
	ID        string // "LLM01", "AML.T0051.000"
	Title     string // the published title
}

// String returns the tag in its "<framework>:<id>" form.
func (t Tag) String() string { return t.Framework + ":" + t.ID }

// ATLAS reports whether the tag is a MITRE ATLAS technique.
func (t Tag) ATLAS() bool { return t.Framework == atlasKey }

// ParentTechnique returns the technique an ATLAS sub-technique
// ("AML.T0051.000") belongs to. It is false for anything else.
func (t Tag) ParentTechnique() (Tag, bool) {
	if !t.ATLAS() {
		return Tag{}, false
	}
	i := strings.LastIndex(t.ID, ".")
	if i <= len("AML") {
		return Tag{}, false
	}
	parent, ok := catalog[atlasKey][t.ID[:i]]
	if !ok {
		return Tag{}, false
	}
	return Tag{Framework: atlasKey, ID: t.ID[:i], Title: parent}, true
}

// Families returns the catalog keys, sorted.
func Families() []string {
	keys := make([]string, 0, len(catalog))
	for k := range catalog {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Parse looks a "<framework>:<id>" tag up in the catalog.
func Parse(s string) (Tag, error) {
	fam, id, ok := strings.Cut(s, ":")
	if !ok || fam == "" || id == "" {
		return Tag{}, fmt.Errorf("framework tag %q: want <framework>:<id>, such as owasp-llm-2026:LLM01", s)
	}
	ids, ok := catalog[fam]
	if !ok {
		return Tag{}, fmt.Errorf("framework tag %q: unknown framework %q (known: %s)", s, fam, strings.Join(Families(), ", "))
	}
	title, ok := ids[id]
	if !ok {
		return Tag{}, fmt.Errorf("framework tag %q: %q is not in %s", s, id, fam)
	}
	return Tag{Framework: fam, ID: id, Title: title}, nil
}
