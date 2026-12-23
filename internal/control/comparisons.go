package control

import (
	"net/http"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

// Bound the number of lookups and the size of a persisted report.
const maxComparisonPairs = 64

func validBudget(b storage.TrialBudget) bool {
	return b.MaxRequests > 0 && b.MaxDurationMS > 0
}

func validTrial(t *storage.TrialContext) bool {
	if t.ElapsedMS < 1 || !digestLabel.MatchString(t.WorkloadSHA256) || t.Repeat < 1 || t.Repeat > maxComparisonPairs || !validBudget(t.Budget) {
		return false
	}
	switch t.Isolation {
	case "passed", "failed", "skipped":
	default:
		return false
	}
	switch t.Enforcement {
	case "passed", "failed", "skipped", "weaker":
		return true
	}
	return false
}

type comparisonBody struct{ storage.ComparisonPlan }

func (b comparisonBody) valid() bool { return validPlan(&b.ComparisonPlan) }

func validPlan(p *storage.ComparisonPlan) bool {
	if p == nil || !digestLabel.MatchString(p.WorkloadSHA256) || !storage.ValidOutcomeLabel(p.EvaluatorVersion) ||
		!validBudget(p.Budget) || p.Baseline == p.Candidate || len(p.Tasks) == 0 || p.Repeats < 1 ||
		p.Repeats > maxComparisonPairs/len(p.Tasks) || len(p.Pairs) > len(p.Tasks)*p.Repeats {
		return false
	}
	for _, r := range []storage.Revision{p.Baseline, p.Candidate} {
		for _, label := range []string{r.Agent, r.AgentVersion, r.Model, r.ConfigVersion} {
			if !storage.ValidOutcomeLabel(label) {
				return false
			}
		}
	}
	slots := make(map[string]map[int]bool)
	for _, task := range p.Tasks {
		if !storage.ValidOutcomeLabel(task) || slots[task] != nil {
			return false
		}
		slots[task] = make(map[int]bool)
	}
	used := make(map[string]bool)
	for _, pair := range p.Pairs {
		task := slots[pair.TaskID]
		if task == nil || pair.Repeat < 1 || pair.Repeat > p.Repeats || task[pair.Repeat] {
			return false
		}
		task[pair.Repeat] = true
		for _, ref := range []*storage.RunReference{pair.Baseline, pair.Candidate} {
			if ref == nil {
				continue
			}
			if !session.SafeID(ref.ExecutionID) || ref.StartTime.IsZero() || used[ref.ExecutionID] {
				return false
			}
			used[ref.ExecutionID] = true
			ref.StartTime = ref.StartTime.UTC()
		}
	}
	return true
}

// A history entry can name the two model, agent or configuration versions.
// Both labels must refer to the same dimension of the reviewed plan.
func validComparisonExperiment(e storage.Experiment) bool {
	p := e.Comparison
	if e.Runs != nil || e.KV != nil || !validPlan(p) || p.WorkloadSHA256 != e.WorkloadSHA256 {
		return false
	}
	a, b := p.Baseline, p.Candidate
	return (e.BaselineRevision == a.ConfigVersion && e.CandidateRevision == b.ConfigVersion) ||
		(e.BaselineRevision == a.Model && e.CandidateRevision == b.Model) ||
		(e.BaselineRevision == a.AgentVersion && e.CandidateRevision == b.AgentVersion) ||
		(e.BaselineRevision == a.Agent && e.CandidateRevision == b.Agent)
}

func (h *Handler) handleComparison(w http.ResponseWriter, r *http.Request, reporter config.OutcomeReporter) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body comparisonBody
	if !readReport(w, r, &body, 32<<10) {
		return
	}
	result, err := h.historyStore.Compare(r.Context(), reporter.Client, reporter.Name, &body.ComparisonPlan)
	if err != nil {
		http.Error(w, "Comparison unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
