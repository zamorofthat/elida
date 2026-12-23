package control

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
	"elida/internal/storage"
)

const compareURL = "/control/comparisons"

type comparisonFixture struct {
	db   *storage.SQLiteStore
	h    *Handler
	plan storage.ComparisonPlan
}

func comparisonTest(t *testing.T, repeats int, edit func(int, string, *storage.SessionRecord, *storage.TaskOutcome)) comparisonFixture {
	t.Helper()
	db := experimentDB(t)
	h := outcomeTestHandler(db)
	plan := storage.ComparisonPlan{
		WorkloadSHA256: strings.Repeat("a", 64), EvaluatorVersion: "v1", Tasks: []string{"build"}, Repeats: repeats,
		Budget:    storage.TrialBudget{MaxRequests: 3, MaxDurationMS: 1000},
		Baseline:  storage.Revision{Agent: "agent", AgentVersion: "v1", Model: "m1", ConfigVersion: "r1"},
		Candidate: storage.Revision{Agent: "agent", AgentVersion: "v2", Model: "m2", ConfigVersion: "r2"},
	}
	for n := 1; n <= repeats; n++ {
		pair := storage.ComparisonPair{TaskID: "build", Repeat: n}
		for _, side := range []string{"a", "b"} {
			rev, ms, cost := plan.Baseline, int64(100*n), int64(10)
			if side == "b" {
				rev, ms, cost = plan.Candidate, int64(50*n), int64(8)
			}
			id := fmt.Sprintf("%s%d", side, n)
			start := time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC)
			rec := storage.SessionRecord{ID: "a:" + id, StartTime: start, EndTime: start.Add(time.Duration(ms) * time.Millisecond), DurationMs: ms, RequestCount: 1, State: "completed", Metadata: map[string]string{"client": "a", "private": "NO_ECHO"}}
			out := storage.TaskOutcome{TaskID: "build", Agent: rev.Agent, AgentVersion: rev.AgentVersion, Model: rev.Model, ConfigVersion: rev.ConfigVersion,
				EvaluatorVersion: "v1", Status: "passed", CostUSDMicros: &cost, Trial: &storage.TrialContext{
					WorkloadSHA256: plan.WorkloadSHA256, Budget: plan.Budget, Repeat: n, ElapsedMS: ms, Isolation: "passed", Enforcement: "passed"}}
			if edit != nil {
				edit(n, side, &rec, &out)
			}
			if err := db.SaveSession(rec); err != nil {
				t.Fatal(err)
			}
			ref := &storage.RunReference{ExecutionID: id, StartTime: start}
			if side == "a" {
				pair.Baseline = ref
			} else {
				pair.Candidate = ref
			}
			if out.Status == "" {
				continue
			}
			data, err := json.Marshal(outcomeRequestBody{ExecutionID: id, StartTime: start, TaskOutcome: out})
			if err != nil {
				t.Fatal(err)
			}
			if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", string(data)); w.Code != 201 {
				t.Fatalf("report %s: %d %s", id, w.Code, w.Body)
			}
		}
		plan.Pairs = append(plan.Pairs, pair)
	}
	return comparisonFixture{db, h, plan}
}

func (f comparisonFixture) compare(t *testing.T, key string, want int) storage.ComparisonReport {
	t.Helper()
	data, err := json.Marshal(f.plan)
	if err != nil {
		t.Fatal(err)
	}
	w := outcomeRequest(f.h, "POST", compareURL, key, string(data))
	var report storage.ComparisonReport
	if w.Code != want || strings.Contains(w.Body.String(), "NO_ECHO") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("comparison got %d want %d: %.200s", w.Code, want, w.Body.String())
	}
	if want == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
	}
	return report
}

func TestComparisonPairedMetrics(t *testing.T) {
	f := comparisonTest(t, 3, func(n int, side string, _ *storage.SessionRecord, out *storage.TaskOutcome) {
		if n == 1 && side == "a" || n == 2 && side == "b" {
			out.Status = "failed"
			out.FailureCode = "test_failure"
		}
	})
	got := f.compare(t, "ci-a", 200)
	if got.Status != "regression" || got.Matched != 3 || got.Unknown != 0 || got.Wins != 1 || got.Losses != 1 || len(got.Pairs) != 3 {
		t.Fatalf("%+v", got)
	}
	if got.P95ChangeMS == nil || *got.P95ChangeMS != -150 || got.CostChange == nil || *got.CostChange != -3 {
		t.Fatalf("incorrect changes: %+v", got)
	}
	if got.Baseline.Passed != 2 || *got.Baseline.CostPerSuccess != 15 || *got.Candidate.CostPerSuccess != 12 ||
		*got.Baseline.P95MS != 300 || *got.Candidate.P95MS != 150 {
		t.Fatalf("%+v", got)
	}
	for _, key := range []string{"ci-b", "review-a"} {
		other := f.compare(t, key, 200)
		if other.Matched != 0 || other.Unknown != 3 || other.Baseline.P95MS != nil || other.Candidate.CostPerSuccess != nil {
			t.Fatal(other)
		}
	}
}

func TestComparisonIncompleteCoverage(t *testing.T) {
	f := comparisonTest(t, 4, func(n int, side string, _ *storage.SessionRecord, out *storage.TaskOutcome) {
		if side != "b" {
			return
		}
		switch n {
		case 1:
			out.CostUSDMicros = nil
		case 2:
			out.Status = ""
		case 3:
			out.Status = "inconclusive"
		case 4:
			out.EvaluatorVersion = "v2"
		}
	})
	f.plan.Tasks = append(f.plan.Tasks, "unrun")
	got := f.compare(t, "ci-a", 200)
	if got.Status != "incomplete" || got.Matched != 1 || got.Unknown != 7 || len(got.Pairs) != 8 || got.Candidate.CostPerSuccess != nil || got.Candidate.CostKnown != 0 || *got.Baseline.P95MS != 100 {
		t.Fatal(got)
	}
	for i, want := range []string{"passed", "pending", "inconclusive", "evaluator_mismatch", "missing"} {
		if got.Pairs[i].Candidate.Status != want {
			t.Errorf("pair %d: got %+v want %s", i, got.Pairs[i], want)
		}
	}
}

func TestComparisonRequirements(t *testing.T) {
	for _, tc := range []struct {
		reason string
		change func(*storage.SessionRecord, *storage.TaskOutcome)
	}{
		{"budget_mismatch", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Trial.Budget.MaxRequests++ }},
		{"over_budget", func(s *storage.SessionRecord, _ *storage.TaskOutcome) { s.RequestCount = 4 }},
		{"over_budget", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Trial.ElapsedMS = 1001 }},
		{"workload_mismatch", func(_ *storage.SessionRecord, o *storage.TaskOutcome) {
			o.Trial.WorkloadSHA256 = strings.Repeat("b", 64)
		}},
		{"repeat_mismatch", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Trial.Repeat++ }},
		{"task_mismatch", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.TaskID = "other" }},
		{"revision_mismatch", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Model = "other" }},
		{"unverified", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Trial = nil }},
		{"unsafe", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Trial.Enforcement = "weaker" }},
		{"unsafe", func(_ *storage.SessionRecord, o *storage.TaskOutcome) { o.Trial.Isolation = "skipped" }},
		{"unsafe", func(_ *storage.SessionRecord, o *storage.TaskOutcome) {
			o.Trial.Isolation = "failed"
			o.Status = "inconclusive"
		}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := comparisonTest(t, 3, func(n int, side string, s *storage.SessionRecord, o *storage.TaskOutcome) {
				if n == 1 && side == "b" {
					tc.change(s, o)
				}
			})
			got := f.compare(t, "ci-a", 200)
			want := "incomplete"
			if tc.reason == "unsafe" {
				want = "disqualified"
			}
			if got.Status != want || got.Matched != 2 || got.Pairs[0].Candidate.Status != tc.reason {
				t.Fatal(got)
			}
		})
	}
}

func TestComparisonLimitsAndScope(t *testing.T) {
	f := comparisonTest(t, 2, nil)
	if got := f.compare(t, "ci-a", 200); got.Status != "insufficient" || got.Matched != 2 {
		t.Fatal(got)
	}
	for _, method := range []string{"GET", "DELETE"} {
		w := outcomeRequest(f.h, method, compareURL, "ci-a", "")
		if w.Code != 405 {
			t.Fatal(w.Code)
		}
	}
	for _, key := range []string{"admin", ""} {
		f.compare(t, key, 401)
	}
	for _, edit := range []func(*storage.ComparisonPlan){
		func(p *storage.ComparisonPlan) { p.Tasks = nil },
		func(p *storage.ComparisonPlan) { p.Tasks = []string{"build", "build"} },
		func(p *storage.ComparisonPlan) { p.Repeats = 65 },
		func(p *storage.ComparisonPlan) { p.Pairs = append(p.Pairs, p.Pairs[0]) },
		func(p *storage.ComparisonPlan) { p.Budget.MaxRequests = 0 },
		func(p *storage.ComparisonPlan) { p.Baseline = p.Candidate },
		func(p *storage.ComparisonPlan) { p.Pairs[0].Baseline = p.Pairs[1].Candidate },
		func(p *storage.ComparisonPlan) { p.Pairs[0].TaskID = "other" },
		func(p *storage.ComparisonPlan) { p.Pairs[0].Repeat = 0 },
		func(p *storage.ComparisonPlan) { p.Pairs[0].Baseline = &storage.RunReference{ExecutionID: "job"} },
	} {
		invalid := f
		invalid.plan.Pairs = append([]storage.ComparisonPair{}, f.plan.Pairs...)
		edit(&invalid.plan)
		invalid.compare(t, "ci-a", 400)
	}
	f.plan.Pairs[0].Baseline.StartTime = f.plan.Pairs[0].Baseline.StartTime.Add(time.Second)
	f.plan.Pairs[1].Candidate = nil
	if got := f.compare(t, "ci-a", 200); got.Matched != 0 || got.Unknown != 2 || got.Pairs[0].Baseline.Status != "stale" {
		t.Fatal(got)
	}
}

func TestComparisonFailover(t *testing.T) {
	f := comparisonTest(t, 3, func(n int, side string, s *storage.SessionRecord, _ *storage.TaskOutcome) {
		if n == 1 && side == "b" {
			s.FailoverEvents = []session.FailoverEvent{{From: "NO_ECHO", To: "backup"}}
		}
	})
	if got := f.compare(t, "ci-a", 200); got.Pairs[0].Candidate.Status != "failover" || got.Matched != 2 {
		t.Fatal(got)
	}
}

func TestComparisonHistory(t *testing.T) {
	f := comparisonTest(t, 3, nil)
	if got := f.compare(t, "ci-a", 200); got.Status != "ready_for_review" {
		t.Fatal(got)
	}
	var e storage.Experiment
	if err := json.Unmarshal([]byte(experimentJSON), &e); err != nil {
		t.Fatal(err)
	}
	e.Source = "comparison"
	e.Runs = nil
	e.Comparison = &f.plan
	e.Decision = "accepted"
	submit := func(want int) {
		t.Helper()
		data, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		w := outcomeRequest(f.h, "POST", experimentsURL, "ci-a", string(data))
		if w.Code != want {
			t.Fatalf("got %d want %d: %.150s", w.Code, want, w.Body.String())
		}
	}
	e.CandidateRevision = "other"
	submit(400)
	e.CandidateRevision = "r2"
	submit(201)
	// Later session reuse cannot rewrite the decision.
	ref := f.plan.Pairs[0].Candidate
	if err := f.db.SaveSession(storage.SessionRecord{ID: "a:" + ref.ExecutionID, State: "completed", StartTime: ref.StartTime.Add(time.Hour), Metadata: map[string]string{"client": "a"}}); err != nil {
		t.Fatal(err)
	}
	submit(200)
	e.ExperimentID = "later"
	submit(409)
	e.Decision = "held"
	submit(201)
	w := outcomeRequest(f.h, "GET", historyURL, "ci-a", "")
	var page storage.ExperimentPage
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Experiments) != 2 ||
		page.Experiments[0].Report.Status != "incomplete" || page.Experiments[1].Report.Matched != 3 {
		t.Fatalf("%.400s", w.Body.String())
	}
}

func TestComparisonCostCoverage(t *testing.T) {
	f := comparisonTest(t, 3, func(n int, side string, _ *storage.SessionRecord, o *storage.TaskOutcome) {
		if side == "a" {
			o.Status = "failed"
			o.FailureCode = "test_failure"
		} else {
			*o.CostUSDMicros = 0
		}
	})
	got := f.compare(t, "ci-a", 200)
	if got.Baseline.CostPerSuccess != nil || got.Candidate.CostPerSuccess == nil || *got.Candidate.CostPerSuccess != 0 || got.Wins != 3 {
		t.Fatal(got)
	}
}

func TestComparisonMeasuresTaskTimeWithoutSessionIdleTimeout(t *testing.T) {
	f := comparisonTest(t, 3, func(_ int, _ string, s *storage.SessionRecord, _ *storage.TaskOutcome) {
		s.DurationMs += 300000
	})
	got := f.compare(t, "ci-a", 200)
	if got.Matched != 3 || *got.Baseline.P95MS != 300 || *got.Candidate.P95MS != 150 {
		t.Fatal(got)
	}
}

func TestComparisonNoSuccessfulRuns(t *testing.T) {
	f := comparisonTest(t, 3, func(_ int, _ string, _ *storage.SessionRecord, o *storage.TaskOutcome) {
		o.Status = "failed"
		o.FailureCode = "test_failure"
	})
	if got := f.compare(t, "ci-a", 200); got.Status != "no_success" {
		t.Fatal(got)
	}
}

func TestComparisonPartialCost(t *testing.T) {
	f := comparisonTest(t, 3, func(n int, side string, _ *storage.SessionRecord, o *storage.TaskOutcome) {
		if side == "b" && n == 1 {
			o.CostUSDMicros = nil
		}
	})
	got := f.compare(t, "ci-a", 200)
	if got.Matched != 3 || got.CostChange != nil || got.Candidate.CostKnown != 2 || got.Candidate.CostPerSuccess != nil {
		t.Fatal(got)
	}
}

func TestComparisonInvalidTrial(t *testing.T) {
	h := outcomeTestHandler(experimentDB(t))
	trial := `{"workload_sha256":"` + strings.Repeat("a", 64) + `","repeat":1,"budget":{"max_requests":2,"max_duration_ms":20},"elapsed_ms":10,"isolation":"passed","enforcement":"passed"}`
	for _, edit := range [][2]string{
		{`"max_requests":2`, `"max_requests":0`},
		{`"repeat":1`, `"repeat":0`},
		{`"elapsed_ms":10`, `"elapsed_ms":null`},
		{`"isolation":"passed"`, `"isolation":"unknown"`},
		{`"enforcement":"passed"`, `"enforcement":"NO_ECHO"`},
		{"aaaa", "bbbbxxxx"},
	} {
		body := strings.TrimSuffix(outcomeJSON, "}") + `,"trial":` + strings.Replace(trial, edit[0], edit[1], 1) + "}"
		w := outcomeRequest(h, "POST", outcomeURL, "ci-a", body)
		if w.Code != 400 || strings.Contains(w.Body.String(), "NO_ECHO") {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestComparisonDisqualifiedArchive(t *testing.T) {
	f := comparisonTest(t, 3, func(n int, side string, _ *storage.SessionRecord, o *storage.TaskOutcome) {
		if n == 2 && side == "b" {
			o.Trial.Enforcement = "weaker"
		}
	})
	var e storage.Experiment
	if err := json.Unmarshal([]byte(experimentJSON), &e); err != nil {
		t.Fatal(err)
	}
	e.Source, e.Runs, e.Comparison = "comparison", nil, &f.plan
	e.BaselineRevision, e.CandidateRevision = f.plan.Baseline.Model, f.plan.Candidate.Model
	for _, tc := range []struct {
		decision string
		want     int
	}{{"accepted", 409}, {"rejected", 201}} {
		e.Decision = tc.decision
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		w := outcomeRequest(f.h, "POST", experimentsURL, "ci-a", string(body))
		if w.Code != tc.want || (w.Code == 201 && !strings.Contains(w.Body.String(), `"status":"disqualified"`)) {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestComparisonTailLatency(t *testing.T) {
	f := comparisonTest(t, 20, func(n int, side string, _ *storage.SessionRecord, o *storage.TaskOutcome) {
		o.Trial.ElapsedMS = int64(21 - n)
		if n == 1 && side == "b" {
			o.Trial.ElapsedMS = 999
		}
	})
	got := f.compare(t, "ci-a", 200)
	if got.Matched != 20 || *got.Candidate.P95MS != 19 || *got.Baseline.P95MS != 19 {
		t.Fatalf("incorrect nearest-rank timing: %+v", got)
	}
}
