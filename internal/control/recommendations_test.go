package control

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/storage"
)

const proposalsURL = "/control/recommendations"
const reviewURL = proposalsURL + "/review"

func reviewHandler(db *storage.SQLiteStore) *Handler {
	return New(nil, nil, WithAuth("admin"), WithHistory(db), WithOutcomeReporters([]config.OutcomeReporter{
		{Client: "a", Name: "ci", Key: "ci-a", Reviewer: "owner", ReviewerKey: "reviewer-a"},
		{Client: "b", Name: "ci", Key: "ci-b", Reviewer: "owner", ReviewerKey: "reviewer-b"},
		{Client: "a", Name: "other", Key: "ci-other", Reviewer: "other", ReviewerKey: "reviewer-other"},
	}))
}

func recommendationCall(t *testing.T, h *Handler, method, path, key string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := outcomeRequest(h, method, path, key, string(data))
	if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "NO_ECHO") || strings.Contains(w.Body.String(), "reviewer-a") {
		t.Fatalf("%s %s got %d want %d: %.230s", method, path, w.Code, want, w.Body.String())
	}
	return w
}

func archiveComparison(t *testing.T, f comparisonFixture, id, decision string) storage.Citation {
	t.Helper()
	var experiment storage.Experiment
	if err := json.Unmarshal([]byte(experimentJSON), &experiment); err != nil {
		t.Fatal(err)
	}
	experiment.ExperimentID = id
	experiment.Source = "comparison"
	experiment.Runs = nil
	experiment.Comparison = &f.plan
	experiment.Decision = decision
	w := recommendationCall(t, f.h, "POST", experimentsURL, "ci-a", experiment, 201)
	var view storage.ExperimentView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	return storage.Citation{ExperimentID: id, RecordedAt: view.RecordedAt}
}

func proposalFixture(t *testing.T) (comparisonFixture, storage.Recommendation) {
	t.Helper()
	f := comparisonTest(t, 3, nil)
	f.h = reviewHandler(f.db)
	proposed := storage.Recommendation{
		ProposalID: "prop1", ProblemID: "spill", Optimizer: "local-v1", Objective: "latency",
		RollbackRevision: "r1", CandidateRevision: "r2", Evidence: archiveComparison(t, f, "original", "accepted"),
	}
	return f, proposed
}

func submittedProposal(t *testing.T, f comparisonFixture, proposal storage.Recommendation) storage.ReviewRequest {
	t.Helper()
	w := recommendationCall(t, f.h, "POST", proposalsURL, "ci-a", proposal, 201)
	var v storage.RecommendationView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Status != "pending" || v.SubmittedAt.IsZero() {
		t.Fatal(w.Body)
	}
	return storage.ReviewRequest{ProposalID: proposal.ProposalID, SubmittedAt: v.SubmittedAt, Action: "approve_canary", Percent: 5, Comparison: &proposal.Evidence}
}

func TestRecommendationScopesAndValidation(t *testing.T) {
	f, p := proposalFixture(t)
	call := func(h *Handler, method, path, key string, body any, code int) {
		t.Helper()
		recommendationCall(t, h, method, path, key, body, code)
	}
	call(outcomeTestHandler(f.db), "POST", proposalsURL, "ci-a", p, 403)
	for _, key := range []string{"admin", "", "reviewer-a"} {
		call(f.h, "POST", proposalsURL, key, p, 401)
	}
	call(f.h, "POST", proposalsURL, "ci-b", p, 409)
	call(f.h, "POST", proposalsURL, "ci-other", p, 409)
	call(f.h, "GET", proposalsURL, "ci-a", nil, 400)
	call(f.h, "GET", proposalsURL+"?proposal_id=prop1&client=b", "ci-a", nil, 400)
	for _, change := range []func(*storage.Recommendation){
		func(p *storage.Recommendation) { p.RollbackRevision = "" },
		func(p *storage.Recommendation) { p.RollbackRevision = p.CandidateRevision },
		func(p *storage.Recommendation) { p.Objective = "promote" },
		func(p *storage.Recommendation) { p.Optimizer = "run NO_ECHO" },
		func(p *storage.Recommendation) { p.Evidence = storage.Citation{} },
	} {
		bad := p
		change(&bad)
		call(f.h, "POST", proposalsURL, "ci-a", bad, 400)
	}
	bad := p
	bad.ProblemID = "other"
	call(f.h, "POST", proposalsURL, "ci-a", bad, 409)
	bad = p
	bad.Evidence.RecordedAt = bad.Evidence.RecordedAt.Add(time.Second)
	call(f.h, "POST", proposalsURL, "ci-a", bad, 409)
	a := submittedProposal(t, f, p)
	call(f.h, "POST", proposalsURL, "ci-a", p, 200)
	bad = p
	bad.CandidateRevision = "new"
	call(f.h, "POST", proposalsURL, "ci-a", bad, 409)
	for _, key := range []string{"ci-a", "admin", ""} {
		call(f.h, "POST", reviewURL, key, a, 401)
	}
	for _, key := range []string{"reviewer-b", "reviewer-other"} {
		call(f.h, "POST", reviewURL, key, a, 404)
		call(f.h, "GET", proposalsURL+"?proposal_id=prop1", key, nil, 404)
	}
	call(f.h, "GET", proposalsURL+"?proposal_id=prop1", "reviewer-a", nil, 200)
	call(f.h, "GET", historyURL, "reviewer-a", nil, 200)
	call(f.h, "POST", experimentsURL, "reviewer-a", a, 401)
	call(f.h, "POST", outcomeURL, "reviewer-a", a, 401)
	for _, percent := range []int{0, 6, 100} {
		bad := a
		bad.Percent = percent
		call(f.h, "POST", reviewURL, "reviewer-a", bad, 400)
	}
	stale := a
	stale.SubmittedAt = stale.SubmittedAt.Add(-time.Second)
	call(f.h, "POST", reviewURL, "reviewer-a", stale, 409)
	reject := a
	reject.Action, reject.Percent, reject.Comparison = "reject", 0, nil
	call(f.h, "POST", reviewURL, "reviewer-a", reject, 200)
	call(f.h, "POST", reviewURL, "reviewer-a", reject, 200)
	call(f.h, "POST", reviewURL, "reviewer-a", a, 409)
}

// Record fresh attempts using the same matched plan after approval.
func freshComparison(t *testing.T, f comparisonFixture, prefix string, change func(*storage.TaskOutcome)) comparisonFixture {
	t.Helper()
	f.plan.Pairs = append([]storage.ComparisonPair{}, f.plan.Pairs...)
	for i, pair := range f.plan.Pairs {
		for _, ref := range []**storage.RunReference{&pair.Baseline, &pair.Candidate} {
			old := *ref
			run, _, err := f.db.Outcome(t.Context(), "a", "ci", old.ExecutionID, old.StartTime, nil)
			if err != nil {
				t.Fatal(err)
			}
			if change != nil && run.Outcome.Model == "m2" {
				change(run.Outcome)
			}
			start := time.Now().UTC()
			id := prefix + old.ExecutionID
			err = f.db.SaveSession(storage.SessionRecord{ID: "a:" + id, State: "completed", StartTime: start, EndTime: start, RequestCount: 1, Metadata: map[string]string{"client": "a"}})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = f.db.Outcome(t.Context(), "a", "ci", id, start, run.Outcome)
			if err != nil {
				t.Fatal(err)
			}
			*ref = &storage.RunReference{ExecutionID: id, StartTime: start}
		}
		f.plan.Pairs[i] = pair
	}
	return f
}

func followupComparison(t *testing.T, f comparisonFixture, fail bool) storage.Citation {
	t.Helper()
	var change func(*storage.TaskOutcome)
	if fail {
		change = func(o *storage.TaskOutcome) {
			o.Status, o.FailureCode = "failed", "test_failure"
		}
	}
	f = freshComparison(t, f, "second-", change)
	if fail {
		return archiveComparison(t, f, "regressed", "rejected")
	}
	return archiveComparison(t, f, "verified", "accepted")
}

func TestRecommendationCanary(t *testing.T) {
	for _, want := range []string{"verified", "rollback_required"} {
		t.Run(want, func(t *testing.T) {
			f, p := proposalFixture(t)
			a := submittedProposal(t, f, p)
			review := func(action storage.ReviewRequest, code int) storage.RecommendationView {
				t.Helper()
				w := recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", action, code)
				var v storage.RecommendationView
				if code == 200 {
					if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
						t.Fatal(err)
					}
				}
				return v
			}
			check := a
			check.Action = "check_canary"
			review(check, 409)
			held := archiveComparison(t, f, "held", "held")
			bad := a
			bad.Comparison = &held
			review(bad, 409)
			// A more recent hold must block approval from stale positive evidence.
			review(a, 409)
			oldPass := archiveComparison(t, f, "old-pass", "accepted")
			bad.Comparison = &oldPass
			review(bad, 409)
			f = freshComparison(t, f, "new-", nil)
			latest := archiveComparison(t, f, "approved", "accepted")
			a.Comparison = &latest
			if v := review(a, 200); v.Status != "canary_approved" || v.Review.Reviewer != "owner" {
				t.Fatal(v)
			}
			review(a, 200)
			review(check, 409)
			// Re-archiving old executions after approval cannot qualify a canary.
			recycled := archiveComparison(t, f, "again", "accepted")
			check.Comparison = &recycled
			review(check, 409)
			after := followupComparison(t, f, want == "rollback_required")
			check.Comparison = &after
			if v := review(check, 200); v.Status != want || v.FollowUp == nil {
				t.Fatal(v)
			}
			review(check, 200)
			w := recommendationCall(t, f.h, "GET", proposalsURL+"?proposal_id=prop1", "ci-a", nil, 200)
			if !strings.Contains(w.Body.String(), `"status":"`+want+`"`) {
				t.Fatal(w.Body)
			}
		})
	}
}

func TestRecommendationObjectiveAndRollback(t *testing.T) {
	f, p := proposalFixture(t)
	p.Objective = "success"
	request := submittedProposal(t, f, p)
	// A faster candidate with the same pass count does not show a task win.
	recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", request, 409)
	p.ProposalID, p.Objective, p.CandidateRevision = "prop2", "latency", "r3"
	request = submittedProposal(t, f, p)
	recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", request, 409)
}

func TestRecommendationCanaryStopOrOverrun(t *testing.T) {
	for _, action := range []string{"stop", "check_canary"} {
		t.Run(action, func(t *testing.T) {
			f, p := proposalFixture(t)
			a := submittedProposal(t, f, p)
			a.Percent = 1
			recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 200)
			a.Action = action
			if action == "stop" {
				a.Percent, a.Comparison = 0, nil
			} else {
				after := followupComparison(t, f, false)
				a.Percent, a.Comparison = 2, &after
			}
			w := recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 200)
			if !strings.Contains(w.Body.String(), `"status":"rollback_required"`) {
				t.Fatal(w.Body)
			}
		})
	}
}

func TestRecommendationRecycledCanary(t *testing.T) {
	f, p := proposalFixture(t)
	a := submittedProposal(t, f, p)
	recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 200)
	good := freshComparison(t, f, "good-", nil)
	archiveComparison(t, good, "canary1", "accepted")
	failed := followupComparison(t, f, true)
	replay := archiveComparison(t, good, "canary1-again", "accepted")
	a.Action = "check_canary"
	a.Comparison = &replay
	recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 409)
	a.Comparison = &failed
	recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 409)
	// Superseded evidence must never prevent an explicit stop.
	a.Action, a.Comparison, a.Percent = "stop", nil, 0
	w := recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 200)
	if !strings.Contains(w.Body.String(), `"status":"rollback_required"`) {
		t.Fatal(w.Body)
	}
}

func TestRecommendationAcceptedMissSupersedesEarlierWin(t *testing.T) {
	f, p := proposalFixture(t)
	a := submittedProposal(t, f, p)
	slower := freshComparison(t, f, "slower-", func(o *storage.TaskOutcome) { o.Trial.ElapsedMS = 900 })
	archiveComparison(t, slower, "slower", "accepted")
	replayed := archiveComparison(t, f, "same-executions", "accepted")
	a.Comparison = &replayed
	recommendationCall(t, f.h, "POST", reviewURL, "reviewer-a", a, 409)
}
