package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"elida/internal/policy"
	"elida/internal/session"
)

// Caps on history carried from earlier sessions that shared a session ID.
// They bound only the carried part: a record's own entries are always
// written in full, and carried entries fill what is left up to the cap.
const (
	// MaxCarriedViolations matches the policy engine's per-session cap on
	// remembered semantic decisions (maxSeenDecisionIDsPerSession, 1024).
	MaxCarriedViolations = 1024
	// MaxCarriedCaptures matches the default storage.max_captured_per_session
	// (100), the per-session cap the capture buffer applies.
	MaxCarriedCaptures = 100
	// MaxCarriedShadow is session.MaxSemanticShadow, the per-session cap on
	// shadow decisions.
	MaxCarriedShadow = session.MaxSemanticShadow
	// MaxCarriedSemanticDecisions matches the policy engine's per-session
	// bound on semantic decision records (policy.MaxSemanticDecisionsPerSession,
	// 256).
	MaxCarriedSemanticDecisions = policy.MaxSemanticDecisionsPerSession
	// MaxCarriedCorrelationShadow is session.MaxCorrelationShadow, the
	// per-session cap on shadow correlation matches.
	MaxCarriedCorrelationShadow = session.MaxCorrelationShadow
)

// priorHistory is what a session row carries from earlier sessions with the
// same ID. It is stored in the prior_history column so that a later save of
// the same session (same start_time) still knows which entries came before
// it.
type priorHistory struct {
	Violations        []Violation         `json:"violations,omitempty"`
	CapturedContent   []CapturedRequest   `json:"captured_content,omitempty"`
	SemanticShadow    []SemanticShadow    `json:"semantic_shadow,omitempty"`
	CorrelationShadow []CorrelationShadow `json:"correlation_shadow,omitempty"`
	// SemanticDecisions are the carried per-decision records (oldest first);
	// SemanticDecisionsDropped counts the records the earlier sessions lost
	// to their bounds, including carried records cut by
	// MaxCarriedSemanticDecisions.
	SemanticDecisions        []SemanticDecision `json:"semantic_decisions,omitempty"`
	SemanticDecisionsDropped int                `json:"semantic_decisions_dropped,omitempty"`
}

// loadPriorHistory returns the history the session being saved must carry.
// A decode error must abort the write. Treating unreadable evidence as
// empty would let the replacement row erase it on the next save.
// The boolean is true when a delayed ending must update only evidence.
//   - No stored row: none.
//   - A stored row from the same session (equal start_time): the prior
//     history that row already carried.
//   - A stored row from an earlier session: everything that row holds,
//     which already includes its own prior history.
func loadPriorHistory(tx *sql.Tx, record *SessionRecord) (priorHistory, bool, error) {
	id, start := record.ID, record.StartTime
	var storedStart time.Time
	var storedEnd sql.NullTime
	var state sql.NullString
	var captured, violations, shadow, decisions, cshadow, prior, resumed sql.NullString
	err := tx.QueryRow(`SELECT start_time, end_time, state, captured_content, violations, semantic_shadow, semantic_decisions, correlation_shadow, prior_history,
		CASE WHEN json_valid(metadata) THEN json_extract(metadata, '$.resumed') END FROM sessions WHERE id = ?`, id).
		Scan(&storedStart, &storedEnd, &state, &captured, &violations, &shadow, &decisions, &cshadow, &prior, &resumed)
	if err == sql.ErrNoRows {
		return priorHistory{}, false, nil
	}
	if err != nil {
		return priorHistory{}, false, fmt.Errorf("read stored session: %w", err)
	}
	var p priorHistory
	same := storedStart.Equal(start)
	if same && prior.Valid && prior.String != "" {
		if err := json.Unmarshal([]byte(prior.String), &p); err != nil {
			return p, false, fmt.Errorf("read prior history: %w", err)
		}
	}
	if same && resumed.String != "true" && record.Metadata["resumed"] != "true" {
		return p, false, nil
	}

	var saved SessionRecord
	var sd semanticDecisionsColumn
	for _, field := range []struct {
		name string
		raw  sql.NullString
		dst  any
	}{
		{"violations", violations, &saved.Violations},
		{"captured_content", captured, &saved.CapturedContent},
		{"semantic_shadow", shadow, &saved.SemanticShadow},
		{"semantic_decisions", decisions, &sd},
		{"correlation_shadow", cshadow, &saved.CorrelationShadow},
	} {
		if field.raw.Valid && field.raw.String != "" {
			if err := json.Unmarshal([]byte(field.raw.String), field.dst); err != nil {
				return p, false, fmt.Errorf("read stored %s: %w", field.name, err)
			}
		}
	}
	saved.SemanticDecisions, saved.SemanticDecisionsDropped = sd.Decisions, sd.Dropped
	if !same {
		// A reused ID starts with no evaluator verdicts. This rolls back
		// with the session write if saving fails.
		if _, err := tx.Exec("DELETE FROM session_outcomes WHERE session_id=?", id); err != nil {
			return p, false, fmt.Errorf("reset session outcomes: %w", err)
		}
		return historyOf(saved), false, nil
	}

	// mergeHistory puts older instances first, except in newest-first
	// shadow lists. Set them aside so a resume cannot replace their
	// findings or count their dropped decisions a second time.
	saved.Violations = keepTail(saved.Violations, len(saved.Violations)-len(p.Violations))
	saved.CapturedContent = keepTail(saved.CapturedContent, len(saved.CapturedContent)-len(p.CapturedContent))
	saved.SemanticShadow = keepHead(saved.SemanticShadow, len(saved.SemanticShadow)-len(p.SemanticShadow))
	saved.CorrelationShadow = keepHead(saved.CorrelationShadow, len(saved.CorrelationShadow)-len(p.CorrelationShadow))
	saved.SemanticDecisions = keepTail(saved.SemanticDecisions, len(saved.SemanticDecisions)-len(p.SemanticDecisions))
	saved.SemanticDecisionsDropped -= p.SemanticDecisionsDropped

	// A delayed kill can own evidence even after the resumed session
	// completed. Merge in lifecycle order regardless of SQLite write order.
	late := resumed.String == "true" && record.State == "killed" &&
		(state.String == "completed" || state.String == "timeout" || storedEnd.Time.After(record.EndTime))
	if late {
		saved.ID = id
		*record = mergeResumedHistory(saved, *record)
	} else {
		if record.Metadata["resumed"] != "true" {
			record.Metadata = maps.Clone(record.Metadata)
			if record.Metadata == nil {
				record.Metadata = make(map[string]string)
			}
			record.Metadata["resumed"] = "true"
		}
		*record = mergeResumedHistory(*record, saved)
	}
	return p, late, nil
}

func historyOf(r SessionRecord) priorHistory {
	return priorHistory{
		Violations: r.Violations, CapturedContent: r.CapturedContent,
		SemanticShadow: r.SemanticShadow, CorrelationShadow: r.CorrelationShadow,
		SemanticDecisions: r.SemanticDecisions, SemanticDecisionsDropped: r.SemanticDecisionsDropped,
	}
}

// mergeResumedHistory keeps distinct findings from both endings but only
// the latest anomaly snapshot per rule. Neither input may be mutated:
// the original ending still supplies its own audit events and telemetry.
func mergeResumedHistory(later, earlier SessionRecord) SessionRecord {
	later.Violations = slices.Clone(later.Violations)
	rules := make(map[string]int, len(later.Violations))
	for i, v := range later.Violations {
		rules[v.RuleName] = i
	}
	history := historyOf(earlier)
	history.Violations = nil
	for _, v := range earlier.Violations {
		if i, ok := rules[v.RuleName]; ok && v.Anomaly != nil {
			current := later.Violations[i]
			if current.Timestamp.Before(v.Timestamp) || (current.EventID == v.EventID && current.Anomaly == nil) {
				later.Violations[i] = v
			}
			continue
		}
		history.Violations = append(history.Violations, v)
	}
	// A later policy snapshot may only have a partial copy of a request
	// that the earlier ending drained from the full capture buffer.
	if len(later.CapturedContent) > 0 && len(earlier.CapturedContent) > 0 {
		later.CapturedContent = slices.Clone(later.CapturedContent)
		byRequest := make(map[string]CapturedRequest, len(earlier.CapturedContent))
		for _, c := range earlier.CapturedContent {
			byRequest[captureKey(c)] = c
		}
		for i := range later.CapturedContent {
			c := &later.CapturedContent[i]
			if old, ok := byRequest[captureKey(*c)]; ok {
				c.RequestBody = completeBody(c.RequestBody, old.RequestBody)
				c.ResponseBody = completeBody(c.ResponseBody, old.ResponseBody)
				if c.StatusCode == 0 {
					c.StatusCode = old.StatusCode
				}
			}
		}
	}
	// Overlapping snapshots can report the same cumulative drops.
	dropped := later.SemanticDecisionsDropped
	later.SemanticDecisionsDropped = 0
	merged, _ := mergeHistory(later, history)
	merged.SemanticDecisionsDropped = max(dropped, merged.SemanticDecisionsDropped)
	return merged
}

// completeBody preserves the newer redaction if the two copies differ.
func completeBody(current, previous string) string {
	if current == "" || sameBody(current, previous) {
		return fuller(current, previous)
	}
	return current
}

// violationKey identifies a violation occurrence: its EventID when present,
// otherwise the fields that describe it (older rows carry no EventID).
func violationKey(v Violation) string {
	if v.EventID != "" {
		return "id\x00" + v.EventID
	}
	return fmt.Sprintf("v\x00%s\x00%s\x00%s\x00%s\x00%t\x00%s",
		v.RuleName, v.EventCategory, v.Severity, v.SourceRole, v.EvidenceOnly, v.Description)
}

func captureKey(c CapturedRequest) string {
	return fmt.Sprintf("%d\x00%s\x00%s", c.Timestamp.UnixNano(), c.Method, c.Path)
}

// mergeHistory merges the prior history into record and returns the merged
// record together with the part of prior that was kept, which is what the
// row stores as its prior_history (so it stays bounded too).
//
//   - Violations: prior entries first (older), then the record's own. A
//     prior entry is dropped when the record holds the same EventID (or, for
//     entries without one, the same rule, category, severity, role, evidence
//     flag and description). At most MaxCarriedViolations in total unless
//     the record alone has more; the newest prior entries are kept.
//   - Captured content: prior first, then the record's own; deduplicated by
//     timestamp, method and path; capped by MaxCarriedCaptures likewise.
//   - Semantic shadow (newest first): the record's own, then prior;
//     deduplicated by DecisionID; capped by MaxCarriedShadow likewise, the
//     newest prior entries kept.
//   - Correlation shadow (newest first): the record's own, then prior;
//     deduplicated by MatchID; capped by MaxCarriedCorrelationShadow
//     likewise.
//   - Semantic decisions (oldest first): prior first, then the record's
//     own; a prior record is dropped when the record holds the same EventID
//     (records without one are always carried); capped by
//     MaxCarriedSemanticDecisions likewise, the newest prior records kept.
//     SemanticDecisionsDropped becomes the record's own count plus the
//     carried count plus the carried records the cap cut, so the stored
//     total still says how many decisions history cannot explain.
func mergeHistory(record SessionRecord, prior priorHistory) (SessionRecord, priorHistory) {
	var kept priorHistory

	own := make(map[string]bool, len(record.Violations))
	for _, v := range record.Violations {
		own[violationKey(v)] = true
	}
	for _, v := range prior.Violations {
		if !own[violationKey(v)] {
			kept.Violations = append(kept.Violations, v)
		}
	}
	kept.Violations = keepTail(kept.Violations, MaxCarriedViolations-len(record.Violations))

	ownC := make(map[string]bool, len(record.CapturedContent))
	for _, c := range record.CapturedContent {
		ownC[captureKey(c)] = true
	}
	for _, c := range prior.CapturedContent {
		if !ownC[captureKey(c)] {
			kept.CapturedContent = append(kept.CapturedContent, c)
		}
	}
	kept.CapturedContent = keepTail(kept.CapturedContent, MaxCarriedCaptures-len(record.CapturedContent))

	ownS := make(map[string]bool, len(record.SemanticShadow))
	for _, s := range record.SemanticShadow {
		ownS[s.DecisionID] = true
	}
	for _, s := range prior.SemanticShadow {
		if s.DecisionID == "" || !ownS[s.DecisionID] {
			kept.SemanticShadow = append(kept.SemanticShadow, s)
		}
	}
	kept.SemanticShadow = keepHead(kept.SemanticShadow, MaxCarriedShadow-len(record.SemanticShadow))

	ownM := make(map[string]bool, len(record.CorrelationShadow))
	for _, c := range record.CorrelationShadow {
		ownM[c.MatchID] = true
	}
	for _, c := range prior.CorrelationShadow {
		if c.MatchID == "" || !ownM[c.MatchID] {
			kept.CorrelationShadow = append(kept.CorrelationShadow, c)
		}
	}
	kept.CorrelationShadow = keepHead(kept.CorrelationShadow, MaxCarriedCorrelationShadow-len(record.CorrelationShadow))

	ownD := make(map[string]bool, len(record.SemanticDecisions))
	for _, d := range record.SemanticDecisions {
		ownD[d.EventID] = true
	}
	for _, d := range prior.SemanticDecisions {
		if d.EventID == "" || !ownD[d.EventID] {
			kept.SemanticDecisions = append(kept.SemanticDecisions, d)
		}
	}
	before := len(kept.SemanticDecisions)
	kept.SemanticDecisions = keepTail(kept.SemanticDecisions, MaxCarriedSemanticDecisions-len(record.SemanticDecisions))
	kept.SemanticDecisionsDropped = prior.SemanticDecisionsDropped + before - len(kept.SemanticDecisions)

	if len(kept.Violations) > 0 {
		record.Violations = append(append([]Violation(nil), kept.Violations...), record.Violations...)
	}
	if len(kept.CapturedContent) > 0 {
		record.CapturedContent = append(append([]CapturedRequest(nil), kept.CapturedContent...), record.CapturedContent...)
	}
	if len(kept.SemanticShadow) > 0 {
		record.SemanticShadow = append(append([]SemanticShadow(nil), record.SemanticShadow...), kept.SemanticShadow...)
	}
	if len(kept.CorrelationShadow) > 0 {
		record.CorrelationShadow = append(append([]CorrelationShadow(nil), record.CorrelationShadow...), kept.CorrelationShadow...)
	}
	if len(kept.SemanticDecisions) > 0 {
		record.SemanticDecisions = append(append([]SemanticDecision(nil), kept.SemanticDecisions...), record.SemanticDecisions...)
	}
	record.SemanticDecisionsDropped += kept.SemanticDecisionsDropped
	return record, kept
}

// keepTail returns the last n elements of s (none when n <= 0).
func keepTail[T any](s []T, n int) []T {
	if n <= 0 {
		return nil
	}
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// keepHead returns the first n elements of s (none when n <= 0).
func keepHead[T any](s []T, n int) []T {
	if n <= 0 {
		return nil
	}
	if len(s) > n {
		return s[:n]
	}
	return s
}
