package control

import (
	"errors"
	"net/http"
	"net/url"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

const (
	recommendationPath = "/control/recommendations"
	reviewPath         = recommendationPath + "/review"
)

type proposalBody struct{ storage.Recommendation }
type reviewBody struct{ storage.ReviewRequest }

func validCitation(c *storage.Citation) bool {
	if c == nil || !session.SafeID(c.ExperimentID) || c.RecordedAt.IsZero() {
		return false
	}
	c.RecordedAt = c.RecordedAt.UTC()
	return true
}

func (b *proposalBody) valid() bool {
	if !session.SafeID(b.ProposalID) || !session.SafeID(b.ProblemID) ||
		!storage.ValidOutcomeLabel(b.Optimizer) || !storage.ValidOutcomeLabel(b.CandidateRevision) ||
		!storage.ValidOutcomeLabel(b.RollbackRevision) || b.CandidateRevision == b.RollbackRevision || !validCitation(&b.Evidence) {
		return false
	}
	switch b.Objective {
	case "success", "latency", "cost":
		return true
	}
	return false
}

func (b *reviewBody) valid() bool {
	if !session.SafeID(b.ProposalID) || b.SubmittedAt.IsZero() {
		return false
	}
	b.SubmittedAt = b.SubmittedAt.UTC()
	switch b.Action {
	case "reject", "stop":
		return b.Percent == 0 && b.Comparison == nil
	case "approve_canary":
		return b.Percent >= 1 && b.Percent <= 5 && validCitation(b.Comparison)
	case "check_canary":
		// Allow the reviewer to report an overrun. It requires a rollback.
		return b.Percent >= 1 && b.Percent <= 100 && validCitation(b.Comparison)
	}
	return false
}

func (h *Handler) handleRecommendations(w http.ResponseWriter, r *http.Request, reporter config.OutcomeReporter) {
	if reporter.Reviewer == "" || reporter.ReviewerKey == "" {
		http.Error(w, "Recommendation review disabled", http.StatusForbidden)
		return
	}
	var (
		view    *storage.RecommendationView
		created bool
		err     error
	)
	switch {
	case r.URL.Path == reviewPath:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body reviewBody
		if !readReport(w, r, &body, 4096) {
			return
		}
		view, err = h.historyStore.ReviewRecommendation(r.Context(), reporter.Client, reporter.Name, reporter.Reviewer, body.ReviewRequest)
	case r.Method == http.MethodGet:
		q, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil || len(q) != 1 || len(q["proposal_id"]) != 1 || !session.SafeID(q.Get("proposal_id")) {
			http.Error(w, "One proposal_id required", http.StatusBadRequest)
			return
		}
		view, err = h.historyStore.Recommendation(r.Context(), reporter.Client, reporter.Name, q.Get("proposal_id"))
	case r.Method == http.MethodPost:
		var body proposalBody
		if !readReport(w, r, &body, 4096) {
			return
		}
		view, created, err = h.historyStore.Propose(r.Context(), reporter.Client, reporter.Name, body.Recommendation)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case errors.Is(err, storage.ErrCitation), errors.Is(err, storage.ErrProposalConflict), errors.Is(err, storage.ErrCanary):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		http.Error(w, "Recommendation storage unavailable", http.StatusServiceUnavailable)
	case view == nil:
		http.Error(w, "No matching recommendation", http.StatusNotFound)
	case created:
		writeJSON(w, http.StatusCreated, view)
	default:
		writeJSON(w, http.StatusOK, view)
	}
}
