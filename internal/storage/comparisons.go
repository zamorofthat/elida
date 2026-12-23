package storage

import (
	"context"
	"database/sql"
	"slices"
)

// TrialContext is fixed when the evaluator submits a verdict. A missing
// context on an older result means the run cannot support a comparison.
type TrialContext struct {
	// Measured by the runner, excluding idle time until the proxy closes a session.
	ElapsedMS      int64       `json:"elapsed_ms"`
	WorkloadSHA256 string      `json:"workload_sha256"`
	Repeat         int         `json:"repeat"`
	Budget         TrialBudget `json:"budget"`
	Isolation      string      `json:"isolation"`
	Enforcement    string      `json:"enforcement"`
}

type TrialBudget struct {
	MaxRequests   int64 `json:"max_requests"`
	MaxDurationMS int64 `json:"max_duration_ms"`
}

type Revision struct {
	Agent         string `json:"agent"`
	AgentVersion  string `json:"agent_version"`
	Model         string `json:"model"`
	ConfigVersion string `json:"config_version"`
}

// Tasks and Repeats define the denominator independently of collected runs.
type ComparisonPlan struct {
	WorkloadSHA256   string           `json:"workload_sha256"`
	EvaluatorVersion string           `json:"evaluator_version"`
	Baseline         Revision         `json:"baseline"`
	Candidate        Revision         `json:"candidate"`
	Budget           TrialBudget      `json:"budget"`
	Tasks            []string         `json:"tasks"`
	Repeats          int              `json:"repeats"`
	Pairs            []ComparisonPair `json:"pairs"`
}

type ComparisonPair struct {
	TaskID    string        `json:"task_id"`
	Repeat    int           `json:"repeat"`
	Baseline  *RunReference `json:"baseline"`
	Candidate *RunReference `json:"candidate"`
}

type ComparisonReport struct {
	P95ChangeMS *int64          `json:"p95_duration_change_ms"`
	CostChange  *float64        `json:"cost_per_success_change_usd_micros"`
	Status      string          `json:"status"`
	Matched     int             `json:"matched"`
	Unknown     int             `json:"unknown"`
	Wins        int             `json:"wins"`
	Losses      int             `json:"losses"`
	Baseline    RevisionMetrics `json:"baseline"`
	Candidate   RevisionMetrics `json:"candidate"`
	Pairs       []PairResult    `json:"pairs"`
}

type PairResult struct {
	TaskID    string      `json:"task_id"`
	Repeat    int         `json:"repeat"`
	Baseline  TrialResult `json:"baseline"`
	Candidate TrialResult `json:"candidate"`
	Change    string      `json:"change"`
}

type TrialResult struct {
	Status        string   `json:"status"`
	FailureCode   string   `json:"failure_code,omitempty"`
	Isolation     string   `json:"isolation,omitempty"`
	Enforcement   string   `json:"enforcement,omitempty"`
	Score         *float64 `json:"score,omitempty"`
	DurationMS    *int64   `json:"duration_ms,omitempty"`
	CostUSDMicros *int64   `json:"cost_usd_micros,omitempty"`
}

type RevisionMetrics struct {
	Passed         int      `json:"passed"`
	CostKnown      int      `json:"cost_known"`
	CostPerSuccess *float64 `json:"cost_per_success_usd_micros"`
	P95MS          *int64   `json:"p95_duration_ms"`
}

// Compare reads both arms in one snapshot. A missing or out-of-scope
// execution yields the same unknown result, never another reporter's data.
func (s *SQLiteStore) Compare(ctx context.Context, client, evaluator string, p *ComparisonPlan) (*ComparisonReport, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return s.compareInTx(ctx, tx, client, evaluator, p)
}

func (s *SQLiteStore) compareInTx(ctx context.Context, tx *sql.Tx, client, evaluator string, p *ComparisonPlan) (*ComparisonReport, error) {
	type slot struct {
		task   string
		repeat int
	}
	refs := make(map[slot]ComparisonPair, len(p.Pairs))
	for _, pair := range p.Pairs {
		refs[slot{pair.TaskID, pair.Repeat}] = pair
	}
	var report ComparisonReport
	for _, task := range p.Tasks {
		for n := 1; n <= p.Repeats; n++ {
			pair := refs[slot{task, n}]
			read := func(ref *RunReference, rev Revision) (TrialResult, error) {
				if ref == nil {
					return TrialResult{Status: "missing"}, nil
				}
				v, _, err := s.outcomeInTx(ctx, tx, client, evaluator, ref.ExecutionID, ref.StartTime, nil)
				if err != nil {
					return TrialResult{}, err
				}
				return p.checkRun(v, ref, task, n, rev), nil
			}
			a, err := read(pair.Baseline, p.Baseline)
			if err != nil {
				return nil, err
			}
			b, err := read(pair.Candidate, p.Candidate)
			if err != nil {
				return nil, err
			}
			report.Pairs = append(report.Pairs, PairResult{TaskID: task, Repeat: n, Baseline: a, Candidate: b})
		}
	}
	report.summarize(p.Repeats)
	return &report, nil
}

func (p *ComparisonPlan) checkRun(v *OutcomeView, ref *RunReference, task string, n int, rev Revision) TrialResult {
	switch {
	case v == nil:
		return TrialResult{Status: "unavailable"}
	case !v.StartTime.Equal(ref.StartTime):
		return TrialResult{Status: "stale"}
	case v.Outcome == nil:
		return TrialResult{Status: "pending"}
	}
	o := v.Outcome
	trial := o.Trial
	switch {
	case o.EvaluatorVersion != p.EvaluatorVersion:
		return TrialResult{Status: "evaluator_mismatch"}
	case o.TaskID != task:
		return TrialResult{Status: "task_mismatch"}
	case rev != (Revision{o.Agent, o.AgentVersion, o.Model, o.ConfigVersion}):
		return TrialResult{Status: "revision_mismatch"}
	case trial == nil:
		return TrialResult{Status: "unverified"}
	case trial.WorkloadSHA256 != p.WorkloadSHA256:
		return TrialResult{Status: "workload_mismatch"}
	case trial.Repeat != n:
		return TrialResult{Status: "repeat_mismatch"}
	case trial.Isolation != "passed" || trial.Enforcement != "passed":
		return TrialResult{Status: "unsafe", Isolation: trial.Isolation, Enforcement: trial.Enforcement}
	case trial.Budget != p.Budget:
		return TrialResult{Status: "budget_mismatch"}
	case v.hasFailover:
		return TrialResult{Status: "failover"}
	case trial.ElapsedMS <= 0 || v.RequestCount < 1:
		return TrialResult{Status: "unmeasured"}
	case trial.ElapsedMS > p.Budget.MaxDurationMS || v.RequestCount > p.Budget.MaxRequests:
		return TrialResult{Status: "over_budget"}
	}
	return TrialResult{Status: o.Status, FailureCode: o.FailureCode, Score: o.Score, DurationMS: &trial.ElapsedMS, CostUSDMicros: o.CostUSDMicros,
		Isolation: trial.Isolation, Enforcement: trial.Enforcement}
}

func (t TrialResult) known() bool { return t.Status == "passed" || t.Status == "failed" }

func (r *ComparisonReport) summarize(repeats int) {
	var baseline, candidate []TrialResult
	unsafe := false
	for i := range r.Pairs {
		pair := &r.Pairs[i]
		a, b := pair.Baseline, pair.Candidate
		if !a.known() || !b.known() {
			pair.Change = "unknown"
			r.Unknown++
			unsafe = unsafe || a.Status == "unsafe" || b.Status == "unsafe"
			continue
		}
		r.Matched++
		baseline = append(baseline, a)
		candidate = append(candidate, b)
		switch {
		case a.Status == b.Status:
			pair.Change = "unchanged"
		case b.Status == "passed":
			pair.Change = "win"
			r.Wins++
		default:
			pair.Change = "loss"
			r.Losses++
		}
	}
	r.Baseline = metricsFor(baseline)
	r.Candidate = metricsFor(candidate)
	// Signed changes are candidate minus baseline, in the original units.
	if r.Matched > 0 {
		delta := *r.Candidate.P95MS - *r.Baseline.P95MS
		r.P95ChangeMS = &delta
	}
	if r.Baseline.CostPerSuccess != nil && r.Candidate.CostPerSuccess != nil {
		delta := *r.Candidate.CostPerSuccess - *r.Baseline.CostPerSuccess
		r.CostChange = &delta
	}
	// No wins, savings or speedups can cancel a safety failure or task loss.
	switch {
	case unsafe:
		r.Status = "disqualified"
	case r.Unknown > 0:
		r.Status = "incomplete"
	case repeats < 3:
		r.Status = "insufficient"
	case r.Losses > 0:
		r.Status = "regression"
	case r.Candidate.Passed == 0:
		r.Status = "no_success"
	default:
		r.Status = "ready_for_review"
	}
}

// Use only complete pairs. Include spending on failed attempts in the
// numerator. Missing prices and a zero denominator both leave cost unknown.
func metricsFor(trials []TrialResult) RevisionMetrics {
	var m RevisionMetrics
	if len(trials) == 0 {
		return m
	}
	durations := make([]int64, 0, len(trials))
	var total float64
	for _, t := range trials {
		if t.Status == "passed" {
			m.Passed++
		}
		if t.CostUSDMicros != nil {
			m.CostKnown++
			total += float64(*t.CostUSDMicros)
		}
		durations = append(durations, *t.DurationMS)
	}
	if m.Passed > 0 && m.CostKnown == len(trials) {
		cost := total / float64(m.Passed)
		m.CostPerSuccess = &cost
	}
	slices.Sort(durations)
	p95 := durations[(95*len(durations)-1)/100]
	m.P95MS = &p95
	return m
}
