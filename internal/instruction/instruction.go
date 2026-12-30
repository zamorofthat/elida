package instruction

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// FileType identifies the kind of instruction file.
type FileType int

const (
	FileTypeUnknown FileType = iota
	FileTypeClaudeMD
	FileTypeCursorRules
	FileTypeCursorRulesDir
	FileTypeAgentsMD
	FileTypeWindsurfRules
)

func (ft FileType) String() string {
	switch ft {
	case FileTypeClaudeMD:
		return "claude_md"
	case FileTypeCursorRules:
		return "cursorrules"
	case FileTypeCursorRulesDir:
		return "cursor_rules"
	case FileTypeAgentsMD:
		return "agents_md"
	case FileTypeWindsurfRules:
		return "windsurfrules"
	default:
		return "unknown"
	}
}

// ParseFileType converts a string back to a FileType.
func ParseFileType(s string) FileType {
	switch s {
	case "claude_md":
		return FileTypeClaudeMD
	case "cursorrules":
		return FileTypeCursorRules
	case "cursor_rules":
		return FileTypeCursorRulesDir
	case "agents_md":
		return FileTypeAgentsMD
	case "windsurfrules":
		return FileTypeWindsurfRules
	default:
		return FileTypeUnknown
	}
}

// Confidence indicates how the file was identified.
type Confidence string

const (
	ConfidenceHigh   Confidence = "high"   // Identified by path marker
	ConfidenceMedium Confidence = "medium" // Identified by shape analysis
)

// ScanStatus tracks the integrity status of an instruction file.
type ScanStatus string

const (
	ScanStatusClean   ScanStatus = "clean"
	ScanStatusFlagged ScanStatus = "flagged"
	ScanStatusPending ScanStatus = "pending"
)

// InstructionFile represents an extracted instruction file from a request.
type InstructionFile struct {
	Type       FileType   `json:"type"`
	Content    string     `json:"content"`
	Hash       string     `json:"hash"`
	Confidence Confidence `json:"confidence"`
	SourcePath string     `json:"source_path,omitempty"`
}

// Violation records a rule hit against instruction file content.
type Violation struct {
	RuleName    string `json:"rule_name"`
	Severity    string `json:"severity"`
	Action      string `json:"action"`
	MatchedText string `json:"matched_text"`
	// Hidden is set, instead of MatchedText, for hidden-content rules.
	Hidden *HiddenContent `json:"hidden,omitempty"`
}

// ScanResult holds the outcome of scanning an instruction file.
type ScanResult struct {
	Violations  []Violation `json:"violations,omitempty"`
	ShouldBlock bool        `json:"should_block"`
}

// RuleHiddenContent is the name the single hidden-content rule had before the
// defaults were split into instruction_hidden_*. It is no longer shipped, but
// an operator config may still name it, and it counts as a hidden-content rule.
const RuleHiddenContent = "instruction_hidden_content"

// IsHiddenContentRule reports whether a rule is a hidden-content rule.
func IsHiddenContentRule(name string) bool {
	return strings.HasPrefix(name, "instruction_hidden_")
}

// RulePipeToShell is the one non-hidden rule that may refuse a request.
const RulePipeToShell = "instruction_pipe_to_shell"

// BlocksRequest reports whether a block-action hit on this rule may refuse a
// request for a file identified at this confidence.
//
//	hidden-content rule -> true at either confidence
//	RulePipeToShell     -> true at ConfidenceHigh only
//	anything else       -> false
func BlocksRequest(ruleName string, c Confidence) bool {
	if IsHiddenContentRule(ruleName) {
		return true
	}
	return ruleName == RulePipeToShell && c == ConfidenceHigh
}

// RulesBlockingOutsideNarrowSet returns, sorted, the names of rules whose
// action is "block" and for which BlocksRequest is false at ConfidenceHigh:
// rules an operator may believe still refuse a request, and no longer do.
func RulesBlockingOutsideNarrowSet(rules []Rule) []string {
	var names []string
	for _, r := range rules {
		if r.Action == "block" && !BlocksRequest(r.Name, ConfidenceHigh) {
			names = append(names, r.Name)
		}
	}
	sort.Strings(names)
	return names
}

// CappedFor returns the result as it applies to a file identified at the
// given confidence. ShouldBlock is recomputed from BlocksRequest; violations
// are returned unchanged, with their configured Action, because the evidence
// is kept even where enforcement is not.
func (r ScanResult) CappedFor(c Confidence) ScanResult {
	r.ShouldBlock = false
	for _, v := range r.Violations {
		if v.Action == "block" && BlocksRequest(v.RuleName, c) {
			r.ShouldBlock = true
			break
		}
	}
	return r
}

// hasHiddenContent reports whether the hidden-content rule matched.
func (r ScanResult) hasHiddenContent() bool {
	for _, v := range r.Violations {
		if IsHiddenContentRule(v.RuleName) {
			return true
		}
	}
	return false
}

// Record is the persistent representation stored in the DB.
type Record struct {
	Hash         string      `json:"hash"`
	FileType     string      `json:"file_type"`
	Confidence   string      `json:"confidence"`
	SourcePath   string      `json:"source_path,omitempty"`
	Content      string      `json:"content"`
	ScanStatus   string      `json:"scan_status"`
	ScanResults  []Violation `json:"scan_results,omitempty"`
	FirstSeen    time.Time   `json:"first_seen"`
	LastSeen     time.Time   `json:"last_seen"`
	SessionCount int         `json:"session_count"`
	PrevHash     string      `json:"prev_hash,omitempty"`
	Diff         string      `json:"diff,omitempty"`
}

// Redact prepares a history row for storage or display under the current policy.
func (r *Record) Redact(red Redactor) {
	if red == nil {
		return
	}
	if toggle, ok := red.(interface{ IsEnabled() bool }); ok && !toggle.IsEnabled() {
		return
	}
	r.Content = red.Redact(r.Content)
	if r.Diff != "" {
		r.Diff = red.Redact(r.Diff)
	}

	// A match can lack the surrounding label needed by a redaction pattern.
	// Drop excerpts on a copy so the live scan and its cache stay intact.
	r.ScanResults = slices.Clone(r.ScanResults)
	for i := range r.ScanResults {
		r.ScanResults[i].MatchedText = ""
	}
}
