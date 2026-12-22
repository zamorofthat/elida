package control

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/storage"
)

const experimentsURL = "/control/experiments"
const historyURL = experimentsURL + "?problem_id=spill"
const experimentJSON = `{
 "experiment_id":"try1","problem_id":"spill","source":"outcomes",
 "baseline_revision":"r1","candidate_revision":"r2",
 "workload_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
 "change":"Reserve capacity","hypothesis":"Peer pressure causes switches",
 "expected_effect":"Reduce switches","selection_criteria":"Both tests pass",
 "decision":"rejected","reason":"Candidate failed",
 "runs":{"baseline":{"execution_id":"run","start_time":"2026-01-01T00:00:00Z"},
 "candidate":{"execution_id":"next","start_time":"2026-01-01T00:00:00Z"}}}`

func experimentDB(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedAttempts(t *testing.T, db *storage.SQLiteStore, edits ...string) {
	t.Helper()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	outcomeSession(t, db, "a", start)
	if err := db.SaveSession(storage.SessionRecord{ID: "a:next", State: "completed", StartTime: start, EndTime: start.Add(time.Second), Metadata: map[string]string{"client": "a"}}); err != nil {
		t.Fatal(err)
	}
	h := outcomeTestHandler(db)
	candidate := strings.NewReplacer(
		`"run"`, `"next"`, `"r1"`, `"r2"`,
		`"status":"passed"`, `"status":"failed","failure_code":"test_failure"`,
	).Replace(outcomeJSON)
	for _, body := range []string{outcomeJSON, strings.NewReplacer(edits...).Replace(candidate)} {
		if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", body); w.Code != 201 {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestExperimentRequiresComparableRuns(t *testing.T) {
	for _, field := range []string{"task_id", "evaluator_version"} {
		t.Run(field, func(t *testing.T) {
			db := experimentDB(t)
			seedAttempts(t, db, `"`+field+`":"`, `"`+field+`":"different-`)
			if w := outcomeRequest(outcomeTestHandler(db), "POST", experimentsURL, "ci-a", experimentJSON); w.Code != 409 {
				t.Fatalf("linked mismatched %s: %d", field, w.Code)
			}
		})
	}
}

func TestExperimentHistory(t *testing.T) {
	db := experimentDB(t)
	h := outcomeTestHandler(db)
	post := func(key, body string, want int) {
		t.Helper()
		w := outcomeRequest(h, "POST", experimentsURL, key, body)
		if w.Code != want || strings.Contains(w.Body.String(), "NO_ECHO") {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	post("ci-a", experimentJSON, 409)
	seedAttempts(t, db)
	for _, key := range []string{"ci-b", "review-a"} {
		post(key, experimentJSON, 409)
	}
	for _, c := range [][2]string{{"2026", "2025"}, {`"r2"`, `"r3"`}} {
		post("ci-a", strings.Replace(experimentJSON, c[0], c[1], 1), 409)
	}
	offset := strings.ReplaceAll(experimentJSON, "2026-01-01T00:00:00Z", "2025-12-31T19:00:00-05:00")
	post("ci-a", offset, 201)
	post("ci-a", experimentJSON, 200)
	post("ci-a", strings.Replace(experimentJSON, "rejected", "accepted", 1), 409)
	post("ci-a", strings.Replace(experimentJSON, "try1", "try2", 1), 201)
	post("ci-a", strings.NewReplacer("try1", "try3", "spill", "other").Replace(experimentJSON), 201)
	// Changing the live session must never rebind a historical attempt.
	outcomeSession(t, db, "a", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	post("ci-a", experimentJSON, 200)
	for _, tc := range []struct{ key, query, id, next string }{
		{"ci-a", "&limit=1", "try2", "try2"}, {"ci-a", "&before=try2", "try1", ""},
		{"ci-b", "", "", ""}, {"review-a", "", "", ""}, {"ci-a", "&before=try3", "", ""},
	} {
		w := outcomeRequest(h, "GET", historyURL+tc.query, tc.key, "")
		var page struct {
			Experiments []struct {
				ID string `json:"experiment_id"`
			}
			Next string `json:"next_before"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "NO_ECHO") || page.Next != tc.next {
			t.Fatal(w.Code, w.Body)
		}
		if tc.id == "" {
			if len(page.Experiments) != 0 || strings.Contains(w.Body.String(), "test_failure") {
				t.Fatal(w.Body)
			}
		} else if len(page.Experiments) != 1 || page.Experiments[0].ID != tc.id || !strings.Contains(w.Body.String(), `"test_failure"`) || !strings.Contains(w.Body.String(), `"rejected"`) {
			t.Fatal(w.Body)
		}
	}
}

func TestExperimentValidation(t *testing.T) {
	h := outcomeTestHandler(experimentDB(t))
	for _, tc := range []struct {
		method, path, key, body string
		code                    int
	}{
		{"GET", historyURL, "", "", 401}, {"POST", experimentsURL, "admin", experimentJSON, 401},
		{"DELETE", experimentsURL, "ci-a", "", 405}, {"GET", experimentsURL, "ci-a", "", 400},
		{"GET", historyURL + "&problem_id=two", "ci-a", "", 400}, {"GET", historyURL + "&client=b", "ci-a", "", 400},
		{"GET", historyURL + "&limit=51", "ci-a", "", 400}, {"GET", historyURL + "&before=..%2Ffoo", "ci-a", "", 400},
		{"POST", experimentsURL, "ci-a", strings.Repeat(" ", 32769) + experimentJSON, 413},
	} {
		if w := outcomeRequest(h, tc.method, tc.path, tc.key, tc.body); w.Code != tc.code {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
	}
	for _, c := range [][2]string{
		{`"runs":`, `"client":"b","runs":`}, {`"runs":`, `"prompt":"NO_ECHO","runs":`},
		{"rejected", "pending"}, {"try1", "../file"}, {"r2", "r1"}, {"aaaa", "zzzz"},
		{"next", "run"}, {"outcomes", "kv_replay"}, {"Candidate failed", `secret\nNO_ECHO`},
	} {
		w := outcomeRequest(h, "POST", experimentsURL, "ci-a", strings.Replace(experimentJSON, c[0], c[1], 1))
		if w.Code != 400 || strings.Contains(w.Body.String(), "NO_ECHO") {
			t.Errorf("change %v: %d %s", c, w.Code, w.Body)
		}
	}
}

func TestExperimentKVReplay(t *testing.T) {
	h := outcomeTestHandler(experimentDB(t))
	var report storage.Experiment
	if err := json.Unmarshal([]byte(experimentJSON), &report); err != nil {
		t.Fatal(err)
	}
	report.Source, report.Runs, report.Decision = "kv_replay", nil, "held"
	report.BaselineRevision, report.CandidateRevision = strings.Repeat("a", 40), strings.Repeat("b", 40)
	report.KV = &storage.KVReplay{Rate: 160, EvidenceSHA256: strings.Repeat("c", 64)}
	for _, stage := range []string{"primary", "preflight", "fixed"} {
		for _, driver := range []string{"native", "aiperf"} {
			if stage == "primary" && driver == "aiperf" {
				continue
			}
			rounds := 4
			if stage == "preflight" {
				rounds = 1
			}
			valid := rounds
			group := storage.KVGroup{Stage: stage, Driver: driver, ValidRounds: &valid}
			if stage != "primary" {
				group.Late = new(int)
			}
			for n := 1; n <= rounds; n++ {
				for _, build := range []string{"A", "B"} {
					for _, profile := range []string{"baseline", "prefix"} {
						trial := storage.KVTrial{Round: n, Build: build, Profile: profile, Requests: 640, Switches: new(int), UncachedTokens: new(int64), P50MS: 1, P95MS: 2, RPS: 155}
						if stage != "primary" {
							trial.Late = new(int)
						}
						group.Trials = append(group.Trials, trial)
					}
				}
			}
			report.KV.Groups = append(report.KV.Groups, group)
		}
	}
	last := &report.KV.Groups[4]
	*last.ValidRounds = 3
	*last.Late = 11
	*last.Trials[0].Late = 11
	post := func(want int) {
		t.Helper()
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		w := outcomeRequest(h, "POST", experimentsURL, "ci-a", string(data))
		if w.Code != want {
			t.Fatalf("got %d want %d: %.120s", w.Code, want, w.Body.String())
		}
	}
	post(201)
	report.Decision = "accepted"
	post(400)
	report.Decision = "held"
	*last.ValidRounds = 4
	post(400)
	*last.ValidRounds = 3
	*last.Trials[0].Late = 0
	post(400)
	*last.Trials[0].Late = 11
	last.Trials[0].Switches = nil
	post(400)
	last.Trials[0] = last.Trials[1]
	post(400)
	report.KV.Groups = report.KV.Groups[:4]
	post(400)
}
