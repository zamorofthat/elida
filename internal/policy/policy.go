package policy

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"elida/internal/correlation"
)

// Severity levels for policy violations
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// RuleType defines what aspect of a session the rule evaluates
type RuleType string

const (
	// Metric-based rules
	RuleTypeBytesOut       RuleType = "bytes_out"
	RuleTypeBytesIn        RuleType = "bytes_in"
	RuleTypeBytesTotal     RuleType = "bytes_total"
	RuleTypeRequestCount   RuleType = "request_count"
	RuleTypeDuration       RuleType = "duration"
	RuleTypeRequestsPerMin RuleType = "requests_per_minute"
	RuleTypeIdleTime       RuleType = "idle_time"

	// Token-based rules (not credentials, gosec false positive)
	RuleTypeTokensIn     RuleType = "tokens_in"
	RuleTypeTokensOut    RuleType = "tokens_out"
	RuleTypeTokensTotal  RuleType = "tokens_total"
	RuleTypeTokensPerMin RuleType = "tokens_per_minute" // #nosec G101 -- not a credential

	// Tool call rules
	RuleTypeToolCallCount RuleType = "tool_call_count"
	RuleTypeToolFanout    RuleType = "tool_fanout" // Distinct tools used

	// Content inspection rules
	RuleTypeContentMatch   RuleType = "content_match"   // Match patterns in request/response body
	RuleTypeContentEntropy RuleType = "content_entropy" // Shannon entropy of message content

	// Statistical anomaly rules
	RuleTypeRateAnomaly     RuleType = "rate_anomaly"     // Poisson-based request rate anomaly (end-of-session)
	RuleTypeCompoundAnomaly RuleType = "compound_anomaly" // Adaptive CUSUM + entropy (real-time, agent-first)

	// Tool call policy rules
	RuleTypeToolBlocked         RuleType = "tool_blocked"          // Deny list by tool name (glob patterns)
	RuleTypeToolArgumentPattern RuleType = "tool_argument_pattern" // Regex match on tool arguments
)

// RuleTarget defines what content the rule applies to
type RuleTarget string

const (
	RuleTargetRequest  RuleTarget = "request"  // Only scan request bodies
	RuleTargetResponse RuleTarget = "response" // Only scan response bodies
	RuleTargetBoth     RuleTarget = "both"     // Scan both (default)
)

// Rule defines a policy rule
type Rule struct {
	Name           string     `yaml:"name" json:"name"`
	Type           RuleType   `yaml:"type" json:"type"`
	Target         RuleTarget `yaml:"target" json:"target"`                             // request, response, both (default: both)
	Threshold      int64      `yaml:"threshold" json:"threshold"`                       // For metric rules
	ThresholdFloat float64    `yaml:"threshold_float" json:"threshold_float,omitempty"` // For probability thresholds (0-1) or entropy thresholds
	MinSamples     int        `yaml:"min_samples" json:"min_samples,omitempty"`         // Minimum data points before evaluating
	Patterns       []string   `yaml:"patterns" json:"patterns,omitempty"`               // For content_match rules (regex)
	Severity       Severity   `yaml:"severity" json:"severity"`
	Description    string     `yaml:"description" json:"description"`
	Action         string     `yaml:"action" json:"action,omitempty"` // "flag", "block", "terminate"
	// Frameworks are the rule's framework tags ("owasp-llm-2026:LLM01",
	// "mitre-atlas:AML.T0051"; see internal/framework). They describe the
	// rule and never change its severity, action or risk.
	Frameworks []string `yaml:"frameworks" json:"frameworks,omitempty"`
	// Observe marks a rule observe-only: flag + capture, excluded from risk
	// scoring. The engine normalizes Action to "flag" for observe rules at
	// ingest (NewEngine/ReloadConfig), so this is safe even for Rule values
	// constructed directly. Config loading (config.ApplyPolicyPreset) also
	// normalizes on the way in — belt and braces. Still, set Action: "flag"
	// explicitly for observe rules as good practice. See
	// docs/policy-rules-reference.md.
	Observe bool `yaml:"observe" json:"observe,omitempty"`
	// RedactMatch records RedactedMatch in place of the matched text, for a
	// rule whose match is itself sensitive (a credential). The engine matches
	// lowercased content, so the text it would record is the secret in
	// lowercase, and violations are read by the control API and the block and
	// websocket logs as well as stored.
	RedactMatch bool `yaml:"redact_match" json:"redact_match,omitempty"`
}

// RedactedMatch is the MatchedText of a violation from a RedactMatch rule.
const RedactedMatch = "[redacted]"

// loggedMatch is the match as written to the structured log: the first 50
// characters, or RedactedMatch for a rule that redacts its match.
func loggedMatch(redact bool, match string) string {
	if redact {
		return RedactedMatch
	}
	return truncateMatch(match, 50)
}

// recordedSourceContent is the source message recorded on a violation: the
// message, truncated, or RedactedMatch when redact is set. The message holds
// whatever a redacting rule matched, so every violation recorded from a message
// that such a rule matched redacts it, not only that rule's own.
func recordedSourceContent(redact bool, content string, max int) string {
	if redact {
		return RedactedMatch
	}
	return truncateMatch(content, max)
}

// loggedSourceContent is the source message as written to the structured log.
func loggedSourceContent(redact bool, content string) string {
	if redact {
		return RedactedMatch
	}
	return truncateMatch(content, 4096)
}

// redactsSource reports whether a rule that redacts its match matches this
// (lowercased) content. Any such rule counts, whatever target it is on: the
// secret does not stay on the side of the conversation the rule watches. A
// model response can echo it, so a response rule that fires on the text must
// not record it either. The engine records the source message on each
// violation it raises from that message, so the decision is made once, up
// front, for the whole message.
func redactsSource(rules []CompiledRule, contentLower string) bool {
	for _, cr := range rules {
		if !cr.RedactMatch {
			continue
		}
		for _, re := range cr.CompiledPatterns {
			if re.MatchString(contentLower) {
				return true
			}
		}
	}
	return false
}

// redactsArguments reports whether a rule that redacts its match, a content
// rule or a tool-argument rule, matches these tool-call arguments. The
// arguments are one message: every argument rule that fires on them redacts its
// match text, not only the redacting rule's own.
func redactsArguments(toolRules []CompiledToolRule, contentRules []CompiledRule, arguments string) bool {
	if redactsSource(contentRules, strings.ToLower(arguments)) {
		return true
	}
	for _, cr := range toolRules {
		if cr.Type != RuleTypeToolArgumentPattern || !cr.RedactMatch {
			continue
		}
		for _, re := range cr.CompiledPatterns {
			if re.MatchString(arguments) {
				return true
			}
		}
	}
	return false
}

// matchedText returns the text to record for a match of rule r.
func matchedText(redact bool, match string) string {
	if redact {
		return RedactedMatch
	}
	return truncateMatch(match, 100)
}

// AnomalyEvidence records the numeric decision at the time a rule fired.
// It never holds the detector, byte frequencies or request content.
type AnomalyEvidence struct {
	DetectedAt time.Time `json:"detected_at"`
	Metric     string    `json:"metric"`
	Score      float64   `json:"score"`
	Comparison string    `json:"comparison"`
	Threshold  float64   `json:"threshold"`
	Samples    int       `json:"samples"`
	MinSamples int       `json:"min_samples"`
	// Compound score components.
	RateScore    float64 `json:"rate_score,omitempty"`
	EntropyScore float64 `json:"entropy_score,omitempty"`
	// Poisson test window.
	ExpectedRequests float64 `json:"expected_requests,omitempty"`
	ObservedRequests int     `json:"observed_requests,omitempty"`
}

// Finite reports whether all measurements can be represented in JSON.
func (a *AnomalyEvidence) Finite() bool {
	for _, value := range [...]float64{a.Score, a.Threshold, a.RateScore, a.EntropyScore, a.ExpectedRequests} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

func (a *AnomalyEvidence) clone() *AnomalyEvidence {
	if a == nil {
		return nil
	}
	snapshot := *a
	return &snapshot
}

// Violation represents a policy violation
type Violation struct {
	Anomaly       *AnomalyEvidence `json:"anomaly,omitempty"`
	reportedAtEnd bool             // the original ending already claimed this finding
	generation    sessionGeneration

	RuleName       string    `json:"rule_name"`
	Description    string    `json:"description"`
	Severity       Severity  `json:"severity"`
	Threshold      int64     `json:"threshold,omitempty"`
	ActualValue    int64     `json:"actual_value,omitempty"`
	MatchedText    string    `json:"matched_text,omitempty"`    // For content matches
	MatchedPattern string    `json:"matched_pattern,omitempty"` // Pattern that matched
	Action         string    `json:"action,omitempty"`          // Recommended action
	Timestamp      time.Time `json:"timestamp"`

	// Source attribution — where in the request the violation was found
	SourceRole    string `json:"source_role,omitempty"`    // "user", "assistant", "system", "tool"
	MessageIndex  int    `json:"message_index,omitempty"`  // Position in the messages array
	SourceContent string `json:"source_content,omitempty"` // Full message content that triggered the violation (truncated)

	// Effective severity after source-role weighting
	// e.g., critical rule + assistant source = "info" effective severity
	EffectiveSeverity Severity `json:"effective_severity,omitempty"`

	// Framework/SIEM classification
	EventCategory string `json:"event_category,omitempty"` // "prompt_injection", "data_exfil", "rate_limit", etc.
	FrameworkRef  string `json:"framework_ref,omitempty"`  // "OWASP-LLM01", "NIST-AI-600-1", etc.
	// Frameworks are the framework tags of the rule that recorded the
	// violation. The engine copies the rule's tags when the violation has
	// none of its own.
	Frameworks []string `json:"frameworks,omitempty"`

	// EvidenceOnly marks a violation whose event contributes no risk. Used
	// by feature-level audit mode and by sub-threshold semantic evidence.
	EvidenceOnly bool `json:"evidence_only,omitempty"`
	// WouldContributePoints is a diagnostic: what this violation would have
	// added had it contributed. It is shown in the UI and telemetry and is
	// never a second authoritative score; nothing reads it to enforce.
	WouldContributePoints float64 `json:"would_contribute_points,omitempty"`
	// EventID matches the ViolationEvent this violation produced. For a
	// semantic display entry it names the representative decision, whose
	// SemanticDecision record may have been evicted by the bound (see
	// MaxSemanticDecisionsPerSession); a consumer joining on it must expect
	// a miss.
	EventID string `json:"event_id,omitempty"`
	// Semantic carries the decision metadata when this violation came from
	// a semantic signal.
	Semantic *SemanticEvidence `json:"semantic,omitempty"`
	// Correlation carries the match evidence when this violation is a
	// temporal-correlation match. Nil for every other violation.
	Correlation *CorrelationEvidence `json:"correlation,omitempty"`
}

// SessionMetrics contains the metrics needed for policy evaluation
type SessionMetrics struct {
	SessionID    string
	BytesIn      int64
	BytesOut     int64
	RequestCount int
	Duration     time.Duration
	IdleTime     time.Duration
	StartTime    time.Time
	ResumeCount  uint64
	RequestTimes []time.Time // For rate calculation

	// A late response can be evaluated after a kill has released the detector.
	// Checked only when creating a detector. Nil for standalone evaluations.
	IsActive func() bool `json:"-"`

	// Token metrics
	TokensIn  int64
	TokensOut int64

	// Tool call metrics
	ToolCalls  int
	ToolFanout int // Distinct tools used
}

// ForSessionSave excludes earlier instances and findings claimed by an ending.
// SQLite carries those findings, including across resume with the same start.
func (v Violation) ForSessionSave(start time.Time) bool {
	return !v.reportedAtEnd && (v.Timestamp.IsZero() || !v.Timestamp.Before(start))
}

// FlaggedSession tracks a session that has policy violations
type FlaggedSession struct {
	generation sessionGeneration // latest findings, including rules without a detector
	// A retained display decision can outrank every new decision after
	// resume. Keep at most one unreported representative per such rule.
	pendingSemantic map[string]Violation
	SessionID       string            `json:"session_id"`
	Violations      []Violation       `json:"violations"`
	MaxSeverity     Severity          `json:"max_severity"`
	FirstFlagged    time.Time         `json:"first_flagged"`
	LastFlagged     time.Time         `json:"last_flagged"`
	CapturedContent []CapturedRequest `json:"captured_content,omitempty"`

	// Risk ladder fields
	RiskScore       float64        `json:"risk_score"`       // Cumulative weighted risk score (with decay + source weighting)
	ViolationCounts map[string]int `json:"violation_counts"` // Count per rule (not deduplicated)
	CurrentAction   string         `json:"current_action"`   // Current ladder action based on score
	ThrottleRate    int            `json:"throttle_rate"`    // Requests per minute when throttled (0 = no throttle)

	// Time-series for exponential decay — each occurrence stored with timestamp and source
	ViolationEvents []ViolationEvent `json:"violation_events,omitempty"`

	// SemanticDecisions is one record per semantic ViolationEvent, oldest
	// first, bounded by MaxSemanticDecisionsPerSession. It is how a
	// semantic enforcement action is explained after the fact: the display
	// entry in Violations shows only the rule's representative decision.
	SemanticDecisions []SemanticDecision `json:"semantic_decisions,omitempty"`
	// SemanticDecisionsDropped counts records evicted or dropped by the bound.
	SemanticDecisionsDropped int `json:"semantic_decisions_dropped,omitempty"`
}

// ViolationEvent is a lightweight record of a single violation occurrence
// for decay calculation and temporal correlation.
//
// EvidenceOnly events are visible to correlation but contribute no risk.
// Its zero value is false, so events stored before this field existed, and
// every ordinary event created since, keep contributing without a migration.
type ViolationEvent struct {
	// EventID is a stable identity for this occurrence. Correlation matches
	// cite the contributing event IDs, which is how a match can be
	// deduplicated and explained.
	EventID       string   `json:"event_id,omitempty"`
	RuleName      string   `json:"rule_name"`
	Severity      Severity `json:"severity"`
	SourceRole    string   `json:"source_role"`
	EventCategory string   `json:"event_category,omitempty"`
	// EvidenceOnly excludes this event from calculateRiskScore AND from
	// scoreAt (which ComputeRiskCurve walks). Skipping it in one and not
	// the other would make the dashboard curve disagree with the
	// authoritative score.
	EvidenceOnly bool      `json:"evidence_only,omitempty"`
	Timestamp    time.Time `json:"timestamp"`
}

// CorrelationEvidence explains a correlation match: which rule, which
// events, over what window, in which mode. Identifiers, categories and
// timestamps only, never content. Mode is the rule's configured mode; the
// violation's EvidenceOnly says whether it contributed (policy.mode audit
// caps an enforce rule).
type CorrelationEvidence struct {
	MatchID    string    `json:"match_id"`
	Rule       string    `json:"rule"`
	Shape      string    `json:"shape"`
	Mode       string    `json:"mode"`
	EventIDs   []string  `json:"event_ids"`
	Categories []string  `json:"categories"`
	FirstEvent time.Time `json:"first_event"`
	LastEvent  time.Time `json:"last_event"`
}

// SemanticEvidence is the semantic decision metadata behind a violation.
//
// It is plain strings and numbers rather than decision package types: the
// policy engine must not depend on the decision packages, which is what
// keeps the risk ladder independent of how a signal was produced. It
// carries no request content: only scores, identifiers and byte offsets.
type SemanticEvidence struct {
	Signal           string  `json:"signal"`
	Probability      float64 `json:"probability"`
	AuxProbability   float64 `json:"aux_probability,omitempty"`
	Vetoed           bool    `json:"vetoed,omitempty"`
	Model            string  `json:"model"`
	ModelVersion     string  `json:"model_version"`
	ModelChecksum    string  `json:"model_checksum,omitempty"`
	ThresholdSet     string  `json:"threshold_set"`
	DecisionID       string  `json:"decision_id"`
	Transform        string  `json:"transform,omitempty"`
	TransformDepth   int     `json:"transform_depth,omitempty"`
	WindowStartByte  int     `json:"window_start_byte"`
	WindowEndByte    int     `json:"window_end_byte"`
	CoverageComplete bool    `json:"coverage_complete"`
	ExecutionMode    string  `json:"execution_mode"`
	ProtectionScope  string  `json:"protection_scope"`
}

// MaxSemanticDecisionsPerSession bounds FlaggedSession.SemanticDecisions.
// When the list is full, the oldest evidence-only record is evicted first;
// with none, the oldest record is evicted, except that a new evidence-only
// record is dropped instead of evicting a contributing one. Contributing
// decisions are what an enforcement action must be explained by, so they
// are kept preferentially. Every eviction or drop is counted in
// SemanticDecisionsDropped.
//
// Eviction loses only the record (the decision metadata). The decision's
// ViolationEvent stays, so its score contribution is retained, and a rule's
// display entry in Violations may still name the evicted decision by
// EventID. SemanticDecisionsDropped is the only trace of what was lost.
const MaxSemanticDecisionsPerSession = 256

// SemanticDecision is the stored explanation of one semantic decision that
// was recorded as a violation: which rule it fired, whether it contributed
// risk, and the decision metadata behind it. Until it is evicted (see
// MaxSemanticDecisionsPerSession), there is exactly one per semantic
// ViolationEvent, with the same EventID; an evicted record's event and score
// contribution remain. It carries no request content.
type SemanticDecision struct {
	EventID               string           `json:"event_id"`
	RuleName              string           `json:"rule_name"`
	EventCategory         string           `json:"event_category,omitempty"`
	Severity              Severity         `json:"severity"`
	EffectiveSeverity     Severity         `json:"effective_severity,omitempty"`
	SourceRole            string           `json:"source_role"`
	MessageIndex          int              `json:"message_index"`
	EvidenceOnly          bool             `json:"evidence_only,omitempty"`
	WouldContributePoints float64          `json:"would_contribute_points,omitempty"`
	Timestamp             time.Time        `json:"timestamp"`
	Evidence              SemanticEvidence `json:"evidence"`
}

// semanticDecisionOf builds the record for a semantic violation. The caller
// has checked v.Semantic != nil.
func semanticDecisionOf(v Violation) SemanticDecision {
	return SemanticDecision{
		EventID:               v.EventID,
		RuleName:              v.RuleName,
		EventCategory:         v.EventCategory,
		Severity:              v.Severity,
		EffectiveSeverity:     v.EffectiveSeverity,
		SourceRole:            v.SourceRole,
		MessageIndex:          v.MessageIndex,
		EvidenceOnly:          v.EvidenceOnly,
		WouldContributePoints: v.WouldContributePoints,
		Timestamp:             v.Timestamp,
		Evidence:              *v.Semantic,
	}
}

// appendSemanticDecision appends d to list under MaxSemanticDecisionsPerSession
// (see there for the eviction order) and returns the list and the updated
// drop count. It reuses list's backing array; the caller holds the engine
// lock and owns list.
func appendSemanticDecision(list []SemanticDecision, dropped int, d SemanticDecision) ([]SemanticDecision, int) {
	if len(list) < MaxSemanticDecisionsPerSession {
		return append(list, d), dropped
	}
	victim := -1
	for i := range list {
		if list[i].EvidenceOnly {
			victim = i
			break
		}
	}
	if victim < 0 {
		if d.EvidenceOnly {
			return list, dropped + 1
		}
		victim = 0
	}
	copy(list[victim:], list[victim+1:])
	list[len(list)-1] = d
	return list, dropped + 1
}

// severityRank orders severities for semanticOutranks.
func severityRank(s Severity) int {
	switch s {
	case SeverityCritical:
		return 2
	case SeverityWarning:
		return 1
	default:
		return 0
	}
}

// displaySeverity is the source-weighted severity calculateMaxSeverity
// reads: EffectiveSeverity, or Severity when it is unset.
func displaySeverity(v Violation) Severity {
	if v.EffectiveSeverity != "" {
		return v.EffectiveSeverity
	}
	return v.Severity
}

// semanticOutranks reports whether semantic violation a should replace b as
// its rule's display entry: a contributing decision outranks an evidence-only
// one, then the higher effective (source-weighted) severity wins, then the
// higher raw severity, then the higher probability. An exact tie keeps b, the
// earlier decision.
//
// Ranking on effective severity first keeps MaxSeverity (computed from
// EffectiveSeverity) equal to the highest effective severity among the
// rule's contributing decisions: a critical from a trusted role (effective
// info) never displaces a user warning, so MaxSeverity cannot fall.
func semanticOutranks(a, b Violation) bool {
	if a.EvidenceOnly != b.EvidenceOnly {
		return !a.EvidenceOnly
	}
	if ra, rb := severityRank(displaySeverity(a)), severityRank(displaySeverity(b)); ra != rb {
		return ra > rb
	}
	if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
		return ra > rb
	}
	var pa, pb float64
	if a.Semantic != nil {
		pa = a.Semantic.Probability
	}
	if b.Semantic != nil {
		pb = b.Semantic.Probability
	}
	return pa > pb
}

// mergeSemanticViolation folds a later firing of a semantic rule into the
// rule's display entry. The entry always describes exactly ONE decision:
// the most consequential so far (semanticOutranks), with every field that
// describes a decision (severity, effective severity, description, source
// role, message index, event ID, evidence flag, would-contribute points,
// Semantic) taken from that decision together. Only Timestamp is not a
// decision field: it records when the rule last fired. A resumed ending
// claims its own representative even when the retained decision wins.
func (fs *FlaggedSession) mergeSemanticViolation(existing *Violation, v Violation) {
	lastFired := existing.Timestamp
	if v.Timestamp.After(lastFired) {
		lastFired = v.Timestamp
	}
	if semanticOutranks(v, *existing) {
		delete(fs.pendingSemantic, v.RuleName)
		*existing = v
	} else if existing.EventID != v.EventID && (existing.reportedAtEnd ||
		v.generation.newerThan(existing.generation.startedAt, existing.generation.resumeCount)) {
		if fs.pendingSemantic == nil {
			fs.pendingSemantic = make(map[string]Violation)
		}
		if pending, ok := fs.pendingSemantic[v.RuleName]; !ok || semanticOutranks(v, pending) {
			fs.pendingSemantic[v.RuleName] = v
		}
	}
	existing.Timestamp = lastFired
}

// MaxRiskScore is the saturation cap for cumulative risk scores
const MaxRiskScore = 100.0

// DefaultDecayLambda is the default exponential decay rate.
// At λ=0.002, a violation's contribution halves every ~5.8 minutes.
// After 30 minutes it retains ~3% of its original weight.
const DefaultDecayLambda = 0.002

// SeverityWeights defines risk score multipliers for each severity level
var SeverityWeights = map[Severity]float64{
	SeverityInfo:     1.0,
	SeverityWarning:  3.0,
	SeverityCritical: 10.0,
}

// SourceRoleWeights defines risk score multipliers based on where the violation was found.
// User input is fully untrusted; model output echoing patterns is mostly benign.
var SourceRoleWeights = map[string]float64{
	"user":      1.0, // Untrusted user input — full weight
	"tool":      0.8, // External data from tool results — mostly untrusted
	"assistant": 0.2, // Model output — likely benign echo of patterns
	"system":    0.1, // Provider-controlled system prompt — almost always false positive
	"":          1.0, // Unknown source (legacy/fallback) — full weight
	// A temporal-correlation match is derived from several events, not
	// found in one message, so it carries the rule's severity at full
	// weight (Plan B wiring ruling M-2).
	"correlation": 1.0,
	// A provenance finding is derived from a change between requests, not
	// found in one message, so it carries the rule's severity at full weight.
	"provenance": 1.0,
}

// RiskLadderAction defines actions that can be taken based on risk score
type RiskLadderAction string

const (
	ActionObserve   RiskLadderAction = "observe"   // Log only (default)
	ActionWarn      RiskLadderAction = "warn"      // Log warning + increment risk
	ActionThrottle  RiskLadderAction = "throttle"  // Reduce rate limit
	ActionBlock     RiskLadderAction = "block"     // Block new requests
	ActionTerminate RiskLadderAction = "terminate" // Kill session
)

// RiskThreshold defines a threshold and action for the risk ladder
type RiskThreshold struct {
	Score        float64          `yaml:"score" json:"score"`
	Action       RiskLadderAction `yaml:"action" json:"action"`
	ThrottleRate int              `yaml:"throttle_rate" json:"throttle_rate"` // Only for throttle action
}

// CapturedRequest stores request/response content for flagged sessions
type CapturedRequest struct {
	Timestamp    time.Time `json:"timestamp"`
	Method       string    `json:"method"`
	Path         string    `json:"path"`
	RequestBody  string    `json:"request_body,omitempty"`
	ResponseBody string    `json:"response_body,omitempty"`
	StatusCode   int       `json:"status_code"`
}

// ToolCall represents a tool call to be evaluated by the policy engine.
// This is the policy package's view of tool call data, decoupled from proxy internals.
type ToolCall struct {
	// ID is the provider's tool-call ID (OpenAI "call_...", Anthropic
	// "toolu_..."), or empty. Correlation uses it as the call's identity
	// only while it is unique within the session.
	ID        string
	Name      string // Tool/function name
	Arguments string // JSON-encoded arguments
}

// CompiledRule is a rule with pre-compiled regex patterns
type CompiledRule struct {
	Rule
	CompiledPatterns []*regexp.Regexp
}

// CompiledToolRule is a tool call rule with compiled patterns
type CompiledToolRule struct {
	Rule
	// For tool_blocked: glob patterns (matched via filepath.Match)
	GlobPatterns []string
	// For tool_argument_pattern: compiled regex patterns
	CompiledPatterns []*regexp.Regexp
}

// Engine evaluates sessions against policy rules
type Engine struct {
	activeResume      func(string) (time.Time, uint64)
	onRiskChange      func(string, float64)
	mu                sync.RWMutex
	rules             []Rule
	compiledRules     []CompiledRule     // Rules with compiled regex
	compiledToolRules []CompiledToolRule // Tool call rules with compiled patterns
	flaggedSessions   map[string]*FlaggedSession
	captureContent    bool
	metadataOnly      func(string) bool
	maxCaptureSize    int  // Max bytes to capture per request
	auditMode         bool // If true, log but don't enforce (dry-run)
	auditTransitions  uint64
	agentRevision     uint64
	onAgentReload     func()
	observeRules      map[string]bool     // rule name -> observe-only (excluded from risk scoring)
	ruleFrameworks    map[string][]string // rule name -> framework tags

	// seenSemanticEvents makes RecordSemanticViolation idempotent per
	// DecisionID: session ID -> the event IDs (derived from semantic
	// DecisionIDs) already recorded for that session. Bound: at most
	// maxSeenDecisionIDsPerSession IDs per session, oldest evicted first,
	// and it shares the flagged session's lifetime (RemoveFlaggedSession and
	// ReleaseFlaggedSession delete both). Guarded by mu.
	seenSemanticEvents map[string]*seenDecisionIDs

	// retained holds the IDs of ended sessions whose flagged entry
	// ReleaseFlaggedSession kept because their ladder action was block or
	// terminate. retainedOrder is the FIFO used to evict the oldest past
	// MaxRetainedFlaggedSessions; an entry whose seq no longer matches
	// retained is stale, skipped and compacted away. Guarded by mu.
	retained      map[string]uint64
	retainedOrder []retainedRef
	retainedSeq   uint64

	// Risk ladder configuration
	riskLadderEnabled bool
	riskThresholds    []RiskThreshold

	// Compound anomaly detectors (per-session state)
	detectors map[string]*SessionDetector

	// Anomaly callback — invoked when compound/rate anomaly violations fire.
	// Allows real-time OCSF emission without coupling policy to telemetry.
	anomalyCallback func(sessionID string, violation Violation)

	// correlation evaluates accepted violation events. It contains no
	// content and is independently bounded by its configured limits.
	correlation       *correlation.Engine
	correlationConfig CorrelationConfig

	// seenMatchEvents deduplicates correlation match IDs per session, with
	// the same bound and lifetime as seenSemanticEvents. Guarded by mu.
	seenMatchEvents map[string]*seenDecisionIDs

	// Policy-side correlation counters (Stats()["correlation"]).
	correlationQueued     atomic.Uint64 // events handed to Observe
	correlationRecorded   atomic.Uint64 // matches recorded as violations
	correlationDuplicates atomic.Uint64 // matches refused by match-ID dedup
	correlationDiscarded  atomic.Uint64 // matches for a session that ended during Observe

	// beforeObserve is a test seam: when set, recordViolations calls it
	// with e.mu released, just before Observe.
	beforeObserve func()

	// taxonomy categorizes tool calls for correlation. It is built from
	// the correlation block and replaced with the correlator; nil when
	// correlation is off or no tool_categories are configured. Guarded by
	// mu.
	taxonomy *correlation.Taxonomy
	// toolSessions holds each live session's tool-correlation state (see
	// toollane.go), in an LRU (toolLRU, front = most recently used).
	// Guarded by mu.
	toolSessions map[string]*toolSession
	// toolEvicted holds, per session ID, states evicted from toolSessions
	// while a batch of theirs was queued or running, so a session end can
	// still mark them ended (see evictToolSessionLocked). Drained states
	// are pruned lazily. Guarded by mu.
	toolEvicted map[string][]*toolSession
	toolLRU     list.List
	toolEpoch   uint64
	// tools is the off-request-path lane that categorizes tool calls.
	tools toolLane
}

// Config for the policy engine
type Config struct {
	// ActiveResume resolves the generation of findings recorded by ID alone.
	ActiveResume   func(string) (time.Time, uint64) `json:"-" yaml:"-"`
	Enabled        bool                             `yaml:"enabled" json:"enabled"`
	Mode           string                           `yaml:"mode" json:"mode"` // "enforce" (default) or "audit"
	CaptureContent bool                             `yaml:"capture_flagged" json:"capture_content"`
	MaxCaptureSize int                              `yaml:"max_capture_size" json:"max_capture_size"`
	Rules          []Rule                           `yaml:"rules" json:"rules"`

	// Risk ladder configuration
	RiskLadder  RiskLadderConfig  `yaml:"risk_ladder" json:"risk_ladder"`
	Correlation CorrelationConfig `yaml:"correlation" json:"correlation"`
}

// CorrelationRulePrefix prefixes the RuleName of a correlation match.
// Config reserves it (config.ReservedRuleName), so a correlation match never
// shares a name, a count or a display entry with a config rule.
const CorrelationRulePrefix = correlation.RuleNamePrefix

// CategoryCorrelationMatch is the EventCategory of a correlation match. It
// is never a correlation input.
const CategoryCorrelationMatch = correlation.CategoryMatch

// CorrelationConfig is the policy engine's temporal-correlation input.
//
// The embedded TaxonomyConfig (tool_categories, max_argument_bytes) maps
// tool calls to categories (Plan B D7); empty means tool calls are not
// correlated. It is inlined, as in the YAML correlation block, so GET
// /control/policy serves one flat, snake_case object.
type CorrelationConfig struct {
	Enabled bool               `yaml:"enabled" json:"enabled"`
	Rules   []correlation.Rule `yaml:"rules" json:"rules"`
	Limits  correlation.Limits `yaml:"limits" json:"limits"`

	correlation.TaxonomyConfig `yaml:",inline"`
}

// newCorrelationEngine builds the correlator and the tool taxonomy for
// cfg, or nils when it is disabled. It logs one WARN per enforce-mode rule
// (Plan B D5): promoting a rule to enforce is a reserved decision, and under
// policy.mode audit the rule is capped to audit at record time, which the
// WARN says. An invalid block disables correlation as a whole, taxonomy
// included (startup validation refuses it first).
func newCorrelationEngine(cfg CorrelationConfig, auditMode bool) (*correlation.Engine, *correlation.Taxonomy) {
	if !cfg.Enabled {
		return nil, nil
	}
	engine, err := correlation.New(cfg.Rules, cfg.Limits)
	if err != nil {
		slog.Error("correlation engine disabled by invalid configuration", "error", err)
		return nil, nil
	}
	taxonomy, err := correlation.NewTaxonomy(cfg.TaxonomyConfig)
	if err != nil {
		slog.Error("correlation engine disabled by invalid configuration", "error", err)
		return nil, nil
	}
	for _, r := range engine.Rules() {
		if r.Mode != correlation.ModeEnforce {
			continue
		}
		if auditMode {
			slog.Warn("correlation rule is in enforce mode but policy.mode is audit: its matches are capped to evidence-only",
				"rule", r.Name)
			continue
		}
		slog.Warn("correlation rule is in enforce mode: its matches contribute risk to the ladder",
			"rule", r.Name)
	}
	return engine, taxonomy
}

// correlationConfigEqual reports whether two correlation blocks build the
// same engine. A nil and an empty rule list are equal.
func correlationConfigEqual(a, b CorrelationConfig) bool {
	if a.Enabled != b.Enabled || a.Limits != b.Limits || len(a.Rules) != len(b.Rules) ||
		!reflect.DeepEqual(a.TaxonomyConfig, b.TaxonomyConfig) {
		return false
	}
	for i := range a.Rules {
		ra, rb := a.Rules[i], b.Rules[i]
		if len(ra.Sequence) != len(rb.Sequence) {
			return false
		}
		for j := range ra.Sequence {
			if ra.Sequence[j] != rb.Sequence[j] {
				return false
			}
		}
		ra.Sequence, rb.Sequence = nil, nil
		if !reflect.DeepEqual(ra, rb) {
			return false
		}
	}
	return true
}

// cloneCorrelationConfig deep-copies a correlation block, so neither the
// caller's slices nor GetConfig's result alias the engine's copy.
func cloneCorrelationConfig(c CorrelationConfig) CorrelationConfig {
	if c.Rules != nil {
		rules := make([]correlation.Rule, len(c.Rules))
		for i, r := range c.Rules {
			r.Sequence = append([]string(nil), r.Sequence...)
			rules[i] = r
		}
		c.Rules = rules
	}
	if c.ToolCategories != nil {
		cats := make([]correlation.ToolCategoryRule, len(c.ToolCategories))
		for i, r := range c.ToolCategories {
			r.Tools = cloneStrings(r.Tools)
			r.ArgumentPatterns = cloneStrings(r.ArgumentPatterns)
			cats[i] = r
		}
		c.ToolCategories = cats
	}
	return c
}

// cloneStrings copies s, keeping nil as nil (so a cloned block stays
// DeepEqual to its source).
func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	return append([]string{}, s...)
}

// RiskLadderConfig configures progressive escalation based on cumulative risk score
type RiskLadderConfig struct {
	Enabled    bool            `yaml:"enabled" json:"enabled"`
	Thresholds []RiskThreshold `yaml:"thresholds" json:"thresholds"`
}

// ruleFrameworksFrom indexes each tagged rule's framework tags by name.
func ruleFrameworksFrom(rules []Rule) map[string][]string {
	m := make(map[string][]string)
	for _, r := range rules {
		if len(r.Frameworks) > 0 {
			m[r.Name] = slices.Clone(r.Frameworks)
		}
	}
	return m
}

// RuleFrameworks returns a copy of the named rule's framework tags, or nil.
func (e *Engine) RuleFrameworks(name string) []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.ruleFrameworks[name])
}

// observeRulesFrom indexes which rule names are observe-only.
func observeRulesFrom(rules []Rule) map[string]bool {
	m := make(map[string]bool)
	for _, r := range rules {
		if r.Observe {
			m[r.Name] = true
		}
	}
	return m
}

// normalizeObserveRules defensively forces Action to "flag" for every
// observe-only rule. This is the engine's ingest-time choke point: config
// loading (config.ApplyPolicyPreset) already normalizes observe rules, but
// callers can also construct Rule values directly and hand them to
// NewEngine/ReloadConfig, bypassing that path entirely. Without this, an
// Observe:true rule with Action:"block" would still enforce, defeating the
// purpose of "observe-only".
//
// Returns a new slice — it never mutates the caller's backing array, since
// that slice may be aliased and reused by the caller after this call
// returns.
func normalizeObserveRules(rules []Rule) []Rule {
	out := make([]Rule, len(rules))
	for i, r := range rules {
		if r.Observe {
			r.Action = "flag"
		}
		out[i] = r
	}
	return out
}

// NewEngine creates a new policy engine
func NewEngine(cfg Config) *Engine {
	if cfg.MaxCaptureSize == 0 {
		cfg.MaxCaptureSize = 10000 // Default 10KB per request
	}

	// Defense in depth: neutralize enforcement on observe rules at the
	// engine's ingest choke point, even if the caller constructed Rule
	// values directly and skipped config-load normalization.
	cfg.Rules = normalizeObserveRules(cfg.Rules)

	// Default to enforce mode if not specified
	auditMode := cfg.Mode == "audit"

	// Default risk thresholds if enabled but none specified
	thresholds := cfg.RiskLadder.Thresholds
	if cfg.RiskLadder.Enabled && len(thresholds) == 0 {
		thresholds = []RiskThreshold{
			{Score: 5, Action: ActionWarn},
			{Score: 15, Action: ActionThrottle, ThrottleRate: 10},
			{Score: 30, Action: ActionBlock},
			{Score: 50, Action: ActionTerminate},
		}
	}

	e := &Engine{
		rules:             cfg.Rules,
		compiledRules:     make([]CompiledRule, 0),
		flaggedSessions:   make(map[string]*FlaggedSession),
		activeResume:      cfg.ActiveResume,
		captureContent:    cfg.CaptureContent,
		maxCaptureSize:    cfg.MaxCaptureSize,
		auditMode:         auditMode,
		riskLadderEnabled: cfg.RiskLadder.Enabled,
		riskThresholds:    thresholds,
		detectors:         make(map[string]*SessionDetector),
		observeRules:      observeRulesFrom(cfg.Rules),
		ruleFrameworks:    ruleFrameworksFrom(cfg.Rules),

		seenSemanticEvents: make(map[string]*seenDecisionIDs),
		seenMatchEvents:    make(map[string]*seenDecisionIDs),
		retained:           make(map[string]uint64),
		correlationConfig:  cloneCorrelationConfig(cfg.Correlation),
		toolSessions:       make(map[string]*toolSession),
		toolEvicted:        make(map[string][]*toolSession),
	}
	e.tools.init()
	e.correlation, e.taxonomy = newCorrelationEngine(cfg.Correlation, auditMode)

	// Compile regex patterns for content rules
	for _, rule := range cfg.Rules {
		if rule.Type == RuleTypeContentMatch && len(rule.Patterns) > 0 {
			compiled := CompiledRule{Rule: rule}
			for _, pattern := range rule.Patterns {
				re, err := regexp.Compile("(?i)" + pattern) // Case-insensitive
				if err != nil {
					slog.Error("invalid regex pattern in rule",
						"rule", rule.Name,
						"pattern", pattern,
						"error", err,
					)
					continue
				}
				compiled.CompiledPatterns = append(compiled.CompiledPatterns, re)
			}
			e.compiledRules = append(e.compiledRules, compiled)
		}
	}

	e.compiledToolRules = compileToolRules(cfg.Rules)

	mode := "enforce"
	if auditMode {
		mode = "audit"
	}
	slog.Info("policy engine initialized",
		"rules", len(cfg.Rules),
		"content_rules", len(e.compiledRules),
		"tool_rules", len(e.compiledToolRules),
		"capture_content", cfg.CaptureContent,
		"mode", mode,
		"correlation_rules", len(cfg.Correlation.Rules),
	)

	return e
}

// ReloadConfig dynamically updates the policy engine configuration.
// This allows settings changes to take effect without restart.
func (e *Engine) ReloadConfig(cfg Config) {
	// Defense in depth: neutralize enforcement on observe rules at the
	// engine's ingest choke point, even if the caller constructed Rule
	// values directly and skipped config-load normalization.
	cfg.Rules = normalizeObserveRules(cfg.Rules)

	// Compile regex patterns outside the lock to avoid blocking evaluations
	newCompiledRules := make([]CompiledRule, 0)
	for _, rule := range cfg.Rules {
		if rule.Type == RuleTypeContentMatch && len(rule.Patterns) > 0 {
			compiled := CompiledRule{Rule: rule}
			for _, pattern := range rule.Patterns {
				re, err := regexp.Compile("(?i)" + pattern)
				if err != nil {
					slog.Error("invalid regex pattern in rule",
						"rule", rule.Name,
						"pattern", pattern,
						"error", err,
					)
					continue
				}
				compiled.CompiledPatterns = append(compiled.CompiledPatterns, re)
			}
			newCompiledRules = append(newCompiledRules, compiled)
		}
	}

	// Compile tool call rules outside the lock
	newToolRules := compileToolRules(cfg.Rules)

	// Publish a new revision under the same lock used for local reservations.
	e.mu.Lock()
	e.agentRevision++
	if notify := e.onAgentReload; notify != nil {
		defer notify() // Release the policy lock before calling back into sessions.
	}
	defer e.mu.Unlock()

	// Correlation is restart-only (Plan B D4): the control API's settings
	// reload carries the startup block unchanged, and an unchanged block
	// keeps the same engine and its per-session state. Only a caller that
	// passes a different block (an embedder) replaces the engine, which
	// resets every session's correlation history, so that is logged.
	if !correlationConfigEqual(e.correlationConfig, cfg.Correlation) {
		previous := e.correlation
		e.correlation, e.taxonomy = newCorrelationEngine(cfg.Correlation, cfg.Mode == "audit")
		e.correlationConfig = cloneCorrelationConfig(cfg.Correlation)
		if previous != nil || e.correlation != nil {
			slog.Info("correlation engine replaced; per-session correlation state reset",
				"enabled", e.correlation != nil,
				"correlation_rules", len(cfg.Correlation.Rules),
			)
		}
	}

	if !e.auditMode && cfg.Mode == "audit" {
		e.auditTransitions++
	}
	e.auditMode = cfg.Mode == "audit"
	e.observeRules = observeRulesFrom(cfg.Rules)
	e.ruleFrameworks = ruleFrameworksFrom(cfg.Rules)

	e.captureContent = cfg.CaptureContent
	if cfg.MaxCaptureSize > 0 {
		e.maxCaptureSize = cfg.MaxCaptureSize
	}

	e.riskLadderEnabled = cfg.RiskLadder.Enabled
	if len(cfg.RiskLadder.Thresholds) > 0 {
		e.riskThresholds = cfg.RiskLadder.Thresholds
	}

	e.rules = cfg.Rules
	e.compiledRules = newCompiledRules
	e.compiledToolRules = newToolRules

	mode := "enforce"
	if e.auditMode {
		mode = "audit"
	}
	slog.Info("policy engine reloaded",
		"rules", len(e.rules),
		"content_rules", len(e.compiledRules),
		"tool_rules", len(e.compiledToolRules),
		"capture_content", e.captureContent,
		"mode", mode,
		"risk_ladder_enabled", e.riskLadderEnabled,
		"correlation_rules", len(cfg.Correlation.Rules),
	)
}

// GetConfig returns the current policy engine configuration
func (e *Engine) GetConfig() Config {
	e.mu.RLock()
	defer e.mu.RUnlock()

	mode := "enforce"
	if e.auditMode {
		mode = "audit"
	}

	return Config{
		Enabled:        true,
		Mode:           mode,
		CaptureContent: e.captureContent,
		MaxCaptureSize: e.maxCaptureSize,
		Rules:          e.rules,
		RiskLadder: RiskLadderConfig{
			Enabled:    e.riskLadderEnabled,
			Thresholds: e.riskThresholds,
		},
		Correlation: cloneCorrelationConfig(e.correlationConfig),
	}
}

// Evaluate checks a session against all policy rules
func (e *Engine) Evaluate(metrics SessionMetrics) []Violation {
	e.mu.RLock()
	rules := e.rules
	e.mu.RUnlock()

	var violations []Violation

	for _, rule := range rules {
		if violation := e.evaluateRule(rule, metrics); violation != nil {
			violation.generation = sessionGeneration{metrics.StartTime, metrics.ResumeCount}
			violations = append(violations, *violation)
		}
	}

	if len(violations) > 0 {
		e.recordEvaluation(metrics.SessionID, violations)
	}
	return violations
}

// Record first so live alerts and history share a single event ID, even
// when the session ends while the exporter is blocked.
func (e *Engine) recordEvaluation(sessionID string, violations []Violation) {
	e.recordViolations(sessionID, violations)
	for _, v := range violations {
		if v.isAnomaly() {
			e.notifyAnomaly(sessionID, v)
		}
	}
}

// The measurement is optional. Its absence must not suppress the alert.
func (v *Violation) isAnomaly() bool {
	return v.Anomaly != nil || v.EventCategory == string(RuleTypeCompoundAnomaly) ||
		v.EventCategory == string(RuleTypeRateAnomaly)
}

// evaluateRule checks a single rule against session metrics
func (e *Engine) evaluateRule(rule Rule, metrics SessionMetrics) *Violation {
	var actualValue int64
	var exceeded bool

	switch rule.Type {
	case RuleTypeBytesOut:
		actualValue = metrics.BytesOut
		exceeded = actualValue > rule.Threshold

	case RuleTypeBytesIn:
		actualValue = metrics.BytesIn
		exceeded = actualValue > rule.Threshold

	case RuleTypeBytesTotal:
		actualValue = metrics.BytesIn + metrics.BytesOut
		exceeded = actualValue > rule.Threshold

	case RuleTypeRequestCount:
		actualValue = int64(metrics.RequestCount)
		exceeded = actualValue > rule.Threshold

	case RuleTypeDuration:
		actualValue = int64(metrics.Duration.Seconds())
		exceeded = actualValue > rule.Threshold

	case RuleTypeIdleTime:
		actualValue = int64(metrics.IdleTime.Seconds())
		exceeded = actualValue > rule.Threshold

	case RuleTypeRequestsPerMin:
		actualValue = e.calculateRequestsPerMinute(metrics)
		exceeded = actualValue > rule.Threshold

	case RuleTypeTokensIn:
		actualValue = metrics.TokensIn
		exceeded = actualValue > rule.Threshold

	case RuleTypeTokensOut:
		actualValue = metrics.TokensOut
		exceeded = actualValue > rule.Threshold

	case RuleTypeTokensTotal:
		actualValue = metrics.TokensIn + metrics.TokensOut
		exceeded = actualValue > rule.Threshold

	case RuleTypeTokensPerMin:
		actualValue = e.calculateTokensPerMinute(metrics)
		exceeded = actualValue > rule.Threshold

	case RuleTypeToolCallCount:
		actualValue = int64(metrics.ToolCalls)
		exceeded = actualValue > rule.Threshold

	case RuleTypeToolFanout:
		actualValue = int64(metrics.ToolFanout)
		exceeded = actualValue > rule.Threshold

	case RuleTypeRateAnomaly:
		return e.evaluateRateAnomaly(rule, metrics)

	case RuleTypeCompoundAnomaly:
		return e.evaluateCompoundAnomaly(rule, metrics)

	default:
		return nil
	}

	if exceeded {
		return &Violation{
			RuleName:    rule.Name,
			Description: rule.Description,
			Severity:    rule.Severity,
			Threshold:   rule.Threshold,
			ActualValue: actualValue,
			Timestamp:   time.Now(),
		}
	}

	return nil
}

// calculateTokensPerMinute calculates the token rate (approximation based on session duration)
func (e *Engine) calculateTokensPerMinute(metrics SessionMetrics) int64 {
	if metrics.Duration.Minutes() < 0.1 {
		return 0 // Avoid division by zero for very short sessions
	}
	totalTokens := metrics.TokensIn + metrics.TokensOut
	return int64(float64(totalTokens) / metrics.Duration.Minutes())
}

// calculateRequestsPerMinute calculates the request rate
func (e *Engine) calculateRequestsPerMinute(metrics SessionMetrics) int64 {
	if len(metrics.RequestTimes) == 0 {
		return 0
	}

	// Look at requests in the last minute
	cutoff := time.Now().Add(-time.Minute)
	count := 0
	for _, t := range metrics.RequestTimes {
		if t.After(cutoff) {
			count++
		}
	}

	return int64(count)
}

// evaluateRateAnomaly uses Poisson statistics to detect abnormal request rate spikes.
// It splits RequestTimes into a baseline and test window, computing whether the
// observed rate in the test window is statistically anomalous relative to the baseline.
func (e *Engine) evaluateRateAnomaly(rule Rule, metrics SessionMetrics) *Violation {
	minSamples := rule.MinSamples
	if minSamples <= 0 {
		minSamples = 10
	}

	times := metrics.RequestTimes
	if len(times) < minSamples || len(times) < 2 {
		return nil
	}

	// Split into two halves: older = baseline, recent = test
	mid := len(times) / 2
	baseline := times[:mid]
	test := times[mid:]

	// Compute baseline rate (requests per second) and scale to test window duration
	baselineDuration := baseline[len(baseline)-1].Sub(baseline[0]).Seconds()
	if baselineDuration <= 0 {
		return nil // All baseline requests at same instant — can't establish rate
	}
	baselineRate := float64(len(baseline)) / baselineDuration // requests/sec

	testDuration := test[len(test)-1].Sub(test[0]).Seconds()
	if testDuration <= 0 {
		// All test requests at same instant — use a small window (1 second)
		testDuration = 1.0
	}

	// Expected count in the test window based on baseline rate
	lambda := baselineRate * testDuration
	k := len(test)

	threshold := rule.ThresholdFloat
	if threshold <= 0 || math.IsNaN(threshold) || math.IsInf(threshold, 1) {
		threshold = 0.01
	}

	p := PoissonSurvival(lambda, k)
	if p < threshold {
		v := &Violation{
			RuleName:      rule.Name,
			Description:   rule.Description,
			Severity:      rule.Severity,
			Action:        rule.Action,
			Timestamp:     time.Now(),
			EventCategory: "rate_anomaly",
			FrameworkRef:  "M3-POISSON",
		}
		v.Anomaly = &AnomalyEvidence{
			DetectedAt: v.Timestamp,
			Metric:     "p_value", Score: p, Comparison: "lt", Threshold: threshold,
			Samples: len(times), MinSamples: minSamples, ExpectedRequests: lambda, ObservedRequests: k,
		}

		return v
	}

	return nil
}

// evaluateCompoundAnomaly uses adaptive CUSUM + Shannon entropy compound scoring
// to detect anomalous bursts in real-time. Designed for agentic traffic where
// legitimate execution bursts are high-rate but low-entropy, while exfiltration
// bursts are high-rate AND high-entropy.
func (e *Engine) evaluateCompoundAnomaly(rule Rule, metrics SessionMetrics) *Violation {
	if len(metrics.RequestTimes) == 0 {
		return nil
	}

	minSamples := rule.MinSamples
	if minSamples <= 0 {
		minSamples = DefaultWarmupRequests
	}
	if len(metrics.RequestTimes) < minSamples {
		return nil
	}

	threshold := rule.ThresholdFloat
	if threshold <= 0 || math.IsNaN(threshold) || math.IsInf(threshold, 1) {
		threshold = DefaultCompoundThreshold
	}

	// Get or create per-session detector
	e.mu.Lock()
	det, ok := e.detectors[metrics.SessionID]
	if ok && det.newerThan(metrics.StartTime, metrics.ResumeCount) {
		e.mu.Unlock()
		return nil // A newer session has already claimed this ID.
	}
	created := !ok || !det.startedAt.Equal(metrics.StartTime) || det.resumeCount != metrics.ResumeCount
	if created {
		det = NewSessionDetector(CompoundAnomalyConfig{CompoundThreshold: threshold})
		det.startedAt = metrics.StartTime
		det.resumeCount = metrics.ResumeCount
		e.detectors[metrics.SessionID] = det
	}
	e.mu.Unlock()

	// Check after publishing so a concurrent end either sees this entry or
	// has already made the session inactive. Never call into a session while
	// holding the policy lock, and only remove the detector we installed.
	if created && metrics.IsActive != nil && !metrics.IsActive() {
		e.mu.Lock()
		if e.detectors[metrics.SessionID] == det {
			delete(e.detectors, metrics.SessionID)
		}
		e.mu.Unlock()
		return nil
	}

	// Feed the latest request time (content bytes handled separately via content path)
	latest := metrics.RequestTimes[len(metrics.RequestTimes)-1]
	score, rate, entropy := det.updateScores(latest, nil)

	if score > threshold {
		v := &Violation{
			RuleName:      rule.Name,
			Description:   rule.Description,
			Severity:      rule.Severity,
			Action:        rule.Action,
			Timestamp:     time.Now(),
			EventCategory: "compound_anomaly",
			FrameworkRef:  "M3-CUSUM",
		}
		v.Anomaly = &AnomalyEvidence{
			DetectedAt: v.Timestamp,
			Metric:     "compound_score", Score: score, Comparison: "gt", Threshold: threshold,
			Samples: len(metrics.RequestTimes), MinSamples: minSamples, RateScore: rate, EntropyScore: entropy,
		}

		return v
	}

	return nil
}

func (e *Engine) notifyAnomaly(sessionID string, v Violation) {
	e.mu.RLock()
	cb := e.anomalyCallback
	e.mu.RUnlock()
	if cb != nil {
		v.Anomaly = v.Anomaly.clone()
		cb(sessionID, v)
	}
}

// UpdateDetectorContent feeds content bytes to a session's compound anomaly detector
// for incremental entropy tracking. Call this from the content evaluation path.
func (e *Engine) UpdateDetectorContent(sessionID string, content []byte) {
	e.mu.RLock()
	det, ok := e.detectors[sessionID]
	e.mu.RUnlock()
	if !ok || len(content) == 0 {
		return
	}
	det.addBytes(content)
}

// GetDetector returns the compound anomaly detector for a session, if one exists.
func (e *Engine) GetDetector(sessionID string) *SessionDetector {
	e.mu.RLock()
	det := e.detectors[sessionID]
	e.mu.RUnlock()
	return det
}

// CleanupDetector removes a session's detector state (call on session end).
func (e *Engine) CleanupDetector(sessionID string) {
	e.mu.Lock()
	delete(e.detectors, sessionID)
	e.mu.Unlock()
}

// SetAnomalyCallback registers a callback invoked when compound or rate anomaly
// violations fire. A non-finite measurement leaves Violation.Anomaly nil
// while the finding and its event ID remain available.
func (e *Engine) SetAnomalyCallback(cb func(sessionID string, violation Violation)) {
	e.mu.Lock()
	e.anomalyCallback = cb
	e.mu.Unlock()
}

// ContentCheckResult contains the result of content inspection
type ContentCheckResult struct {
	Violations      []Violation
	ShouldBlock     bool
	ShouldTerminate bool
}

// ContentSource provides attribution for where content originated in a request
type ContentSource struct {
	Role         string // "user", "assistant", "system", "tool"
	MessageIndex int    // Position in the messages array (-1 for top-level system)
	Content      string // Full message content (for audit logging)
}

// EvaluateContent checks request content against content rules (backward compatible)
func (e *Engine) EvaluateContent(sessionID, content string) *ContentCheckResult {
	return e.EvaluateRequestContent(sessionID, content)
}

// EvaluateRequestContent checks request content against request-applicable rules
func (e *Engine) EvaluateRequestContent(sessionID, content string) *ContentCheckResult {
	return e.evaluateContentWithTarget(sessionID, content, RuleTargetRequest, nil)
}

// EvaluateResponseContent checks response content against response-applicable rules
func (e *Engine) EvaluateResponseContent(sessionID, content string) *ContentCheckResult {
	return e.evaluateContentWithTarget(sessionID, content, RuleTargetResponse, nil)
}

// EvaluateContentWithSource checks content with source attribution for structured logging
func (e *Engine) EvaluateContentWithSource(sessionID, content string, target RuleTarget, source *ContentSource) *ContentCheckResult {
	return e.evaluateContentWithTarget(sessionID, content, target, source)
}

// EvaluateMessages scans each message individually, returning a merged result with per-message attribution.
// This is the preferred method for request scanning — it preserves which role/message triggered each violation.
func (e *Engine) EvaluateMessages(sessionID string, messages []MessageToScan) *ContentCheckResult {
	if len(messages) == 0 {
		return nil
	}

	merged := &ContentCheckResult{}
	for _, msg := range messages {
		source := &ContentSource{Role: msg.Role, MessageIndex: msg.Index, Content: msg.Content}
		result := e.evaluateContentWithTarget(sessionID, msg.Content, RuleTargetRequest, source)
		if result != nil {
			merged.Violations = append(merged.Violations, result.Violations...)
			if result.ShouldBlock {
				merged.ShouldBlock = true
			}
			if result.ShouldTerminate {
				merged.ShouldTerminate = true
			}
		}
	}

	if len(merged.Violations) > 0 {
		return merged
	}
	return nil
}

// MessageToScan represents a single message to evaluate
type MessageToScan struct {
	Role    string // "user", "assistant", "system", "tool"
	Index   int    // Position in the messages array (-1 for top-level system)
	Content string // Text content to scan
	// SkippedBlocks counts content blocks of this message that are not
	// represented in Content (images, documents, other non-text blocks).
	// The policy engine ignores it; the semantic assessor uses it so a
	// partial view is never recorded as a complete scan.
	SkippedBlocks int
}

// evaluateContentWithTarget is the internal implementation that filters by target
func (e *Engine) evaluateContentWithTarget(sessionID, content string, target RuleTarget, source *ContentSource) *ContentCheckResult {
	// Snapshot rules and audit mode under read lock to avoid races with ReloadConfig
	e.mu.RLock()
	compiledRules := e.compiledRules
	auditMode := e.auditMode
	private := e.metadataOnly != nil && e.metadataOnly(sessionID)
	e.mu.RUnlock()

	if content == "" {
		return nil
	}

	// Check if we have any entropy rules
	e.mu.RLock()
	hasEntropyRules := false
	for _, r := range e.rules {
		if r.Type == RuleTypeContentEntropy {
			hasEntropyRules = true
			break
		}
	}
	e.mu.RUnlock()

	if len(compiledRules) == 0 && !hasEntropyRules {
		return nil
	}

	result := &ContentCheckResult{}
	contentLower := strings.ToLower(content)
	// The decision covers the message the violations come from, and applies
	// whether or not a caller passes a source: the raw-body fallback, the
	// streaming scanner and the websocket handlers pass none. If a source
	// message differs from the content checked, check it too.
	redactSource := private || redactsSource(compiledRules, contentLower)
	if source != nil && !redactSource && source.Content != content {
		redactSource = redactsSource(compiledRules, strings.ToLower(source.Content))
	}

	for _, cr := range compiledRules {
		// Skip rules that don't apply to this target
		if !ruleAppliesToTarget(cr.Target, target) {
			continue
		}

		for i, re := range cr.CompiledPatterns {
			if match := re.FindString(contentLower); match != "" {
				violation := Violation{
					RuleName:       cr.Name,
					Description:    cr.Description,
					Severity:       cr.Severity,
					MatchedText:    matchedText(cr.RedactMatch || redactSource, match),
					MatchedPattern: cr.Patterns[i],
					Action:         cr.Action,
					Timestamp:      time.Now(),
					EventCategory:  categoryFromRuleName(cr.Name),
					FrameworkRef:   frameworkRefFromDescription(cr.Description),
				}

				// Add source attribution and compute effective severity
				if source != nil {
					violation.SourceRole = source.Role
					violation.MessageIndex = source.MessageIndex
					violation.SourceContent = recordedSourceContent(redactSource, source.Content, e.maxCaptureSize)
					violation.EffectiveSeverity = effectiveSeverity(cr.Severity, source.Role)
				} else {
					violation.EffectiveSeverity = cr.Severity
				}

				result.Violations = append(result.Violations, violation)

				// Only enforce actions if not in audit mode
				if !auditMode {
					switch cr.Action {
					case "block":
						result.ShouldBlock = true
					case "terminate":
						result.ShouldTerminate = true
						result.ShouldBlock = true
					}
				}

				// Structured log for dashboard + SIEM consumption
				actionMsg := cr.Action
				if auditMode {
					actionMsg = cr.Action + " (audit-only)"
				}

				targetStr := "request"
				if target == RuleTargetResponse {
					targetStr = "response"
				}

				logAttrs := []any{
					"session_id", sessionID,
					"rule", cr.Name,
					"severity", cr.Severity,
					"action", actionMsg,
					"target", targetStr,
					"matched", loggedMatch(cr.RedactMatch || redactSource, match),
					"event_category", violation.EventCategory,
					"framework_ref", violation.FrameworkRef,
					"audit_mode", auditMode,
				}
				if source != nil {
					logAttrs = append(logAttrs,
						"source_role", source.Role,
						"message_index", source.MessageIndex,
						"effective_severity", violation.EffectiveSeverity,
						"source_content", loggedSourceContent(redactSource, source.Content),
					)
				}

				slog.Warn("content policy violation detected", logAttrs...)

				e.recordViolations(sessionID, []Violation{violation})
				break // One match per rule is enough
			}
		}
	}

	// Feed content to compound anomaly detector for incremental entropy
	e.UpdateDetectorContent(sessionID, []byte(content))

	// Check entropy rules (separate from regex matching)
	e.mu.RLock()
	rules := e.rules
	e.mu.RUnlock()
	for _, rule := range rules {
		if rule.Type != RuleTypeContentEntropy {
			continue
		}
		if !ruleAppliesToTarget(rule.Target, target) {
			continue
		}
		if v := e.evaluateContentEntropy(content, rule, source, redactSource); v != nil {
			result.Violations = append(result.Violations, *v)
			if !auditMode {
				switch rule.Action {
				case "block":
					result.ShouldBlock = true
				case "terminate":
					result.ShouldTerminate = true
					result.ShouldBlock = true
				}
			}
			e.recordViolations(sessionID, []Violation{*v})
		}
	}

	if len(result.Violations) > 0 {
		return result
	}
	return nil
}

// evaluateContentEntropy checks if content has anomalously high Shannon entropy,
// which indicates obfuscated/encoded content (base64, hex) evading regex patterns.
func (e *Engine) evaluateContentEntropy(content string, rule Rule, source *ContentSource, redactSource bool) *Violation {
	e.mu.RLock()
	maxCaptureSize := e.maxCaptureSize
	e.mu.RUnlock()
	return entropyViolation(ShannonEntropy([]byte(content)), int64(len(content)), rule, source, redactSource, maxCaptureSize)
}

func entropyViolation(entropy float64, size int64, rule Rule, source *ContentSource, redactSource bool, maxCaptureSize int) *Violation {
	minSamples := rule.MinSamples
	if minSamples <= 0 {
		minSamples = 50
	}
	if size < int64(minSamples) {
		return nil
	}

	threshold := rule.ThresholdFloat
	if threshold <= 0 {
		threshold = 5.5
	}

	if entropy <= threshold {
		return nil
	}

	v := &Violation{
		RuleName:      rule.Name,
		Description:   rule.Description,
		Severity:      rule.Severity,
		Action:        rule.Action,
		Timestamp:     time.Now(),
		EventCategory: "content_entropy",
		FrameworkRef:  "M3-SHANNON",
	}
	if source != nil {
		v.SourceRole = source.Role
		v.MessageIndex = source.MessageIndex
		v.SourceContent = recordedSourceContent(redactSource, source.Content, maxCaptureSize)
		v.EffectiveSeverity = effectiveSeverity(rule.Severity, source.Role)
	} else {
		v.EffectiveSeverity = rule.Severity
	}
	return v
}

// ruleAppliesToTarget checks if a rule should be evaluated for the given target
func ruleAppliesToTarget(ruleTarget RuleTarget, evaluationTarget RuleTarget) bool {
	// Default (empty or "both") applies to everything
	if ruleTarget == "" || ruleTarget == RuleTargetBoth {
		return true
	}
	return ruleTarget == evaluationTarget
}

// HasBlockingResponseRules reports whether any response rule can block or terminate.
func (e *Engine) HasBlockingResponseRules() bool {
	blocking, _ := e.ResponseScanRequirements()
	return blocking
}

// ResponseScanRequirements reads one configuration snapshot. Entropy depends
// on the whole reply and tool calls can span events, so enforcement of either
// needs the complete response before headers are committed.
func (e *Engine) ResponseScanRequirements() (blocking, buffer bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, rule := range e.rules {
		if rule.Type == RuleTypeContentEntropy && ruleAppliesToTarget(rule.Target, RuleTargetResponse) && (rule.Action == "block" || rule.Action == "terminate") {
			return true, !e.auditMode
		}
	}
	for _, rule := range e.compiledToolRules {
		if rule.Action == "block" || rule.Action == "terminate" {
			return true, !e.auditMode
		}
	}
	for _, rule := range e.compiledRules {
		if ruleAppliesToTarget(rule.Target, RuleTargetResponse) && (rule.Action == "block" || rule.Action == "terminate") {
			return true, false
		}
	}
	return false, false
}

// EnforcementEpoch is zero during audit. Crossing into audit invalidates
// earlier bindings even when no requests run before enforcement resumes.
func (e *Engine) EnforcementEpoch() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.enforcementEpochLocked()
}

// SetAgentPolicyListener installs the process-local revocation hook at startup.
func (e *Engine) SetAgentPolicyListener(notify func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onAgentReload = notify
}

// WithAgentPolicy pins both the enforcement epoch and the configuration
// revision for a short, memory-only operation. Never call the engine inside it.
func (e *Engine) WithAgentPolicy(visit func(epoch, revision uint64) error) error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return visit(e.enforcementEpochLocked(), e.agentRevision)
}

func (e *Engine) enforcementEpochLocked() uint64 {
	if e.auditMode {
		return 0
	}
	return e.auditTransitions + 1
}

// IsAuditMode returns true if the engine is in audit (dry-run) mode
func (e *Engine) IsAuditMode() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.auditMode
}

// truncateMatch truncates a matched string for logging
func truncateMatch(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// maxSeenDecisionIDsPerSession caps the per-session set of semantic
// DecisionIDs that RecordSemanticViolation refuses to record twice. When it
// is full the oldest ID is evicted, so a replay arriving more than 1024
// semantic decisions later would be accepted again. That is implausible: a
// DecisionID is replayed within one request's inline/async lifetime, not
// across a thousand later decisions.
const maxSeenDecisionIDsPerSession = 1024

// seenDecisionIDs is a bounded FIFO set of event IDs. Not safe for
// concurrent use; the engine guards it with mu.
type seenDecisionIDs struct {
	ids  map[string]struct{}
	ring []string // insertion order, at most maxSeenDecisionIDsPerSession
	next int      // index of the oldest entry once ring is full
}

func newSeenDecisionIDs() *seenDecisionIDs {
	return &seenDecisionIDs{ids: make(map[string]struct{})}
}

func (s *seenDecisionIDs) contains(id string) bool {
	_, ok := s.ids[id]
	return ok
}

// add records id, evicting the oldest entry when the set is full.
func (s *seenDecisionIDs) add(id string) {
	if len(s.ring) < maxSeenDecisionIDsPerSession {
		s.ring = append(s.ring, id)
	} else {
		delete(s.ids, s.ring[s.next])
		s.ring[s.next] = id
		s.next = (s.next + 1) % maxSeenDecisionIDsPerSession
	}
	s.ids[id] = struct{}{}
}

// eventIDFor derives a stable identity for one violation occurrence.
//
// A semantic violation's identity is its decision ID: the same decision
// arriving twice (a retry, inline then async) is one event and must
// contribute once, so seq is ignored for it. Everything else is identified
// by rule, role, timestamp and seq, the rule's ordinal within the session
// (how many times the session had already recorded that rule). The
// timestamp alone is not enough: wall-clock resolution on darwin is about a
// microsecond, so two firings of one rule can share it. The ordinal comes
// from the session's own history, not the clock, so replaying the same
// sequence of violations reproduces the same IDs. The material is
// identifiers only, never request content, and the ID is a truncated
// SHA-256 of it.
func eventIDFor(sessionID string, seq int, v Violation) string {
	var material string
	if v.Semantic != nil && v.Semantic.DecisionID != "" {
		material = "semantic\x00" + sessionID + "\x00" + v.Semantic.DecisionID
	} else {
		material = "rule\x00" + sessionID + "\x00" + v.RuleName + "\x00" +
			v.SourceRole + "\x00" + v.Timestamp.UTC().Format(time.RFC3339Nano) +
			"\x00" + strconv.Itoa(seq)
	}
	sum := sha256.Sum256([]byte("elida.event.v1\x00" + material))
	return "ev_" + hex.EncodeToString(sum[:16])
}

// eventWeight is the undecayed points one event contributes:
// severityWeight x sourceRoleWeight. calculateRiskScore, scoreAt and the
// WouldContributePoints diagnostic all use it, so the diagnostic can never
// drift from the real weighting.
func eventWeight(severity Severity, sourceRole string) float64 {
	severityWeight := SeverityWeights[severity]
	if severityWeight == 0 {
		severityWeight = 1.0
	}
	sourceWeight := SourceRoleWeights[sourceRole]
	if sourceWeight == 0 {
		sourceWeight = 1.0 // Unknown source — full weight
	}
	return severityWeight * sourceWeight
}

// recordViolations records violations for a session, then feeds the
// accepted events to the correlator and records its matches.
//
// Observe runs with e.mu released: the correlator has its own sharded locks,
// and holding the policy write lock across it would stall every policy
// check on the request path for the length of the evaluation (wiring
// review I-3). The lock order stays policy -> correlation (Forget runs under
// e.mu); correlation never calls back. Matches are then recorded through the
// same per-violation path under the lock again, deduplicated by match ID.
func (e *Engine) recordViolations(sessionID string, violations []Violation) {
	if e.activeResume != nil && len(violations) > 0 && violations[0].generation.startedAt.IsZero() {
		start, resumes := e.activeResume(sessionID)
		for i := range violations {
			violations[i].generation = sessionGeneration{start, resumes}
		}
	}
	e.mu.Lock()
	corr := e.correlation
	inputs := e.recordViolationsLocked(sessionID, violations, corr)
	// The flagged entry identifies this session instance: release and
	// remove delete it, and a reused ID gets a new one.
	instance := e.flaggedSessions[sessionID]
	e.mu.Unlock()

	if len(inputs) == 0 {
		return
	}
	e.correlationQueued.Add(uint64(len(inputs)))
	if e.beforeObserve != nil {
		e.beforeObserve()
	}
	matches := corr.Observe(sessionID, inputs)

	e.mu.Lock()
	defer e.mu.Unlock()
	if current := e.flaggedSessions[sessionID]; current != instance || e.retained[sessionID] != 0 {
		// The session instance ended (released, removed or retained), or
		// was replaced by a reused ID, while Observe ran. This Observe may
		// have re-created its correlation state after the session-end
		// Forget, so forget it again: a reused ID must not inherit partial
		// history. Its matches belong to an instance that is gone.
		corr.Forget(sessionID)
		e.correlationDiscarded.Add(uint64(len(matches)))
		return
	}
	if len(matches) == 0 {
		return
	}
	if e.correlation != corr {
		// The engine was replaced (ReloadConfig with a changed block)
		// during Observe: its matches follow rules no longer in force.
		e.correlationDiscarded.Add(uint64(len(matches)))
		return
	}
	e.recordMatchesLocked(sessionID, matches, violations[0].generation)
}

// recordMatchesLocked attributes a match to the batch that completed it,
// even if the session resumed again while the correlator was running.
func (e *Engine) recordMatchesLocked(sessionID string, matches []correlation.Match, generation sessionGeneration) {
	matchViolations := make([]Violation, len(matches))
	for i, m := range matches {
		matchViolations[i] = e.matchViolationLocked(m)
		matchViolations[i].generation = generation
	}
	e.recordViolationsLocked(sessionID, matchViolations, nil)
}

// correlationGroup is an event's count_by: message key: its source role and
// message index. A violation attributed to a message (it carries a source
// role, or semantic evidence) is keyed on role:index, index 0 included:
// several windows of one long message are one message. Only a violation
// with no message at all (metric and anomaly violations: no role, no
// semantic evidence) is its own group, so it counts per event.
func correlationGroup(v Violation) string {
	if v.Semantic == nil && v.SourceRole == "" {
		return ""
	}
	return v.SourceRole + ":" + strconv.Itoa(v.MessageIndex)
}

// CorrelationStats are the correlator's counters plus the policy engine's
// own: events queued to Observe, matches recorded, matches refused as
// duplicates, and matches discarded because their session ended while
// Observe ran. Served at GET /control/flagged/stats under "correlation".
//
// The Tool* counters describe the tool lane (toollane.go): batches queued;
// batches dropped because the lane, the session's quota or the byte budget
// was full; calls dropped past MaxToolCallsPerBatch; batches discarded
// because their session ended or was retained, or the correlator was
// replaced, before they ran; tool-session states evicted by the LRU;
// batches refused after CloseToolLane; and batches abandoned (queued or
// mid-categorization) when CloseToolLane stopped the workers.
type CorrelationStats struct {
	correlation.Stats
	EventsQueued     uint64 `json:"events_queued"`
	MatchesRecorded  uint64 `json:"matches_recorded"`
	MatchesDuplicate uint64 `json:"matches_duplicate"`
	MatchesDiscarded uint64 `json:"matches_discarded"`

	ToolBatchesQueued    uint64 `json:"tool_batches_queued"`
	ToolBatchesDropped   uint64 `json:"tool_batches_dropped"`
	ToolCallsDropped     uint64 `json:"tool_calls_dropped"`
	ToolBatchesDiscarded uint64 `json:"tool_batches_discarded"`
	ToolSessionsEvicted  uint64 `json:"tool_sessions_evicted"`
	ToolBatchesRefused   uint64 `json:"tool_batches_refused"`
	ToolBatchesAbandoned uint64 `json:"tool_batches_abandoned"`
}

// CorrelationSetup returns the installed correlator's normalized rules and
// the tool taxonomy, for a startup summary that describes what was built
// rather than rebuilding it. Both are nil when correlation is off; the
// taxonomy is nil when no tool_categories are configured.
func (e *Engine) CorrelationSetup() ([]correlation.Rule, *correlation.Taxonomy) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.correlation.Rules(), e.taxonomy
}

// matchViolationLocked turns a correlation match into a violation. The
// caller holds e.mu (it reads auditMode).
func (e *Engine) matchViolationLocked(m correlation.Match) Violation {
	// D5: an enforce rule is capped to evidence-only under policy.mode
	// audit. Evaluated at record time because policy.mode is
	// runtime-editable.
	evidenceOnly := m.Mode != correlation.ModeEnforce || e.auditMode
	severity := Severity(m.Severity)
	var wouldContribute float64
	if evidenceOnly {
		wouldContribute = eventWeight(severity, "correlation")
	}
	return Violation{
		RuleName:    CorrelationRulePrefix + m.Rule,
		Description: "Temporal correlation rule " + m.Rule + " matched " + strconv.Itoa(len(m.EventIDs)) + " events",
		Severity:    severity, EffectiveSeverity: severity,
		Action: "flag", Timestamp: m.LastEvent,
		EventCategory: CategoryCorrelationMatch,
		EventID:       m.ID,
		SourceRole:    "correlation", EvidenceOnly: evidenceOnly,
		WouldContributePoints: wouldContribute,
		Correlation: &CorrelationEvidence{
			MatchID:    m.ID,
			Rule:       m.Rule,
			Shape:      string(m.Shape),
			Mode:       string(m.Mode),
			EventIDs:   append([]string(nil), m.EventIDs...),
			Categories: append([]string(nil), m.Categories...),
			FirstEvent: m.FirstEvent,
			LastEvent:  m.LastEvent,
		},
	}
}

// recordViolationsLocked records violations for a session and returns the
// correlation inputs for the accepted events that corr wants (nil when corr
// is nil). The caller holds e.mu.
func (e *Engine) recordViolationsLocked(sessionID string, violations []Violation, corr *correlation.Engine) []correlation.Event {
	var inputs []correlation.Event

	flagged, exists := e.flaggedSessions[sessionID]
	if !exists {
		flagged = &FlaggedSession{
			SessionID:       sessionID,
			FirstFlagged:    time.Now(),
			Violations:      []Violation{},
			ViolationCounts: make(map[string]int),
		}
		e.flaggedSessions[sessionID] = flagged
	}

	// Initialize ViolationCounts if nil (for backwards compatibility)
	if flagged.ViolationCounts == nil {
		flagged.ViolationCounts = make(map[string]int)
	}

	// Add new violations (avoid duplicates by rule name for the list)
	existingRules := make(map[string]bool)
	for _, v := range flagged.Violations {
		existingRules[v.RuleName] = true
	}

	// recorded counts violations accepted from this batch; contributed is
	// set only when an event that counts toward the score was appended.
	recorded := 0
	contributed := false

	for i, v := range violations {
		if len(v.Frameworks) == 0 {
			v.Frameworks = slices.Clone(e.ruleFrameworks[v.RuleName])
		} else {
			v.Frameworks = slices.Clone(v.Frameworks)
		}
		if v.EventID == "" {
			v.EventID = eventIDFor(sessionID, flagged.ViolationCounts[v.RuleName], v)
		}
		if v.generation.newerThan(flagged.generation.startedAt, flagged.generation.resumeCount) {
			flagged.generation = v.generation
		}
		if v.isAnomaly() {
			violations[i].EventID = v.EventID
			if v.Anomaly != nil && !v.Anomaly.Finite() {
				slog.Warn("omitting non-finite anomaly measurement", "rule", v.RuleName, "event_id", v.EventID)
				v.Anomaly, violations[i].Anomaly = nil, nil
			} else {
				v.Anomaly = v.Anomaly.clone()
			}
		}

		// A semantic decision is one event however many times it arrives:
		// refuse a DecisionID this session has already recorded. The first
		// recording wins (see RecordSemanticViolation).
		if v.Semantic != nil && v.Semantic.DecisionID != "" {
			seen := e.seenSemanticEvents[sessionID]
			if seen == nil {
				seen = newSeenDecisionIDs()
				e.seenSemanticEvents[sessionID] = seen
			}
			if seen.contains(v.EventID) {
				slog.Debug("duplicate semantic decision refused",
					"session_id", sessionID,
					"rule", v.RuleName,
					"severity", v.Severity,
					"evidence_only", v.EvidenceOnly,
					"event_id", v.EventID,
				)
				continue
			}
			seen.add(v.EventID)
		}
		// A correlation match is one event however often it arrives (a
		// re-observed event after a history eviction or a Forget can
		// re-complete it): refuse a match ID this session already
		// recorded (wiring review M-7).
		if v.EventCategory == CategoryCorrelationMatch {
			seen := e.seenMatchEvents[sessionID]
			if seen == nil {
				seen = newSeenDecisionIDs()
				e.seenMatchEvents[sessionID] = seen
			}
			if seen.contains(v.EventID) {
				e.correlationDuplicates.Add(1)
				slog.Debug("duplicate correlation match refused",
					"session_id", sessionID, "rule", v.RuleName, "event_id", v.EventID)
				continue
			}
			seen.add(v.EventID)
			e.correlationRecorded.Add(1)
		}
		recorded++

		// Always increment count (don't deduplicate)
		flagged.ViolationCounts[v.RuleName]++

		// Record an event for decay calculation. Observe-only rules record
		// nothing at all; evidence-only violations record an event that
		// correlation can see but that contributes no risk.
		if !e.observeRules[v.RuleName] {
			event := ViolationEvent{
				EventID:       v.EventID,
				RuleName:      v.RuleName,
				Severity:      v.Severity,
				SourceRole:    v.SourceRole,
				EventCategory: v.EventCategory,
				EvidenceOnly:  v.EvidenceOnly,
				Timestamp:     v.Timestamp,
			}
			flagged.ViolationEvents = append(flagged.ViolationEvents, event)
			// A match (CategoryCorrelationMatch) is never wanted, so the
			// match-recording pass collects nothing and cannot recurse.
			if corr != nil && corr.Wants(event.EventCategory) {
				inputs = append(inputs, correlation.Event{
					ID: event.EventID, Category: event.EventCategory,
					Group: correlationGroup(v), Timestamp: event.Timestamp,
				})
			}
			if v.Semantic != nil {
				flagged.SemanticDecisions, flagged.SemanticDecisionsDropped = appendSemanticDecision(
					flagged.SemanticDecisions, flagged.SemanticDecisionsDropped, semanticDecisionOf(v))
			}
			if !v.EvidenceOnly {
				contributed = true
			}
		}

		if !existingRules[v.RuleName] {
			flagged.Violations = append(flagged.Violations, v)
			existingRules[v.RuleName] = true
		} else {
			// Update existing violation with new values
			for i := range flagged.Violations {
				if flagged.Violations[i].RuleName == v.RuleName {
					existing := &flagged.Violations[i]
					if (v.Semantic != nil) != (existing.Semantic != nil) ||
						(v.EventCategory == CategoryCorrelationMatch) != (existing.EventCategory == CategoryCorrelationMatch) {
						// Different kinds (a semantic decision or a
						// correlation match, and a config rule sharing a
						// name): never mix them or replace one with the
						// other; only "last fired" advances. Config
						// validation and the control API reserve the
						// semantic names and the "correlation." prefix.
						if v.Timestamp.After(existing.Timestamp) {
							existing.Timestamp = v.Timestamp
						}
						break
					}
					if v.Semantic != nil {
						// A semantic entry describes one decision, never a
						// mix of two (see mergeSemanticViolation).
						flagged.mergeSemanticViolation(existing, v)
						break
					}
					if v.isAnomaly() || existing.isAnomaly() || existing.reportedAtEnd {
						// Keep the evidence, rule configuration and event ID from one
						// firing, even when a rule changes type on reload.
						if (!v.EvidenceOnly || existing.EvidenceOnly) && !v.Timestamp.Before(existing.Timestamp) {
							*existing = v
						}
						break
					}
					existing.ActualValue = v.ActualValue
					existing.Timestamp = v.Timestamp
					// The tags in force when the rule last fired, like its
					// EventID: a reload may have changed them.
					existing.Frameworks = v.Frameworks
					// Once a rule has contributed, a later evidence-only
					// firing must not relabel the entry as evidence-only.
					if !v.EvidenceOnly || existing.EvidenceOnly {
						existing.EventID = v.EventID
						existing.generation = v.generation
						existing.EvidenceOnly = v.EvidenceOnly
						existing.WouldContributePoints = v.WouldContributePoints
						existing.Semantic = v.Semantic
						if v.Correlation != nil {
							// A correlation entry describes one match,
							// never a mix of two.
							existing.Correlation = v.Correlation
							existing.Description = v.Description
						}
					}
					break
				}
			}
		}
	}

	// Every violation was a refused duplicate: nothing happened, so touch
	// nothing (not LastFlagged, MaxSeverity, the score or the action).
	if exists && len(violations) > 0 && recorded == 0 {
		return inputs
	}

	flagged.LastFlagged = time.Now()
	flagged.MaxSeverity = e.calculateMaxSeverity(flagged.Violations)

	// Calculate risk score and determine ladder action. Only a contributing
	// event can change the score. Recomputing after a non-contributing batch
	// (evidence-only or observe-only) would rebuild RiskScore from events
	// alone, erasing AddExternalRiskPoints and refreshing decay, so an event
	// that "contributes no risk" could step the session down the ladder. A
	// newly flagged session is computed once so it gets its initial action.
	if e.riskLadderEnabled && (contributed || !exists) {
		previous := flagged.RiskScore
		flagged.RiskScore = e.calculateRiskScore(flagged)
		e.notifyRiskChange(flagged, previous)
		flagged.CurrentAction, flagged.ThrottleRate = e.determineRiskAction(flagged.RiskScore)

		slog.Info("risk score updated",
			"session_id", sessionID,
			"risk_score", flagged.RiskScore,
			"action", flagged.CurrentAction,
			"throttle_rate", flagged.ThrottleRate,
		)
	}
	return inputs
}

// calculateRiskScore computes risk score using exponential decay and source-role weighting.
//
// Each violation event contributes: severityWeight × sourceRoleWeight × e^(-λt)
// where t is seconds since the event occurred and λ is the decay rate.
//
// This means:
//   - Recent violations from user messages score highest
//   - Old violations from assistant echoes contribute almost nothing
//   - Score naturally decays over time, so one-time false positives don't permanently inflate risk
func (e *Engine) calculateRiskScore(fs *FlaggedSession) float64 {
	now := time.Now()
	var score float64

	for _, event := range fs.ViolationEvents {
		// Evidence-only events are available to temporal correlation but
		// contribute nothing to the authoritative score.
		if event.EvidenceOnly {
			continue
		}

		// Exponential decay: e^(-λt) where t is seconds since event
		elapsed := now.Sub(event.Timestamp).Seconds()
		decay := math.Exp(-DefaultDecayLambda * elapsed)

		score += eventWeight(event.Severity, event.SourceRole) * decay
	}

	if score > MaxRiskScore {
		score = MaxRiskScore
	}
	return score
}

// RiskScorePoint is a single point in the risk score time series.
type RiskScorePoint struct {
	Timestamp time.Time `json:"timestamp"`
	Score     float64   `json:"score"`
	Action    string    `json:"action"`
}

// ComputeRiskCurve reconstructs the risk score over time from violation events.
// It returns a point at each violation event plus regular interval samples.
func (e *Engine) ComputeRiskCurve(sessionID string) []RiskScorePoint {
	e.mu.RLock()
	fs := e.flaggedSessions[sessionID]
	e.mu.RUnlock()

	if fs == nil || len(fs.ViolationEvents) == 0 {
		return nil
	}

	events := fs.ViolationEvents
	start := events[0].Timestamp
	now := time.Now()
	duration := now.Sub(start)

	// Choose interval: ~50 points max
	interval := duration / 50
	if interval < time.Second {
		interval = time.Second
	}

	var points []RiskScorePoint

	for t := start; t.Before(now) || t.Equal(now); t = t.Add(interval) {
		score := e.scoreAt(events, t)
		action, _ := e.determineRiskAction(score)
		points = append(points, RiskScorePoint{
			Timestamp: t,
			Score:     math.Round(score*100) / 100,
			Action:    action,
		})
	}

	// Always include current point
	score := e.scoreAt(events, now)
	action, _ := e.determineRiskAction(score)
	points = append(points, RiskScorePoint{
		Timestamp: now,
		Score:     math.Round(score*100) / 100,
		Action:    action,
	})

	return points
}

// scoreAt computes the risk score at a specific moment in time.
func (e *Engine) scoreAt(events []ViolationEvent, at time.Time) float64 {
	var score float64
	for _, event := range events {
		if event.EvidenceOnly {
			continue // excluded here too, so the curve matches the score
		}
		if event.Timestamp.After(at) {
			continue // Event hasn't happened yet at this time
		}
		elapsed := at.Sub(event.Timestamp).Seconds()
		decay := math.Exp(-DefaultDecayLambda * elapsed)
		score += eventWeight(event.Severity, event.SourceRole) * decay
	}
	if score > MaxRiskScore {
		score = MaxRiskScore
	}
	return score
}

// determineRiskAction determines the appropriate action based on risk score
func (e *Engine) determineRiskAction(score float64) (string, int) {
	action := string(ActionObserve)
	throttleRate := 0

	// Find the highest threshold that the score exceeds
	for _, threshold := range e.riskThresholds {
		if score >= threshold.Score {
			action = string(threshold.Action)
			if threshold.Action == ActionThrottle {
				throttleRate = threshold.ThrottleRate
			}
		}
	}

	// mode: audit is a dry run — the ladder may observe and warn but must
	// never act. Without this, accumulated flags escalate to 403s while
	// every individual rule is audit-only (feedback #2).
	if e.auditMode {
		switch action {
		case string(ActionThrottle), string(ActionBlock), string(ActionTerminate):
			slog.Info("risk ladder action suppressed (audit mode)",
				"computed_action", action, "risk_score", score)
			action = string(ActionWarn)
			throttleRate = 0
		}
	}

	return action, throttleRate
}

// calculateMaxSeverity returns the highest effective severity from violations.
// Uses EffectiveSeverity (source-weighted) when available, falls back to raw Severity.
func (e *Engine) calculateMaxSeverity(violations []Violation) Severity {
	maxSeverity := SeverityInfo

	for _, v := range violations {
		// Evidence-only violations contributed no risk; they must not make
		// the session look more severe than its contributing violations.
		if v.EvidenceOnly {
			continue
		}
		sev := v.EffectiveSeverity
		if sev == "" {
			sev = v.Severity // Fallback for violations without source attribution
		}
		if sev == SeverityCritical {
			return SeverityCritical
		}
		if sev == SeverityWarning && maxSeverity != SeverityCritical {
			maxSeverity = SeverityWarning
		}
	}

	return maxSeverity
}

// SetMetadataOnlySessions sets a pure session classifier at startup.
// Policy reloads retain the capture boundary independently of rule changes.
func (e *Engine) SetMetadataOnlySessions(match func(string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.metadataOnly = match
}

// CaptureRequest captures request/response content for a flagged session
func (e *Engine) CaptureRequest(sessionID string, req CapturedRequest) {
	// captureContent is read under the lock: ReloadConfig writes it.
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.captureContent || e.metadataOnly != nil && e.metadataOnly(sessionID) {
		return
	}

	flagged, exists := e.flaggedSessions[sessionID]
	if !exists {
		return // Only capture for flagged sessions
	}

	// Truncate content if too large
	if len(req.RequestBody) > e.maxCaptureSize {
		req.RequestBody = req.RequestBody[:e.maxCaptureSize] + "...[truncated]"
	}
	if len(req.ResponseBody) > e.maxCaptureSize {
		req.ResponseBody = req.ResponseBody[:e.maxCaptureSize] + "...[truncated]"
	}

	flagged.CapturedContent = append(flagged.CapturedContent, req)
}

// UpdateLastCaptureWithResponse updates the most recent captured request with response body
func (e *Engine) UpdateLastCaptureWithResponse(sessionID, responseBody string) {
	e.UpdateLastCaptureWithResponseAndStatus(sessionID, responseBody, 0)
}

// UpdateLastCaptureWithResponseAndStatus updates the most recent captured request with response body and status code
func (e *Engine) UpdateLastCaptureWithResponseAndStatus(sessionID, responseBody string, statusCode int) {
	// captureContent is read under the lock: ReloadConfig writes it.
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.captureContent || e.metadataOnly != nil && e.metadataOnly(sessionID) {
		return
	}

	flagged, exists := e.flaggedSessions[sessionID]
	if !exists || len(flagged.CapturedContent) == 0 {
		return
	}

	// Update the last captured request with response body and status code
	lastIdx := len(flagged.CapturedContent) - 1
	if len(responseBody) > e.maxCaptureSize {
		responseBody = responseBody[:e.maxCaptureSize] + "...[truncated]"
	}
	flagged.CapturedContent[lastIdx].ResponseBody = responseBody
	if statusCode != 0 {
		flagged.CapturedContent[lastIdx].StatusCode = statusCode
	}
}

// IsFlagged checks if a session is flagged
func (e *Engine) IsFlagged(sessionID string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	_, exists := e.flaggedSessions[sessionID]
	return exists
}

// GetFlaggedSession returns a deep copy of a flagged session by ID, or nil.
// The copy shares no slice, map or pointer with the engine, so the caller may
// read or change it while the engine keeps recording.
func (e *Engine) GetFlaggedSession(sessionID string) *FlaggedSession {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if flagged, exists := e.flaggedSessions[sessionID]; exists {
		return flagged.clone()
	}
	return nil
}

// ClaimSessionFindings snapshots the ending and claims its findings
// atomically. A concurrent completion can retain the risk without exporting
// the same event again. Newer findings belong to the resumed session.
func (e *Engine) ClaimSessionFindings(id string, start time.Time, resumes uint64) *FlaggedSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	fs := e.flaggedSessions[id]
	if fs == nil {
		return nil
	}
	snapshot := fs.clone()
	eligible := func(v Violation) bool {
		return !v.generation.newerThan(start, resumes) && v.ForSessionSave(start)
	}
	keep := snapshot.Violations[:0]
	for i, v := range snapshot.Violations {
		if eligible(v) {
			keep = append(keep, v)
			fs.Violations[i].reportedAtEnd = true
		}
	}
	clear(snapshot.Violations[len(keep):])
	snapshot.Violations = keep
	for rule, v := range fs.pendingSemantic {
		if eligible(v) {
			snapshot.Violations = append(snapshot.Violations, v)
			delete(fs.pendingSemantic, rule)
		}
	}
	return snapshot
}

// clone returns a deep copy of fs. The caller holds the engine's lock (read
// is enough). Every slice, map and pointer is copied: a shallow struct copy
// would share Violations, ViolationEvents and CapturedContent backing arrays
// and the ViolationCounts map with the engine, which recordViolations and the
// capture methods keep appending to and updating in place.
func (fs *FlaggedSession) clone() *FlaggedSession {
	c := *fs
	c.pendingSemantic = nil // private to the engine until claimed
	if fs.Violations != nil {
		c.Violations = make([]Violation, len(fs.Violations))
		copy(c.Violations, fs.Violations)
		for i := range c.Violations {
			c.Violations[i].Anomaly = c.Violations[i].Anomaly.clone()
			if sem := c.Violations[i].Semantic; sem != nil {
				semCopy := *sem
				c.Violations[i].Semantic = &semCopy
			}
			if ce := c.Violations[i].Correlation; ce != nil {
				ceCopy := *ce
				ceCopy.EventIDs = append([]string(nil), ce.EventIDs...)
				ceCopy.Categories = append([]string(nil), ce.Categories...)
				c.Violations[i].Correlation = &ceCopy
			}
		}
	}
	if fs.CapturedContent != nil {
		c.CapturedContent = make([]CapturedRequest, len(fs.CapturedContent))
		copy(c.CapturedContent, fs.CapturedContent)
	}
	if fs.ViolationEvents != nil {
		c.ViolationEvents = make([]ViolationEvent, len(fs.ViolationEvents))
		copy(c.ViolationEvents, fs.ViolationEvents)
	}
	if fs.ViolationCounts != nil {
		c.ViolationCounts = make(map[string]int, len(fs.ViolationCounts))
		for k, v := range fs.ViolationCounts {
			c.ViolationCounts[k] = v
		}
	}
	if fs.SemanticDecisions != nil {
		// SemanticDecision holds no pointers, so copying the slice is a deep copy.
		c.SemanticDecisions = make([]SemanticDecision, len(fs.SemanticDecisions))
		copy(c.SemanticDecisions, fs.SemanticDecisions)
	}
	return &c
}

// GetFlaggedSessions returns deep copies of all flagged sessions (see
// GetFlaggedSession).
func (e *Engine) GetFlaggedSessions() []*FlaggedSession {
	e.mu.RLock()
	defer e.mu.RUnlock()

	result := make([]*FlaggedSession, 0, len(e.flaggedSessions))
	for _, flagged := range e.flaggedSessions {
		result = append(result, flagged.clone())
	}
	return result
}

// GetFlaggedSessionsBySeverity returns deep copies of the flagged sessions
// at or above a minimum severity (see GetFlaggedSession).
func (e *Engine) GetFlaggedSessionsBySeverity(minSeverity Severity) []*FlaggedSession {
	e.mu.RLock()
	defer e.mu.RUnlock()

	result := make([]*FlaggedSession, 0)
	for _, flagged := range e.flaggedSessions {
		if e.severityMeetsMinimum(flagged.MaxSeverity, minSeverity) {
			result = append(result, flagged.clone())
		}
	}
	return result
}

// severityMeetsMinimum checks if a severity meets the minimum threshold
func (e *Engine) severityMeetsMinimum(actual, minimum Severity) bool {
	severityOrder := map[Severity]int{
		SeverityInfo:     0,
		SeverityWarning:  1,
		SeverityCritical: 2,
	}
	return severityOrder[actual] >= severityOrder[minimum]
}

// RemoveFlaggedSession removes a flagged session unconditionally, including
// one ReleaseFlaggedSession retained. The session-end path uses
// ReleaseFlaggedSession instead.
func (e *Engine) RemoveFlaggedSession(sessionID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.correlation != nil {
		e.correlation.Forget(sessionID)
	}
	// Tool batches still queued for this session instance are discarded.
	e.endToolSessionLocked(sessionID)
	delete(e.detectors, sessionID)
	e.removeFlaggedLocked(sessionID)
}

// removeFlaggedLocked drops flag and dedup state. The caller holds mu.
func (e *Engine) removeFlaggedLocked(sessionID string) {
	delete(e.flaggedSessions, sessionID)
	delete(e.seenSemanticEvents, sessionID)
	delete(e.seenMatchEvents, sessionID)
	delete(e.retained, sessionID)
}

// MaxRetainedFlaggedSessions caps how many ended sessions
// ReleaseFlaggedSession keeps for their block or terminate action. The
// engine has no cap on live flagged sessions; this bounds only what outlives
// its session. Past it the oldest retained entry is evicted (removed
// entirely), so that session ID no longer meets its old action.
const MaxRetainedFlaggedSessions = 4096

// ReleaseFlaggedSession is the session-end counterpart of recording: it lets
// the engine forget an ended session, with one retention rule.
//
// Retention rule: a session whose current ladder action is block or
// terminate keeps a slim entry (action, score, max severity, timestamps and
// content-free violations; see slimRetainedLocked, about 1.4 KB), so a client
// that reuses that session ID after the session ended still meets the same
// action. Call it only after the session's full record has been persisted:
// captured content and events are dropped here. Every other flagged entry
// (observe, warn/flag, throttle, or no ladder action) is removed, together
// with its semantic dedup set.
// Retained entries are bounded by MaxRetainedFlaggedSessions, oldest
// evicted first. A retained entry that is released again with a lower
// action is removed.
//
// It reports whether the entry was retained; false also covers a session
// that was never flagged.
func (e *Engine) ReleaseFlaggedSession(sessionID string) bool {
	return e.ReleaseSession(sessionID, time.Time{}, 0)
}

// ReleaseSession applies the same retention rule as ReleaseFlaggedSession.
// Detector state is disposable even for retained blocks and unflagged sessions.
// A delayed export must not discard a replacement session's detector.
func (e *Engine) ReleaseSession(sessionID string, start time.Time, resumes uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if det := e.detectors[sessionID]; det != nil {
		// A later request can claim this ID while a kill callback is exporting.
		// Leave all of that lifetime's policy state intact.
		if !start.IsZero() && det.newerThan(start, resumes) {
			return false
		}
		delete(e.detectors, sessionID)
	}
	flagged, ok := e.flaggedSessions[sessionID]
	if ok && !start.IsZero() && flagged.generation.newerThan(start, resumes) {
		return false
	}
	if e.correlation != nil {
		e.correlation.Forget(sessionID)
	}
	// Tool batches still queued for this session instance are discarded.
	e.endToolSessionLocked(sessionID)

	if !ok {
		delete(e.seenSemanticEvents, sessionID)
		delete(e.seenMatchEvents, sessionID)
		delete(e.retained, sessionID)
		return false
	}
	if flagged.CurrentAction != string(ActionBlock) && flagged.CurrentAction != string(ActionTerminate) {
		e.removeFlaggedLocked(sessionID)
		return false
	}
	// A resumed session may have added new findings to its retained entry.
	e.slimRetainedLocked(sessionID, flagged)
	if _, already := e.retained[sessionID]; already {
		return true
	}
	e.retainedSeq++
	e.retained[sessionID] = e.retainedSeq
	e.retainedOrder = append(e.retainedOrder, retainedRef{id: sessionID, seq: e.retainedSeq})
	for len(e.retained) > MaxRetainedFlaggedSessions {
		oldest := e.retainedOrder[0]
		e.retainedOrder = e.retainedOrder[1:]
		if seq, live := e.retained[oldest.id]; live && seq == oldest.seq {
			e.removeFlaggedLocked(oldest.id)
		}
	}
	// Compact stale IDs (released again or removed) so the order slice
	// stays proportional to the retained set.
	if len(e.retainedOrder) > 2*MaxRetainedFlaggedSessions {
		kept := make([]retainedRef, 0, len(e.retained))
		for _, ref := range e.retainedOrder {
			if seq, live := e.retained[ref.id]; live && seq == ref.seq {
				kept = append(kept, ref)
			}
		}
		e.retainedOrder = kept
	}
	return true
}

// slimRetainedLocked reduces a retained entry to what enforcement on a
// reused ID needs: action, throttle rate, score, max severity, timestamps,
// per-rule counts, and the violations with their content fields
// (MatchedText, SourceContent) and anomaly snapshots cleared. Captured content, the event list,
// the semantic decision list and the semantic dedup set are dropped. The
// session-end save has already persisted the full record, which SQLite
// keeps across ID reuse.
//
// Bound: roughly 1.4 KB per entry (measured) plus a few hundred bytes per distinct rule
// that fired, so MaxRetainedFlaggedSessions entries stay in the low MB. The
// violations slice is replaced rather than edited in place; views returned
// by GetFlaggedSession are deep copies (clone), so this is for clarity only.
// The caller holds mu.
func (e *Engine) slimRetainedLocked(sessionID string, flagged *FlaggedSession) {
	slim := make([]Violation, len(flagged.Violations))
	for i, v := range flagged.Violations {
		v.MatchedText = ""
		v.SourceContent = ""
		v.reportedAtEnd = true
		v.Anomaly = nil
		slim[i] = v
	}
	flagged.Violations = slim
	flagged.CapturedContent = nil
	flagged.ViolationEvents = nil
	flagged.SemanticDecisions = nil
	flagged.pendingSemantic = nil
	flagged.SemanticDecisionsDropped = 0
	delete(e.seenSemanticEvents, sessionID)
	delete(e.seenMatchEvents, sessionID)
}

// retainedRef is one entry of the retention FIFO. seq tells a current entry
// from a stale one for an ID that was removed and later retained again.
type retainedRef struct {
	id  string
	seq uint64
}

// RetainedFlaggedSessions reports how many ended sessions are currently
// retained by ReleaseFlaggedSession.
func (e *Engine) RetainedFlaggedSessions() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.retained)
}

// Stats returns policy engine statistics
func (e *Engine) Stats() map[string]interface{} {
	e.mu.RLock()
	defer e.mu.RUnlock()

	var critical, warning, info int
	var highRisk, throttled, blocked int
	var totalRiskScore float64

	for _, f := range e.flaggedSessions {
		switch f.MaxSeverity {
		case SeverityCritical:
			critical++
		case SeverityWarning:
			warning++
		case SeverityInfo:
			info++
		}

		// Risk ladder stats
		if f.RiskScore >= 30 {
			highRisk++
		}
		if f.CurrentAction == string(ActionThrottle) {
			throttled++
		}
		if f.CurrentAction == string(ActionBlock) {
			blocked++
		}
		totalRiskScore += f.RiskScore
	}

	avgRiskScore := 0.0
	if len(e.flaggedSessions) > 0 {
		avgRiskScore = totalRiskScore / float64(len(e.flaggedSessions))
	}

	stats := map[string]interface{}{
		"total_flagged":  len(e.flaggedSessions),
		"critical":       critical,
		"warning":        warning,
		"info":           info,
		"rules_count":    len(e.rules),
		"risk_ladder":    e.riskLadderEnabled,
		"high_risk":      highRisk,
		"throttled":      throttled,
		"blocked":        blocked,
		"avg_risk_score": avgRiskScore,
	}
	// D13: correlation counters, only when a correlator is installed.
	if e.correlation != nil {
		stats["correlation"] = CorrelationStats{
			Stats:            e.correlation.Stats(),
			EventsQueued:     e.correlationQueued.Load(),
			MatchesRecorded:  e.correlationRecorded.Load(),
			MatchesDuplicate: e.correlationDuplicates.Load(),
			MatchesDiscarded: e.correlationDiscarded.Load(),

			ToolBatchesQueued:    e.tools.batchesQueued.Load(),
			ToolBatchesDropped:   e.tools.batchesDropped.Load(),
			ToolCallsDropped:     e.tools.callsDropped.Load(),
			ToolBatchesDiscarded: e.tools.batchesDiscarded.Load(),
			ToolSessionsEvicted:  e.tools.sessionsEvicted.Load(),
			ToolBatchesRefused:   e.tools.batchesRefused.Load(),
			ToolBatchesAbandoned: e.tools.batchesAbandoned.Load(),
		}
	}
	return stats
}

// GetSessionRiskScore returns the risk score for a session
// GetFlaggedSessionRisk returns a flagged session's cached risk score and
// current action without copying the session. ok is false when the session
// is not flagged; unlike GetSessionRiskScore, nothing is filled in for it,
// so a caller can leave an unflagged session's fields empty exactly as a nil
// GetFlaggedSession would.
func (e *Engine) GetFlaggedSessionRisk(sessionID string) (riskScore float64, action string, ok bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	flagged, ok := e.flaggedSessions[sessionID]
	if !ok {
		return 0, "", false
	}
	return flagged.RiskScore, flagged.CurrentAction, true
}

func (e *Engine) GetSessionRiskScore(sessionID string) (float64, string, int) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if flagged, exists := e.flaggedSessions[sessionID]; exists {
		return flagged.RiskScore, flagged.CurrentAction, flagged.ThrottleRate
	}
	return 0, string(ActionObserve), 0
}

// RecordSemanticViolation records a semantic decision as a policy violation.
//
// This is the only path semantic signals use. It goes through the ordinary
// recordViolations machinery, so semantic findings get the same decay,
// source-role weighting, cumulative session risk and ladder treatment as
// every other violation. It deliberately does NOT use
// AddExternalRiskPoints: semantic detection maintains no risk score of its
// own, and a parallel score is exactly what the design forbids.
//
// Set v.EvidenceOnly to record an event that correlation can see but that
// contributes no risk; the engine then sets v.WouldContributePoints to the
// undecayed points it would have added, using the same weighting the score
// uses (any caller-supplied value is replaced). Contributing violations
// carry no WouldContributePoints.
//
// It is idempotent per v.Semantic.DecisionID: recording the same decision
// twice for a session yields one Violation and one ViolationEvent, and a
// refused duplicate leaves the session untouched. The FIRST recording wins:
// a later call with the same DecisionID but a different severity or
// EvidenceOnly value is dropped (logged at debug level), never upgraded.
// Callers must therefore send each verdict once, as its final value; a
// DecisionID identifies a final verdict, not a provisional one. The set of
// remembered DecisionIDs is capped per session (maxSeenDecisionIDsPerSession,
// oldest evicted).
//
// An evidence-only violation does NOT change RiskScore, CurrentAction,
// ThrottleRate or MaxSeverity. It DOES flag the session (IsFlagged becomes
// true), as every recorded violation does, so the session's content is
// captured and persisted as flagged. Both save paths (the session-end
// callback in cmd/elida and the proxy's flagged-session save) copy
// v.EvidenceOnly into storage.Violation.EvidenceOnly, so history marks
// evidence-only findings as such. They also persist the violation's EventID
// and Semantic metadata (storage.Violation.Semantic) and the session's
// SemanticDecisions and SemanticDecisionsDropped (the semantic_decisions
// column); WouldContributePoints is persisted on each decision record, not
// on the violation.
//
// Each recorded decision is also appended to FlaggedSession.SemanticDecisions
// (bounded; see MaxSemanticDecisionsPerSession), and the rule's display
// entry in Violations is the rule's most consequential decision so far (see
// mergeSemanticViolation), never a mix of two.
//
// MatchedText and SourceContent are cleared: a semantic violation records
// scores and identifiers, never request content.
func (e *Engine) RecordSemanticViolation(sessionID string, v Violation) {
	if v.RuleName == "" {
		return
	}
	if v.Timestamp.IsZero() {
		v.Timestamp = time.Now()
	}
	if v.EffectiveSeverity == "" {
		v.EffectiveSeverity = effectiveSeverity(v.Severity, v.SourceRole)
	}
	v.MatchedText = ""
	v.SourceContent = ""
	if v.Semantic != nil {
		sem := *v.Semantic // the stored violation must not alias the caller's struct
		v.Semantic = &sem
	}
	if v.EvidenceOnly {
		v.WouldContributePoints = eventWeight(v.Severity, v.SourceRole)
	} else {
		v.WouldContributePoints = 0
	}
	if v.Semantic != nil && v.Semantic.DecisionID != "" {
		// The ordinal is ignored for a semantic event: its ID is its decision.
		v.EventID = eventIDFor(sessionID, 0, v)
	}
	e.recordViolations(sessionID, []Violation{v})
}

// NormalizeInstructionSeverity maps an instruction rule's severity onto the
// three the risk ladder weighs: "critical" and "high" are SeverityCritical,
// "warning" and "medium" are SeverityWarning, anything else is SeverityInfo.
// Case-insensitive.
func NormalizeInstructionSeverity(s string) Severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical", "high":
		return SeverityCritical
	case "warning", "medium":
		return SeverityWarning
	default:
		return SeverityInfo
	}
}

// RecordInstructionViolation scores one instruction-integrity finding.
// It normalises v.Severity, clears MatchedText, MatchedPattern and
// SourceContent, forces EvidenceOnly false, stamps Timestamp and
// EffectiveSeverity when unset, and records it like any violation.
// An empty RuleName records nothing.
func (e *Engine) RecordInstructionViolation(sessionID string, v Violation) {
	if v.RuleName == "" {
		return
	}
	v.Severity = NormalizeInstructionSeverity(string(v.Severity))
	v.MatchedText = ""
	v.MatchedPattern = ""
	v.SourceContent = ""
	v.EvidenceOnly = false
	v.WouldContributePoints = 0
	if v.Timestamp.IsZero() {
		v.Timestamp = time.Now()
	}
	if v.EffectiveSeverity == "" {
		v.EffectiveSeverity = effectiveSeverity(v.Severity, v.SourceRole)
	}
	e.recordViolations(sessionID, []Violation{v})
}

// EvidenceEvents returns a copy of the session's evidence-only events,
// oldest first, or nil when there are none.
//
// Temporal correlation reads these: an evidence-only event contributes no
// risk by itself, but a repeated-category rule over several of them can.
func (e *Engine) EvidenceEvents(sessionID string) []ViolationEvent {
	e.mu.RLock()
	defer e.mu.RUnlock()

	fs := e.flaggedSessions[sessionID]
	if fs == nil {
		return nil
	}
	var out []ViolationEvent
	for _, ev := range fs.ViolationEvents {
		if ev.EvidenceOnly {
			out = append(out, ev)
		}
	}
	return out
}

// AddExternalRiskPoints adds points by ID. Session-end callers use AddSessionEndRiskPoints.
// Unlike policy violations, these are one-time additions (no decay, no violation events).
func (e *Engine) AddExternalRiskPoints(sessionID string, points int, source string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if points > 0 {
		e.addRiskPointsLocked(sessionID, points, source, sessionGeneration{})
	}
}

// AddSessionEndRiskPoints ignores delayed scores once a newer lifetime owns
// the ID. The current check runs under the policy lock and must only read
// local session state. A resume may have no detector or findings yet.
func (e *Engine) AddSessionEndRiskPoints(end SessionMetrics, points int, source string, current func() bool) {
	if points <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if current == nil || !current() {
		return
	}
	if det := e.detectors[end.SessionID]; det != nil && det.newerThan(end.StartTime, end.ResumeCount) {
		return
	}
	if fs := e.flaggedSessions[end.SessionID]; fs != nil && fs.generation.newerThan(end.StartTime, end.ResumeCount) {
		return
	}
	e.addRiskPointsLocked(end.SessionID, points, source, sessionGeneration{end.StartTime, end.ResumeCount})
}

func (e *Engine) addRiskPointsLocked(sessionID string, points int, source string, generation sessionGeneration) {
	flagged, exists := e.flaggedSessions[sessionID]
	if !exists {
		flagged = &FlaggedSession{
			SessionID:       sessionID,
			FirstFlagged:    time.Now(),
			ViolationCounts: make(map[string]int),
		}
		e.flaggedSessions[sessionID] = flagged
	}
	if !generation.startedAt.IsZero() {
		flagged.generation = generation
	}
	flagged.LastFlagged = time.Now()
	previous := flagged.RiskScore
	flagged.RiskScore += float64(points)
	if flagged.RiskScore > MaxRiskScore {
		flagged.RiskScore = MaxRiskScore
	}

	if e.riskLadderEnabled {
		flagged.CurrentAction, flagged.ThrottleRate = e.determineRiskAction(flagged.RiskScore)
	}

	e.notifyRiskChange(flagged, previous)
	slog.Info("external risk points added",
		"session_id", sessionID,
		"points", points,
		"source", source,
		"risk_score", flagged.RiskScore,
		"action", flagged.CurrentAction,
	)
}

// ShouldThrottle returns true if the session should be rate limited
func (e *Engine) ShouldThrottle(sessionID string) (bool, int) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if flagged, exists := e.flaggedSessions[sessionID]; exists {
		if flagged.CurrentAction == string(ActionThrottle) {
			return true, flagged.ThrottleRate
		}
	}
	return false, 0
}

// ShouldBlockByRisk returns true if the session should be blocked based on risk score
func (e *Engine) ShouldBlockByRisk(sessionID string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.blockedByRiskLocked(sessionID)
}

func (e *Engine) blockedByRiskLocked(sessionID string) bool {

	if flagged, exists := e.flaggedSessions[sessionID]; exists {
		return flagged.CurrentAction == string(ActionBlock) || flagged.CurrentAction == string(ActionTerminate)
	}
	return false
}

// ShouldTerminateByRisk returns true if the session should be terminated based on risk score
func (e *Engine) ShouldTerminateByRisk(sessionID string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if flagged, exists := e.flaggedSessions[sessionID]; exists {
		return flagged.CurrentAction == string(ActionTerminate)
	}
	return false
}

// IsRiskLadderEnabled returns true if risk ladder is enabled
func (e *Engine) IsRiskLadderEnabled() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.riskLadderEnabled
}

// compileToolRules compiles tool_blocked and tool_argument_pattern rules
func compileToolRules(rules []Rule) []CompiledToolRule {
	var result []CompiledToolRule
	for _, rule := range rules {
		if len(rule.Patterns) == 0 {
			continue
		}
		switch rule.Type {
		case RuleTypeToolBlocked:
			result = append(result, CompiledToolRule{
				Rule:         rule,
				GlobPatterns: rule.Patterns,
			})
		case RuleTypeToolArgumentPattern:
			compiled := CompiledToolRule{Rule: rule}
			for _, pattern := range rule.Patterns {
				re, err := regexp.Compile("(?i)" + pattern)
				if err != nil {
					slog.Error("invalid regex pattern in tool argument rule",
						"rule", rule.Name,
						"pattern", pattern,
						"error", err,
					)
					continue
				}
				compiled.CompiledPatterns = append(compiled.CompiledPatterns, re)
			}
			result = append(result, compiled)
		}
	}
	return result
}

// EvaluateToolCalls checks extracted tool calls against tool call policy
// rules. When a tool taxonomy is configured it also queues the calls for
// temporal correlation; that never affects the result.
func (e *Engine) EvaluateToolCalls(sessionID string, toolCalls []ToolCall) *ContentCheckResult {
	return e.evaluateToolCalls(sessionID, toolCalls, true)
}

// EvaluateToolCallsUncorrelated is EvaluateToolCalls without the temporal
// correlation step: tool rules are evaluated and their violations recorded
// exactly as EvaluateToolCalls does, but the calls are not queued on the
// tool lane. The detached async response scan uses it for a session that
// is no longer active, so a late batch keeps its tool-rule evidence (the
// caller persists a flagged session as before) without re-creating tool
// correlation state for an ended session.
func (e *Engine) EvaluateToolCallsUncorrelated(sessionID string, toolCalls []ToolCall) *ContentCheckResult {
	return e.evaluateToolCalls(sessionID, toolCalls, false)
}

func (e *Engine) evaluateToolCalls(sessionID string, toolCalls []ToolCall, correlate bool) *ContentCheckResult {
	if len(toolCalls) == 0 {
		return nil
	}

	// Snapshot rules, audit mode and the taxonomy under read lock
	e.mu.RLock()
	toolRules := e.compiledToolRules
	contentRules := e.compiledRules
	private := e.metadataOnly != nil && e.metadataOnly(sessionID)
	auditMode := e.auditMode
	taxonomy := e.taxonomy
	e.mu.RUnlock()

	// Temporal correlation sees categorized tool calls whether or not any
	// tool rule exists. The calls are only queued here: categorization and
	// Observe run on the tool lane, off the request path and outside every
	// lock (see toollane.go). On its own a categorized call records
	// nothing; only a completed correlation match is recorded, and never
	// as part of this result.
	if taxonomy != nil && correlate {
		e.enqueueToolCalls(sessionID, taxonomy, toolCalls)
	}

	if len(toolRules) == 0 {
		return nil
	}

	result := &ContentCheckResult{}

	// Decided once per call, not once per rule and call.
	redactArgs := make([]bool, len(toolCalls))
	for i, tc := range toolCalls {
		redactArgs[i] = private || tc.Arguments != "" && redactsArguments(toolRules, contentRules, tc.Arguments)
	}

	for _, cr := range toolRules {
		switch cr.Type {
		case RuleTypeToolBlocked:
			for _, tc := range toolCalls {
				for _, pattern := range cr.GlobPatterns {
					matched, err := filepath.Match(pattern, tc.Name)
					if err != nil {
						continue
					}
					if matched {
						name := tc.Name
						if private {
							name = RedactedMatch
						}
						violation := Violation{
							RuleName:       cr.Name,
							Description:    cr.Description,
							Severity:       cr.Severity,
							MatchedText:    name,
							MatchedPattern: pattern,
							Action:         cr.Action,
							Timestamp:      time.Now(),
						}
						result.Violations = append(result.Violations, violation)
						if !auditMode {
							switch cr.Action {
							case "block":
								result.ShouldBlock = true
							case "terminate":
								result.ShouldTerminate = true
								result.ShouldBlock = true
							}
						}
						logToolViolation(sessionID, cr, name, pattern, auditMode)
						e.recordViolations(sessionID, []Violation{violation})
						break // One match per tool per rule is enough
					}
				}
			}
		case RuleTypeToolArgumentPattern:
			for ti, tc := range toolCalls {
				if tc.Arguments == "" {
					continue
				}
				for i, re := range cr.CompiledPatterns {
					if match := re.FindString(tc.Arguments); match != "" {
						violation := Violation{
							RuleName:       cr.Name,
							Description:    cr.Description,
							Severity:       cr.Severity,
							MatchedText:    matchedText(cr.RedactMatch || redactArgs[ti], match),
							MatchedPattern: cr.Patterns[i],
							Action:         cr.Action,
							Timestamp:      time.Now(),
						}
						result.Violations = append(result.Violations, violation)
						if !auditMode {
							switch cr.Action {
							case "block":
								result.ShouldBlock = true
							case "terminate":
								result.ShouldTerminate = true
								result.ShouldBlock = true
							}
						}
						name := tc.Name
						if private {
							name = RedactedMatch
						}
						logToolViolation(sessionID, cr, name+"(args)", cr.Patterns[i], auditMode)
						e.recordViolations(sessionID, []Violation{violation})
						break // One match per tool per rule is enough
					}
				}
			}
		}
	}

	if len(result.Violations) > 0 {
		return result
	}
	return nil
}

// HasBlockingToolRules returns true if any tool call rules have block/terminate action
func (e *Engine) HasBlockingToolRules() bool {
	e.mu.RLock()
	toolRules := e.compiledToolRules
	e.mu.RUnlock()

	for _, cr := range toolRules {
		if cr.Action == "block" || cr.Action == "terminate" {
			return true
		}
	}
	return false
}

func logToolViolation(sessionID string, cr CompiledToolRule, matched, pattern string, auditMode bool) {
	actionMsg := cr.Action
	if auditMode {
		actionMsg = cr.Action + " (audit-only)"
	}
	slog.Warn("tool call policy violation detected",
		"session_id", sessionID,
		"rule", cr.Name,
		"severity", cr.Severity,
		"action", actionMsg,
		"matched", matched,
		"pattern", pattern,
		"audit_mode", auditMode,
	)
}

// StreamingScanner handles chunk-based content scanning with overlap for cross-boundary patterns
type StreamingScanner struct {
	engine       *Engine
	sessionID    string
	overlapBuf   []byte
	overlapSize  int
	totalScanned int64
	frequency    [256]int // Exact byte counts for full-stream entropy.
}

// NewStreamingScanner creates a scanner for chunked response scanning
func (e *Engine) NewStreamingScanner(sessionID string, overlapSize int) *StreamingScanner {
	if overlapSize <= 0 {
		overlapSize = 1024 // Default 1KB overlap
	}
	return &StreamingScanner{
		engine:      e,
		sessionID:   sessionID,
		overlapBuf:  make([]byte, 0, overlapSize),
		overlapSize: overlapSize,
	}
}

// ScanChunk scans a chunk of streaming content, using overlap buffer for cross-boundary patterns
// Returns violations if found. The caller should terminate the stream if ShouldBlock/ShouldTerminate.
func (s *StreamingScanner) ScanChunk(chunk []byte) *ContentCheckResult {
	if len(chunk) == 0 {
		return nil
	}

	// Combine overlap buffer with current chunk for scanning
	var scanContent []byte
	if len(s.overlapBuf) > 0 {
		scanContent = make([]byte, len(s.overlapBuf)+len(chunk))
		copy(scanContent, s.overlapBuf)
		copy(scanContent[len(s.overlapBuf):], chunk)
	} else {
		scanContent = chunk
	}

	// Scan the combined content
	result := s.engine.EvaluateResponseContent(s.sessionID, string(scanContent))

	// Update overlap buffer with end of current chunk
	if len(chunk) >= s.overlapSize {
		s.overlapBuf = make([]byte, s.overlapSize)
		copy(s.overlapBuf, chunk[len(chunk)-s.overlapSize:])
	} else {
		// Chunk smaller than overlap - append to existing overlap
		combined := append(s.overlapBuf, chunk...)
		if len(combined) > s.overlapSize {
			s.overlapBuf = combined[len(combined)-s.overlapSize:]
		} else {
			s.overlapBuf = combined
		}
	}

	for _, b := range chunk {
		s.frequency[b]++
	}

	s.totalScanned += int64(len(chunk))
	return result
}

// Finalize performs a final scan on any remaining overlap buffer and runs
// entropy evaluation on the full accumulated content.
func (s *StreamingScanner) Finalize() *ContentCheckResult {
	// Run entropy evaluation on the full accumulated content
	var entropyResult *ContentCheckResult
	if s.totalScanned > 0 {
		entropyResult = s.evaluateEntropy()
	}

	var overlapResult *ContentCheckResult
	if len(s.overlapBuf) > 0 {
		// Final scan of overlap buffer (in case pattern is at the very end)
		overlapResult = s.engine.EvaluateResponseContent(s.sessionID, string(s.overlapBuf))
	}

	return mergeContentResults(overlapResult, entropyResult)
}

// evaluateEntropy runs entropy rules against the full accumulated stream content
func (s *StreamingScanner) evaluateEntropy() *ContentCheckResult {
	s.engine.mu.RLock()
	rules := s.engine.rules
	auditMode := s.engine.auditMode
	s.engine.mu.RUnlock()

	var result *ContentCheckResult
	entropy := frequencyEntropy(&s.frequency, s.totalScanned)
	for _, rule := range rules {
		if rule.Type != RuleTypeContentEntropy {
			continue
		}
		if !ruleAppliesToTarget(rule.Target, RuleTargetResponse) {
			continue
		}
		if v := entropyViolation(entropy, s.totalScanned, rule, nil, false, 0); v != nil {
			if result == nil {
				result = &ContentCheckResult{}
			}
			result.Violations = append(result.Violations, *v)
			if !auditMode {
				switch rule.Action {
				case "block":
					result.ShouldBlock = true
				case "terminate":
					result.ShouldTerminate = true
					result.ShouldBlock = true
				}
			}
			s.engine.recordViolations(s.sessionID, []Violation{*v})
		}
	}
	return result
}

// mergeContentResults combines two ContentCheckResults
func mergeContentResults(a, b *ContentCheckResult) *ContentCheckResult {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	merged := &ContentCheckResult{
		Violations:      append(a.Violations, b.Violations...),
		ShouldBlock:     a.ShouldBlock || b.ShouldBlock,
		ShouldTerminate: a.ShouldTerminate || b.ShouldTerminate,
	}
	return merged
}

// TotalScanned returns total bytes scanned so far
func (s *StreamingScanner) TotalScanned() int64 {
	return s.totalScanned
}

// Reset clears the scanner state for reuse
func (s *StreamingScanner) Reset() {
	s.overlapBuf = s.overlapBuf[:0]
	s.frequency = [256]int{}
	s.totalScanned = 0
}

// effectiveSeverity computes a downgraded severity based on source role.
// A critical rule triggered by an assistant echo is less concerning than one from user input.
func effectiveSeverity(ruleSeverity Severity, sourceRole string) Severity {
	weight := SourceRoleWeights[sourceRole]
	if weight == 0 {
		weight = 1.0
	}

	baseWeight := SeverityWeights[ruleSeverity]
	effective := baseWeight * weight

	switch {
	case effective >= 5.0:
		return SeverityCritical
	case effective >= 1.5:
		return SeverityWarning
	default:
		return SeverityInfo
	}
}

// categoryFromRuleName derives an event category from the rule name for SIEM classification.
// Categories align with common SIEM taxonomy: prompt_injection, data_exfil, rate_limit, etc.
func categoryFromRuleName(name string) string {
	switch {
	case strings.HasPrefix(name, "prompt_injection"):
		return "prompt_injection"
	case strings.HasPrefix(name, "rate_limit") || strings.HasPrefix(name, "requests_per_minute"):
		return "rate_limit"
	case strings.Contains(name, "exfiltration") || strings.Contains(name, "extraction"):
		return "data_exfil"
	case strings.HasPrefix(name, "destructive") || strings.Contains(name, "privilege"):
		return "dangerous_command"
	case strings.Contains(name, "pii") || strings.Contains(name, "credential") || strings.Contains(name, "secret"):
		return "sensitive_data"
	case strings.HasPrefix(name, "high_request") || strings.HasPrefix(name, "very_high") ||
		strings.HasPrefix(name, "long_running") || strings.HasPrefix(name, "excessive"):
		return "resource_abuse"
	case strings.HasPrefix(name, "large_response") || strings.Contains(name, "bytes"):
		return "data_volume"
	case strings.Contains(name, "recursive") || strings.Contains(name, "dos"):
		return "denial_of_service"
	case strings.Contains(name, "model"):
		return "model_abuse"
	default:
		return "policy_violation"
	}
}

// frameworkRefFromDescription extracts a framework reference (e.g., "OWASP-LLM01") from the rule description.
// Preset rules embed the framework ID in the description prefix (e.g., "LLM01: Prompt injection...").
func frameworkRefFromDescription(desc string) string {
	// Match "LLM01", "LLM02", etc. — OWASP LLM Top 10
	if strings.HasPrefix(desc, "LLM") {
		if idx := strings.Index(desc, ":"); idx > 0 && idx <= 6 {
			return "OWASP-" + desc[:idx]
		}
	}
	// Match "FIREWALL:" prefix — WAF-style rate/volume rules
	if strings.HasPrefix(desc, "FIREWALL:") {
		return "ELIDA-FIREWALL"
	}
	return ""
}

// SetRiskObserver installs a synchronous observer under the engine lock.
// It must not perform I/O or call back into the engine.
func (e *Engine) SetRiskObserver(fn func(string, float64)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onRiskChange = fn
}

func (e *Engine) notifyRiskChange(s *FlaggedSession, previous float64) {
	if e.onRiskChange != nil && s.RiskScore != previous {
		e.onRiskChange(s.SessionID, s.RiskScore)
	}
}
