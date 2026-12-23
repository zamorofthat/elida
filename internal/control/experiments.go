package control

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

var (
	digestLabel = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitRevision = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// Short, reviewed annotations. No arbitrary JSON, markup or multiline logs.
	annotation = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+,%()/=-]{0,239}$`)
)

type experimentBody struct{ storage.Experiment }

func (b experimentBody) valid() bool {
	if !session.SafeID(b.ExperimentID) || !session.SafeID(b.ProblemID) ||
		!storage.ValidOutcomeLabel(b.BaselineRevision) || !storage.ValidOutcomeLabel(b.CandidateRevision) ||
		b.BaselineRevision == b.CandidateRevision || !digestLabel.MatchString(b.WorkloadSHA256) {
		return false
	}
	for _, s := range []string{b.Change, b.Hypothesis, b.ExpectedEffect, b.SelectionCriteria, b.Reason} {
		if !annotation.MatchString(s) {
			return false
		}
	}
	switch b.Decision {
	case "accepted", "rejected", "held", "inconclusive":
	default:
		return false
	}
	if b.Source == "comparison" {
		return validComparisonExperiment(b.Experiment)
	}
	if b.Comparison != nil {
		return false
	}
	switch b.Source {
	case "outcomes":
		if b.Runs == nil || b.KV != nil {
			return false
		}
		a, c := b.Runs.Baseline, b.Runs.Candidate
		return session.SafeID(a.ExecutionID) && session.SafeID(c.ExecutionID) && a.ExecutionID != c.ExecutionID &&
			!a.StartTime.IsZero() && !c.StartTime.IsZero()
	case "kv_replay":
		// Matched diagnostics can never qualify a release.
		return b.Runs == nil && b.Decision != "accepted" && gitRevision.MatchString(b.BaselineRevision) &&
			gitRevision.MatchString(b.CandidateRevision) && validKVReplay(b.KV)
	}
	return false
}

// Validate the five groups from benchmarks/kv-cache/compare_revisions.py.
// Each round needs both routing profiles on both builds. A single late
// send excludes its entire round, even if the other trials were on time.
func validKVReplay(kv *storage.KVReplay) bool {
	if kv == nil || !digestLabel.MatchString(kv.EvidenceSHA256) || (kv.Rate != 120 && kv.Rate != 160) {
		return false
	}
	expected := map[[2]string]int{
		{"primary", "native"}:   4,
		{"preflight", "native"}: 1,
		{"preflight", "aiperf"}: 1,
		{"fixed", "native"}:     4,
		{"fixed", "aiperf"}:     4,
	}
	for _, g := range kv.Groups {
		key := [2]string{g.Stage, g.Driver}
		rounds, ok := expected[key]
		if !ok || !validKVGroup(g, rounds) {
			return false
		}
		delete(expected, key)
	}
	return len(expected) == 0
}

func validKVGroup(g storage.KVGroup, rounds int) bool {
	closed := g.Stage == "primary"
	if len(g.Trials) != rounds*4 || g.ValidRounds == nil || (g.Late == nil) != closed {
		return false
	}
	type trialID struct {
		round          int
		build, profile string
	}
	seen := make(map[trialID]bool)
	excluded := make(map[int]bool)
	late := 0
	for _, t := range g.Trials {
		key := trialID{t.Round, t.Build, t.Profile}
		if seen[key] || t.Round < 1 || t.Round > rounds || (t.Build != "A" && t.Build != "B") ||
			(t.Profile != "baseline" && t.Profile != "prefix") || t.Requests != 640 ||
			t.Switches == nil || *t.Switches < 0 || *t.Switches > t.Requests || t.UncachedTokens == nil || *t.UncachedTokens < 0 ||
			t.P50MS <= 0 || t.P95MS < t.P50MS || t.RPS <= 0 || (t.Late == nil) != closed {
			return false
		}
		seen[key] = true
		if !closed {
			if *t.Late < 0 || *t.Late > t.Requests {
				return false
			}
			if *t.Late > 0 {
				excluded[t.Round] = true
			}
			late += *t.Late
		}
	}
	return *g.ValidRounds == rounds-len(excluded) && (closed || *g.Late == late) && (g.Stage != "preflight" || late == 0)
}

func (h *Handler) handleExperiments(w http.ResponseWriter, r *http.Request, reporter config.OutcomeReporter) {
	switch r.Method {
	case http.MethodPost:
		var body experimentBody
		if !readReport(w, r, &body, 32<<10) {
			return
		}
		// Equivalent RFC 3339 offsets identify the same run on retry.
		if runs := body.Runs; runs != nil {
			runs.Baseline.StartTime = runs.Baseline.StartTime.UTC()
			runs.Candidate.StartTime = runs.Candidate.StartTime.UTC()
		}
		view, created, err := h.historyStore.RecordExperiment(r.Context(), reporter.Client, reporter.Name, body.Experiment)
		switch {
		case errors.Is(err, storage.ErrExperimentConflict), errors.Is(err, storage.ErrExperimentRuns), errors.Is(err, storage.ErrComparisonDecision):
			http.Error(w, err.Error(), http.StatusConflict)
		case err != nil:
			http.Error(w, "Experiment storage unavailable", http.StatusServiceUnavailable)
		case created:
			writeJSON(w, http.StatusCreated, view)
		default:
			writeJSON(w, http.StatusOK, view)
		}
	case http.MethodGet:
		q, err := url.ParseQuery(r.URL.RawQuery)
		limit, ok := historyLimit(q)
		if err != nil || !ok {
			http.Error(w, "Invalid experiment history query", http.StatusBadRequest)
			return
		}
		page, err := h.historyStore.Experiments(r.Context(), reporter.Client, reporter.Name, q.Get("problem_id"), q.Get("before"), limit)
		if err != nil {
			http.Error(w, "Experiment storage unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, page)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func historyLimit(q url.Values) (int, bool) {
	limit := 20
	for key, values := range q {
		if len(values) != 1 {
			return 0, false
		}
		switch key {
		case "problem_id", "before":
			if !session.SafeID(values[0]) {
				return 0, false
			}
		case "limit":
			n, err := strconv.Atoi(values[0])
			if err != nil || n < 1 || n > 50 {
				return 0, false
			}
			limit = n
		default:
			return 0, false
		}
	}
	return limit, q.Has("problem_id")
}
