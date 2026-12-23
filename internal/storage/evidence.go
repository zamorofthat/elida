package storage

import (
	"slices"
	"strconv"
	"strings"
)

// FailureEvidence is one reproducible observation from the trusted verifier.
// Never render an arbitrary label, assertion message or actual data value.
type FailureEvidence struct {
	Condition string `json:"condition"`
	Subject   string `json:"subject"`
	Expected  string `json:"expected"`
	Observed  string `json:"observed"`
}

var evidenceConditions = map[string]string{
	"empty_input":      "With empty input",
	"invalid_input":    "With invalid input",
	"valid_input":      "With valid input",
	"invalid_utf8":     "With invalid UTF-8",
	"non_ascii":        "With non-ASCII input",
	"mixed_input":      "With mixed input",
	"partial_input":    "With partial input",
	"repeated_input":   "With repeated input",
	"duplicate_key":    "With a duplicate key",
	"large_number":     "With a large number",
	"zero_value":       "With a zero value",
	"missing_value":    "With a missing value",
	"at_limit":         "At the limit",
	"over_limit":       "Above the limit",
	"after_copy_write": "After modifying the copy",
	"after_round_trip": "After serialization and reload",
	"after_merge":      "After merging",
	"after_reset":      "After resetting",
	"on_retry":         "On retry",
	"audit_mode":       "In audit mode",
	"cached_input":     "With cached input",
}

// Each row is a single domain. Counts use canonical base-10 strings so
// missing values, alternate spellings and measured zero stay distinct.
var evidenceDomains = map[string][]string{
	"original_field":          {"unchanged", "changed"},
	"original_semantic_model": {"unchanged", "changed"},
	"output_bytes":            {"unchanged", "changed"},
	"numeric_value":           {"unchanged", "changed"},
	"line_endings":            {"unchanged", "changed"},
	"order":                   {"preserved", "reordered"},
	"field":                   {"present", "absent"},
	"entry":                   {"present", "absent"},
	"error":                   {"present", "absent"},
	"result":                  {"accepted", "rejected"},
	"match":                   {"found", "missing"},
	"selection":               {"first", "last", "default", "custom", "none"},
	"action":                  {"observe", "warn", "throttle", "block", "terminate"},
	"severity":                {"info", "informational", "low", "medium", "warning", "high", "critical"},
	"entry_count":             nil,
	"byte_count":              nil,
	"token_count":             nil,
	"throttle_rate":           nil,
}

func validMeasurement(value string) bool {
	n, err := strconv.Atoi(value)
	return err == nil && n >= -1_000_000 && n <= 1_000_000 && strconv.Itoa(n) == value
}

func (e FailureEvidence) Valid() bool {
	domain, ok := evidenceDomains[e.Subject]
	if !ok || evidenceConditions[e.Condition] == "" || e.Expected == e.Observed {
		return false
	}
	if domain == nil {
		return validMeasurement(e.Expected) && validMeasurement(e.Observed)
	}
	return slices.Contains(domain, e.Expected) && slices.Contains(domain, e.Observed)
}

// PromptText is empty for invalid historical data. All nonnumeric words
// come from the closed vocabularies above.
func (e FailureEvidence) PromptText() string {
	if !e.Valid() {
		return ""
	}
	subject := strings.ReplaceAll(e.Subject, "_", " ")
	if e.Subject == "original_semantic_model" {
		subject = "original Semantic.Model"
	}
	return evidenceConditions[e.Condition] + ", expected " + subject + " " + e.Expected + " but observed " + e.Observed + "."
}
