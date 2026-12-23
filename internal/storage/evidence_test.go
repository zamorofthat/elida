package storage

import "testing"

func TestFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		e    FailureEvidence
		text string
	}{
		{FailureEvidence{"after_copy_write", "original_semantic_model", "unchanged", "changed"}, "After modifying the copy, expected original Semantic.Model unchanged but observed changed."},
		{FailureEvidence{"over_limit", "token_count", "1000000", "-1000000"}, "Above the limit, expected token count 1000000 but observed -1000000."},
		{FailureEvidence{"duplicate_key", "entry_count", "0", "2"}, "With a duplicate key, expected entry count 0 but observed 2."},
		{FailureEvidence{"mixed_input", "severity", "warning", "critical"}, "With mixed input, expected severity warning but observed critical."},
		{FailureEvidence{"audit_mode", "action", "warn", "block"}, "In audit mode, expected action warn but observed block."},
	} {
		if !tc.e.Valid() || tc.e.PromptText() != tc.text {
			t.Errorf("wrong rendering for %+v: %q", tc.e, tc.e.PromptText())
		}
	}
}

func TestFailureEvidenceRejectsInvalidObservations(t *testing.T) {
	for _, e := range []FailureEvidence{
		{}, {"private", "field", "present", "absent"}, {"on_retry", "private", "0", "1"},
		{"on_retry", "order", "preserved", "preserved"}, {"mixed_input", "order", "changed", "reordered"},
		{"on_retry", "field", "present", "{{ELIDA_PRIOR}}"}, {"at_limit", "result", "0", "1"},
	} {
		if e.Valid() || e.PromptText() != "" {
			t.Errorf("accepted %+v", e)
		}
	}
	for _, value := range []string{"", "01", "-0", "+1", "1e2", " 1", "2\n", "0xff", "1.2", "1000001", "-1000001", "18446744073709551616"} {
		for _, e := range []FailureEvidence{
			{"empty_input", "entry_count", value, "0"}, {"empty_input", "byte_count", "1", value},
		} {
			if e.Valid() || e.PromptText() != "" {
				t.Errorf("accepted numeric spelling %q", value)
			}
		}
	}
}

func TestFailureEvidenceStorageGuard(t *testing.T) {
	e := &FailureEvidence{"large_number", "numeric_value", "unchanged", "changed"}
	for _, report := range []TaskOutcome{
		{Status: "failed", FailureCode: "test_failure", Evidence: e},
		{Status: "failed", FailureCode: "test_failure", Diagnostic: "private"},
		{Status: "failed", FailureCode: "tool_error", Diagnostic: "state_error", Evidence: e},
		{Status: "passed", Diagnostic: "state_error"},
		{Status: "failed", FailureCode: "test_failure", Diagnostic: "state_error", Evidence: e, Correction: &Correction{}},
	} {
		// Malformed reports must be rejected before a database lookup.
		err := (&SQLiteStore{}).verifyDiagnosticEvidence(t.Context(), nil, &OutcomeView{RequestCount: 1}, &report)
		if err != ErrCorrectionEvidence {
			t.Errorf("accepted inconsistent report %+v", report)
		}
	}
}
