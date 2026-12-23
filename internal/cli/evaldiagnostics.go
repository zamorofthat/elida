package cli

import (
	"errors"
	"strings"

	"elida/internal/storage"
)

// Drain verifier stdout even on overflow. Never retain a transcript or
// interpret a partial code as evidence. Stderr remains local.
type diagnosticOutput struct {
	data     [160]byte
	n        int
	overflow bool
}

func (w *diagnosticOutput) Write(p []byte) (int, error) {
	n := copy(w.data[w.n:], p)
	w.n += n
	if n < len(p) {
		w.overflow = true
	}
	return len(p), nil
}

func (w *diagnosticOutput) apply(exit int, prev *evalPrevious, out *storage.TaskOutcome) error {
	invalid := errors.New("invalid verifier diagnostic, exit code or failure reference, no verdict submitted")
	if w.overflow {
		return invalid
	}
	code := strings.TrimSuffix(string(w.data[:w.n]), "\n")
	code = strings.TrimSuffix(code, "\r")
	fields := strings.Split(code, " ")
	switch {
	case exit == 1 && len(fields) == 5 && storage.ValidDiagnostic(fields[0]):
		e := &storage.FailureEvidence{Condition: fields[1], Subject: fields[2], Expected: fields[3], Observed: fields[4]}
		if !e.Valid() {
			return invalid
		}
		out.Diagnostic = fields[0]
		out.Evidence = e
	case exit == 1 && storage.ValidDiagnostic(code):
		out.Diagnostic = code
	case exit == 0 && code == "passed":
		// Ordinary success makes no claim about a previous failure.
	case exit == 0 && prev != nil && prev.Status == "failed" && prev.FailureCode == "test_failure" && storage.MatchesDiagnostic(prev.Diagnostic, code):
		out.Correction = &storage.Correction{Failure: storage.RunReference{ExecutionID: prev.ExecutionID, StartTime: prev.StartTime}, Action: code}
	default:
		return invalid
	}
	return nil
}
