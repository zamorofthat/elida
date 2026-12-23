package control

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

type outcomeRequestBody struct {
	ExecutionID string    `json:"execution_id"`
	StartTime   time.Time `json:"start_time"`
	storage.TaskOutcome
}

func (b outcomeRequestBody) valid() bool {
	if !session.SafeID(b.ExecutionID) || b.StartTime.IsZero() || (b.Trial != nil && !validTrial(b.Trial)) {
		return false
	}
	for _, label := range []string{b.TaskID, b.Agent, b.AgentVersion, b.Model, b.ConfigVersion, b.EvaluatorVersion} {
		if !storage.ValidOutcomeLabel(label) {
			return false
		}
	}
	if b.Score != nil && (*b.Score < 0 || *b.Score > 1) || b.CostUSDMicros != nil && *b.CostUSDMicros < 0 || b.Retries != nil && *b.Retries < 0 {
		return false
	}
	if b.Diagnostic != "" && (b.Status != "failed" || b.FailureCode != "test_failure" || !storage.ValidDiagnostic(b.Diagnostic)) {
		return false
	}
	if c := b.Correction; c != nil && (b.Status != "passed" || !storage.ValidAction(c.Action) || c.Failure.ExecutionID == b.ExecutionID || !session.SafeID(c.Failure.ExecutionID) || c.Failure.StartTime.IsZero()) {
		return false
	}
	switch b.Status {
	case "passed", "inconclusive":
		return b.FailureCode == ""
	case "failed":
		switch b.FailureCode {
		case "test_failure", "timeout", "policy_denied", "tool_error", "invalid_output", "other":
			return true
		}
	}
	return false
}

// Reporting routes use a separate credential. Neither client nor evaluator
// can be selected from the request. Never grant a reporter general control.
func (h *Handler) handleReporter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.authEnabled || h.apiKey == "" || len(h.outcomeReporters) == 0 {
		http.Error(w, "Outcome reporting disabled", http.StatusForbidden)
		return
	}
	key, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	// Reviewers may inspect the evidence and record decisions, but cannot
	// create outcomes, experiments or proposals. Reporters cannot review.
	reviewerRead := r.Method == http.MethodGet && (r.URL.Path == recommendationPath || r.URL.Path == "/control/experiments")
	var reporter config.OutcomeReporter
	for _, candidate := range h.outcomeReporters {
		if r.URL.Path != reviewPath && secureCompare(key, candidate.Key) {
			reporter = candidate
		}
		if (reviewerRead || r.URL.Path == reviewPath) && candidate.ReviewerKey != "" && secureCompare(key, candidate.ReviewerKey) {
			reporter = candidate
		}
	}
	if !bearer || key == "" || reporter.Client == "" || reporter.Name == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ELIDA Outcomes"`)
		http.Error(w, "Outcome reporter credential required", http.StatusUnauthorized)
		return
	}
	if h.historyStore == nil {
		http.Error(w, "History storage unavailable", http.StatusServiceUnavailable)
		return
	}

	switch r.URL.Path {
	case recommendationPath, reviewPath:
		h.handleRecommendations(w, r, reporter)
	case "/control/comparisons":
		h.handleComparison(w, r, reporter)
	case "/control/experiments":
		h.handleExperiments(w, r, reporter)
	case "/control/outcomes":
		h.handleOutcomes(w, r, reporter)
	}
}

func (h *Handler) handleOutcomes(w http.ResponseWriter, r *http.Request, reporter config.OutcomeReporter) {
	var body outcomeRequestBody
	var report *storage.TaskOutcome
	switch r.Method {
	case http.MethodGet:
		ids := r.URL.Query()["execution_id"]
		if len(ids) != 1 || !session.SafeID(ids[0]) {
			http.Error(w, "One execution_id required", http.StatusBadRequest)
			return
		}
		body.ExecutionID = ids[0]
	case http.MethodPost:
		if !readReport(w, r, &body, 4096) {
			return
		}
		report = &body.TaskOutcome
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	view, created, err := h.historyStore.Outcome(r.Context(), reporter.Client, reporter.Name, body.ExecutionID, body.StartTime, report)
	switch {
	case errors.Is(err, storage.ErrOutcomeConflict), errors.Is(err, storage.ErrOutcomeStale), errors.Is(err, storage.ErrCorrectionEvidence):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		http.Error(w, "Outcome storage unavailable", http.StatusServiceUnavailable)
	case view == nil:
		http.Error(w, "No ended session found", http.StatusNotFound)
	case created:
		writeJSON(w, http.StatusCreated, view)
	default:
		writeJSON(w, http.StatusOK, view)
	}
}

func readReport(w http.ResponseWriter, r *http.Request, body interface{ valid() bool }, maxBytes int64) bool {
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(body)
	if err == nil {
		err = dec.Decode(new(any))
		if err == io.EOF && body.valid() {
			return true
		}
	}
	var size *http.MaxBytesError
	if errors.As(err, &size) {
		http.Error(w, "Report too large", http.StatusRequestEntityTooLarge)
	} else {
		http.Error(w, "Invalid report", http.StatusBadRequest)
	}
	return false
}
