package telemetry

import (
	"encoding/json"
	"time"

	"elida/internal/framework"
	"elida/internal/policy"
)

// OCSF schema version
const ocsfVersion = "1.8.0"

// OCSF class UIDs — consolidated on Detection Finding (class 2004)
const (
	OCSFClassDetectionFinding = 2004
)

// OCSF category UIDs
const (
	OCSFCategoryFindings = 2
)

// OCSF activity IDs (required in 1.8)
const (
	OCSFActivityCreate = 1
)

// OCSF severity IDs
const (
	OCSFSeverityInfo     = 1
	OCSFSeverityWarning  = 3
	OCSFSeverityCritical = 5
)

// OCSFMetadata contains event metadata
type OCSFMetadata struct {
	Product OCSFProduct `json:"product"`
	Version string      `json:"version"`
}

// OCSFProduct identifies the source product
type OCSFProduct struct {
	Name       string `json:"name"`
	VendorName string `json:"vendor_name"`
	Version    string `json:"version"`
	UID        string `json:"uid,omitempty"`
}

// OCSFActor represents the actor in an event
type OCSFActor struct {
	Session OCSFSession `json:"session"`
}

// OCSFSession represents a session reference
type OCSFSession struct {
	UID string `json:"uid"`
}

// OCSFFinding contains finding details
type OCSFFinding struct {
	Title string   `json:"title"`
	Desc  string   `json:"desc"`
	Types []string `json:"types"`
	// Attacks are the finding's MITRE ATLAS techniques (OCSF Attack
	// objects), from the rule's mitre-atlas framework tags.
	Attacks []OCSFAttack `json:"attacks,omitempty"`
}

// OCSFAttack is the OCSF Attack object for one MITRE ATLAS technique.
type OCSFAttack struct {
	Technique    *OCSFTechnique `json:"technique,omitempty"`
	SubTechnique *OCSFTechnique `json:"sub_technique,omitempty"`
	Version      string         `json:"version,omitempty"` // the ATLAS data version
}

// OCSFTechnique is an OCSF technique or sub_technique object.
type OCSFTechnique struct {
	UID  string `json:"uid"`
	Name string `json:"name"`
}

// ocsfAttacks turns a violation's mitre-atlas tags into OCSF Attack
// objects, in tag order. A sub-technique carries its parent as the
// technique. Other tags, and any tag the catalog does not know (config
// validation refuses those at load), are skipped.
func ocsfAttacks(tags []string) []OCSFAttack {
	var out []OCSFAttack
	for _, s := range tags {
		tag, err := framework.Parse(s)
		if err != nil || !tag.ATLAS() {
			continue
		}
		a := OCSFAttack{Version: framework.ATLASVersion}
		if parent, ok := tag.ParentTechnique(); ok {
			a.Technique = &OCSFTechnique{UID: parent.ID, Name: parent.Title}
			a.SubTechnique = &OCSFTechnique{UID: tag.ID, Name: tag.Title}
		} else {
			a.Technique = &OCSFTechnique{UID: tag.ID, Name: tag.Title}
		}
		out = append(out, a)
	}
	return out
}

// OCSFAnalytic describes the detection analytic
type OCSFAnalytic struct {
	Name string `json:"name"`
	Type string `json:"type"`
	UID  string `json:"uid,omitempty"`
}

// OCSFAIModel represents the ai_model object from the ai_operation profile
type OCSFAIModel struct {
	AIProvider string `json:"ai_provider"`
	Name       string `json:"name"`
	UID        string `json:"uid,omitempty"`
	Version    string `json:"version,omitempty"`
}

// OCSFMessageContext represents the message_context object from the ai_operation profile
type OCSFMessageContext struct {
	AIRoleID         int    `json:"ai_role_id,omitempty"`
	PromptTokens     int64  `json:"prompt_tokens,omitempty"`
	CompletionTokens int64  `json:"completion_tokens,omitempty"`
	TotalTokens      int64  `json:"total_tokens,omitempty"`
	UID              string `json:"uid,omitempty"`
	Name             string `json:"name,omitempty"`
}

// OCSFUnmapped holds ELIDA-specific fields not in OCSF schema
type OCSFUnmapped struct {
	Anomaly *policy.AnomalyEvidence `json:"elida.anomaly,omitempty"`

	Backend       string   `json:"elida.backend,omitempty"`
	Action        string   `json:"elida.action,omitempty"`
	MatchedText   string   `json:"elida.matched_text,omitempty"`
	SourceRole    string   `json:"elida.source_role,omitempty"`
	Model         string   `json:"elida.model,omitempty"`
	CompoundScore float64  `json:"elida.compound_score,omitempty"`
	RateScore     float64  `json:"elida.rate_score,omitempty"`
	EntropyScore  float64  `json:"elida.entropy_score,omitempty"`
	SDRRootHash   string   `json:"elida.sdr_root_hash,omitempty"`
	Frameworks    []string `json:"elida.frameworks,omitempty"`
	SDREventHash  string   `json:"elida.sdr_event_hash,omitempty"`
	SDREventIndex *int     `json:"elida.sdr_event_index,omitempty"`
	SDRProof      any      `json:"elida.sdr_proof,omitempty"`
	// EvidenceOnly marks a finding recorded as evidence for correlation
	// that contributed no risk. Such a finding is exported at severity_id
	// Informational whatever its rule severity.
	EvidenceOnly bool `json:"elida.evidence_only,omitempty"`
	// EventID identifies an anomaly, semantic decision or correlation match.
	EventID  string        `json:"elida.event_id,omitempty"`
	Semantic *OCSFSemantic `json:"elida.semantic,omitempty"`
	// Correlation is set for correlation-match findings only.
	Correlation *OCSFCorrelation `json:"elida.correlation,omitempty"`
	// ToolChain is set for tool-chain anomaly findings only.
	ToolChain *OCSFToolChain `json:"elida.tool_chain,omitempty"`
}

// OCSFSemantic is semantic decision metadata in a Detection Finding's
// unmapped block: scores, identifiers and offsets, never content.
type OCSFSemantic struct {
	Signal           string  `json:"signal"`
	Probability      float64 `json:"probability"`
	AuxProbability   float64 `json:"aux_probability"`
	Vetoed           bool    `json:"vetoed"`
	Model            string  `json:"model"`
	ModelVersion     string  `json:"model_version"`
	ModelChecksum    string  `json:"model_checksum"`
	ThresholdSet     string  `json:"threshold_set"`
	DecisionID       string  `json:"decision_id"`
	Transform        string  `json:"transform"`
	TransformDepth   int     `json:"transform_depth"`
	WindowStartByte  int     `json:"window_start_byte"`
	WindowEndByte    int     `json:"window_end_byte"`
	CoverageComplete bool    `json:"coverage_complete"`
	ExecutionMode    string  `json:"execution_mode"`
	ProtectionScope  string  `json:"protection_scope"`
}

// ocsfSemantic converts m for the unmapped block, passing every string
// through the safeToken redaction guard.
func ocsfSemantic(m SemanticMetadata) *OCSFSemantic {
	return &OCSFSemantic{
		Signal: safeToken(m.Signal), Probability: m.Probability, AuxProbability: m.AuxProbability,
		Vetoed: m.Vetoed, Model: safeToken(m.Model), ModelVersion: safeToken(m.ModelVersion),
		ModelChecksum: safeToken(m.ModelChecksum), ThresholdSet: safeToken(m.ThresholdSet),
		DecisionID: safeToken(m.DecisionID), Transform: safeToken(m.Transform),
		TransformDepth: m.TransformDepth, WindowStartByte: m.WindowStartByte, WindowEndByte: m.WindowEndByte,
		CoverageComplete: m.CoverageComplete, ExecutionMode: safeToken(m.ExecutionMode),
		ProtectionScope: safeToken(m.ProtectionScope),
	}
}

// OCSFCorrelation is correlation match evidence in a Detection Finding's
// unmapped block. Field order and names are the correlation allowlist.
type OCSFCorrelation struct {
	MatchID    string   `json:"match_id"`
	Rule       string   `json:"rule"`
	Shape      string   `json:"shape"`
	Mode       string   `json:"mode"`
	EventCount int      `json:"event_count"`
	Categories []string `json:"categories"`
	FirstEvent string   `json:"first_event"`
	LastEvent  string   `json:"last_event"`
	EventIDs   []string `json:"event_ids"`
}

// ocsfCorrelation converts m for the unmapped block, applying safeToken,
// safeTime and the export caps.
func ocsfCorrelation(m CorrelationMetadata) *OCSFCorrelation {
	return &OCSFCorrelation{
		MatchID: safeToken(m.MatchID), Rule: safeToken(m.Rule), Shape: safeToken(m.Shape), Mode: safeToken(m.Mode),
		EventCount: m.EventCount,
		Categories: distinctTokens(m.Categories, MaxExportedCorrelationCategories),
		FirstEvent: safeTime(m.FirstEvent), LastEvent: safeTime(m.LastEvent),
		EventIDs: safeTokens(m.EventIDs, MaxExportedCorrelationEventIDs),
	}
}

// OCSFToolChain is the tool-chain member's evidence in a Detection Finding's
// unmapped block: the transition perplexity, its calibrated percentile and
// the artifact class the chain came from. Numbers and one short token only —
// never a tool name, an argument or any request content.
type OCSFToolChain struct {
	Perplexity float64 `json:"perplexity"`
	Percentile float64 `json:"percentile"`
	ClassUsed  string  `json:"class_used"`
}

// OCSFDetectionFinding represents OCSF class 2004 — Detection Finding
// with ai_operation profile overlay fields
type OCSFDetectionFinding struct {
	ClassUID    int          `json:"class_uid"`
	CategoryUID int          `json:"category_uid"`
	TypeUID     int          `json:"type_uid"`
	ActivityID  int          `json:"activity_id"`
	SeverityID  int          `json:"severity_id"`
	Time        int64        `json:"time"`
	Message     string       `json:"message"`
	Metadata    OCSFMetadata `json:"metadata"`
	FindingInfo OCSFFinding  `json:"finding_info"`
	Analytic    OCSFAnalytic `json:"analytic"`
	Actor       OCSFActor    `json:"actor"`

	// ai_operation profile overlay
	AIModel        *OCSFAIModel        `json:"ai_model,omitempty"`
	MessageContext *OCSFMessageContext `json:"message_context,omitempty"`

	Unmapped OCSFUnmapped `json:"unmapped,omitempty"`
}

// MapSeverityToOCSF maps ELIDA severity strings to OCSF severity IDs
func MapSeverityToOCSF(severity string) int {
	switch severity {
	case "critical":
		return OCSFSeverityCritical
	case "warning":
		return OCSFSeverityWarning
	default:
		return OCSFSeverityInfo
	}
}

func newMetadata() OCSFMetadata {
	return OCSFMetadata{
		Product: OCSFProduct{
			Name:       "ELIDA",
			VendorName: "ELIDA",
			Version:    "0.4.3",
			UID:        "elida",
		},
		Version: ocsfVersion,
	}
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}

// BuildPolicyDetection builds a Detection Finding (class 2004) for session-end policy violations.
// Replaces the former BuildSecurityFinding (class 2001, deprecated in OCSF 1.8).
func BuildPolicyDetection(sessionID string, v Violation, record SessionRecord) OCSFDetectionFinding {
	// Evidence-only violations are exported as informational: they
	// contributed no risk and must not read as a finding in a SIEM.
	severityID := MapSeverityToOCSF(v.exportedSeverity())
	message := "Policy violation: " + v.RuleName
	if v.EvidenceOnly {
		message = "Policy evidence (no risk contributed): " + v.RuleName
	}

	eventCategory := v.EventCategory
	if eventCategory == "" {
		eventCategory = "policy_violation"
	}

	finding := OCSFDetectionFinding{
		ClassUID:    OCSFClassDetectionFinding,
		CategoryUID: OCSFCategoryFindings,
		TypeUID:     200401, // Detection Finding: Create
		ActivityID:  OCSFActivityCreate,
		SeverityID:  severityID,
		Time:        nowMillis(),
		Message:     message,
		Metadata:    newMetadata(),
		FindingInfo: OCSFFinding{
			Title:   v.RuleName,
			Desc:    v.Description,
			Types:   []string{eventCategory},
			Attacks: ocsfAttacks(v.Frameworks),
		},
		Analytic: OCSFAnalytic{
			Name: v.RuleName,
			Type: "Rule",
			UID:  v.FrameworkRef,
		},
		Actor: OCSFActor{
			Session: OCSFSession{UID: sessionID},
		},
		Unmapped: OCSFUnmapped{
			Anomaly:      v.Anomaly,
			Backend:      record.Backend,
			Action:       v.Action,
			MatchedText:  v.MatchedText,
			SourceRole:   v.SourceRole,
			Model:        record.Model,
			SDRRootHash:  record.SDRRootHash,
			EvidenceOnly: v.EvidenceOnly,
			Frameworks:   v.Frameworks,
		},
	}
	if v.Anomaly != nil || v.Semantic != nil || v.Correlation != nil {
		finding.Unmapped.EventID = safeToken(v.EventID)
	}
	if v.Semantic != nil {
		finding.Unmapped.Semantic = ocsfSemantic(*v.Semantic)
	}
	if v.Correlation != nil {
		finding.Unmapped.Correlation = ocsfCorrelation(*v.Correlation)
	}

	// Populate ai_model from record
	if record.Backend != "" {
		finding.AIModel = &OCSFAIModel{
			AIProvider: record.Backend,
			Name:       record.Model,
		}
	}

	// Populate message_context with token counts at session end
	if record.TokensIn > 0 || record.TokensOut > 0 {
		finding.MessageContext = &OCSFMessageContext{
			PromptTokens:     record.TokensIn,
			CompletionTokens: record.TokensOut,
			TotalTokens:      record.TokensIn + record.TokensOut,
			UID:              sessionID,
		}
	}

	return finding
}

// BuildBlockDetection builds a Detection Finding (class 2004) for real-time block events.
// Replaces the former BuildPolicyViolation (class 6003, removed in OCSF 1.8).
func BuildBlockDetection(sessionID, ruleName, matchedText, backend, model string, frameworks []string) OCSFDetectionFinding {
	finding := OCSFDetectionFinding{
		ClassUID:    OCSFClassDetectionFinding,
		CategoryUID: OCSFCategoryFindings,
		TypeUID:     200401, // Detection Finding: Create
		ActivityID:  OCSFActivityCreate,
		SeverityID:  OCSFSeverityCritical,
		Time:        nowMillis(),
		Message:     "Request blocked: " + ruleName,
		Metadata:    newMetadata(),
		FindingInfo: OCSFFinding{
			Title:   ruleName,
			Desc:    "Real-time block",
			Types:   []string{"policy_violation"},
			Attacks: ocsfAttacks(frameworks),
		},
		Analytic: OCSFAnalytic{
			Name: ruleName,
			Type: "Rule",
		},
		Actor: OCSFActor{
			Session: OCSFSession{UID: sessionID},
		},
		Unmapped: OCSFUnmapped{
			Backend:     backend,
			Action:      "block",
			MatchedText: matchedText,
			Frameworks:  frameworks,
			Model:       model,
		},
	}

	if backend != "" {
		finding.AIModel = &OCSFAIModel{
			AIProvider: backend,
			Name:       model,
		}
	}

	return finding
}

// BuildAnomalyDetection builds a Detection Finding (class 2004) for M3-lite anomaly scores.
// The score parameter is a Mahalanobis distance (typically 0-10+).
// Severity mapping: >=5.0 critical, >=4.1 warning, <4.1 info.
func BuildAnomalyDetection(sessionID string, score float64, bucket, class string) OCSFDetectionFinding {
	severityID := OCSFSeverityInfo
	if score >= 5.0 {
		severityID = OCSFSeverityCritical
	} else if score >= 4.1 {
		severityID = OCSFSeverityWarning
	}

	return OCSFDetectionFinding{
		ClassUID:    OCSFClassDetectionFinding,
		CategoryUID: OCSFCategoryFindings,
		TypeUID:     200401, // Detection Finding: Create
		ActivityID:  OCSFActivityCreate,
		SeverityID:  severityID,
		Time:        nowMillis(),
		Message:     "Behavioral anomaly: " + class,
		Metadata:    newMetadata(),
		FindingInfo: OCSFFinding{
			Title: class,
			Desc:  bucket,
			Types: []string{"behavioral_anomaly"},
		},
		Analytic: OCSFAnalytic{
			Name: "M3-lite",
			Type: "ML/AI",
		},
		Actor: OCSFActor{
			Session: OCSFSession{UID: sessionID},
		},
	}
}

// BuildToolChainAnomalyDetection builds a Detection Finding (class 2004) for
// the tool-chain member's Markov transition anomaly. It is the M3-lite
// finding's twin — same envelope, same behavioral_anomaly type, a different
// analytic — so a SIEM rule written for one matches both.
//
// percentile is the calibrated 0..1 rank of perplexity; severity follows it:
// >=0.95 critical, >=0.75 warning, else informational. class (the session
// class) and classUsed (the artifact chain the member scored against) are
// operator-controlled, but both pass through safeToken anyway: only numbers
// and identifier-shaped tokens reach a nozzle.
func BuildToolChainAnomalyDetection(sessionID string, percentile, perplexity float64, classUsed, class string) OCSFDetectionFinding {
	severityID := OCSFSeverityInfo
	if percentile >= 0.95 {
		severityID = OCSFSeverityCritical
	} else if percentile >= 0.75 {
		severityID = OCSFSeverityWarning
	}

	cls := safeToken(class)
	return OCSFDetectionFinding{
		ClassUID:    OCSFClassDetectionFinding,
		CategoryUID: OCSFCategoryFindings,
		TypeUID:     200401, // Detection Finding: Create
		ActivityID:  OCSFActivityCreate,
		SeverityID:  severityID,
		Time:        nowMillis(),
		Message:     "Behavioral anomaly: tool-chain transitions",
		Metadata:    newMetadata(),
		FindingInfo: OCSFFinding{
			Title: cls,
			Desc:  "Improbable tool-call sequence for the session class",
			Types: []string{"behavioral_anomaly"},
		},
		Analytic: OCSFAnalytic{
			Name: "tool-chain Markov",
			Type: "ML/AI",
		},
		Actor: OCSFActor{
			Session: OCSFSession{UID: sessionID},
		},
		Unmapped: OCSFUnmapped{
			ToolChain: &OCSFToolChain{
				Perplexity: perplexity,
				Percentile: percentile,
				ClassUsed:  safeToken(classUsed),
			},
		},
	}
}

// BuildAnomalyAlert uses the decision snapshot even when the detector
// has already advanced or been released. Preserve the existing compound
// score fields for consumers of the real-time feed.
func BuildAnomalyAlert(sessionID string, v policy.Violation) OCSFDetectionFinding {
	// Direct callers can bypass policy recording. Omit unencodable measurements
	// here so a single NaN or infinity cannot prevent JSON export of the alert.
	a := v.Anomaly
	if a != nil && !a.Finite() {
		a = nil
	}
	var finding OCSFDetectionFinding
	if v.EventCategory == "compound_anomaly" && a != nil {
		finding = BuildCompoundAnomalyDetection(sessionID, a.Score, a.RateScore, a.EntropyScore, v.RuleName)
	} else {
		finding = BuildPolicyDetection(sessionID, Violation{
			RuleName: v.RuleName, Severity: string(v.Severity), Description: v.Description,
			EventCategory: v.EventCategory, FrameworkRef: v.FrameworkRef,
		}, SessionRecord{})
		finding.Analytic = OCSFAnalytic{Name: v.FrameworkRef, Type: "Statistical"}
	}
	finding.Time = v.Timestamp.UnixMilli()
	finding.Unmapped.EventID = safeToken(v.EventID)
	finding.Unmapped.Action = v.Action
	finding.Unmapped.Anomaly = a
	return finding
}

// BuildCompoundAnomalyDetection builds a Detection Finding (class 2004) for compound
// anomaly detections (adaptive CUSUM + Shannon entropy). Emitted in real-time when the
// compound detector fires, not just at session end.
func BuildCompoundAnomalyDetection(sessionID string, compoundScore, rateScore, entropyScore float64, ruleName string) OCSFDetectionFinding {
	severityID := OCSFSeverityInfo
	if compoundScore >= 0.5 {
		severityID = OCSFSeverityCritical
	} else if compoundScore >= 0.15 {
		severityID = OCSFSeverityWarning
	}

	return OCSFDetectionFinding{
		ClassUID:    OCSFClassDetectionFinding,
		CategoryUID: OCSFCategoryFindings,
		TypeUID:     200401, // Detection Finding: Create
		ActivityID:  OCSFActivityCreate,
		SeverityID:  severityID,
		Time:        nowMillis(),
		Message:     "Compound anomaly: sustained high-rate + high-entropy burst",
		Metadata:    newMetadata(),
		FindingInfo: OCSFFinding{
			Title: ruleName,
			Desc:  "Adaptive CUSUM rate anomaly combined with elevated Shannon entropy",
			Types: []string{"compound_anomaly"},
		},
		Analytic: OCSFAnalytic{
			Name: "M3-CUSUM",
			Type: "Statistical",
		},
		Actor: OCSFActor{
			Session: OCSFSession{UID: sessionID},
		},
		Unmapped: OCSFUnmapped{
			Action:        "flag",
			CompoundScore: compoundScore,
			RateScore:     rateScore,
			EntropyScore:  entropyScore,
		},
	}
}

// MarshalOCSFEvent serializes any OCSF event to JSON
func MarshalOCSFEvent(event any) ([]byte, error) {
	return json.Marshal(event)
}
