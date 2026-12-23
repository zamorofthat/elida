package control

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
	"elida/internal/storage"
)

const outcomeURL = "/control/outcomes"
const getOutcome = outcomeURL + "?execution_id=run"
const outcomeJSON = `{"execution_id":"run","start_time":"2026-01-01T00:00:00Z","task_id":"t1","agent":"codex","agent_version":"1","model":"local/model","config_version":"r1","evaluator_version":"v1","status":"passed","cost_usd_micros":0,"retries":0}`

func outcomeTestHandler(db *storage.SQLiteStore) *Handler {
	return New(nil, nil, WithAuth("admin"), WithHistory(db), WithOutcomeReporters([]config.OutcomeReporter{
		{Client: "a", Name: "ci", Key: "ci-a"},
		{Client: "a", Name: "review", Key: "review-a"},
		{Client: "b", Name: "ci", Key: "ci-b"},
	}))
}

func outcomeRequest(h *Handler, method, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func outcomeSession(t *testing.T, db *storage.SQLiteStore, client string, start time.Time) {
	t.Helper()
	if err := db.SaveSession(storage.SessionRecord{
		ID: client + ":run", State: "completed", StartTime: start, EndTime: start.Add(time.Second),
		Metadata:        map[string]string{"client": client, "private": "NO_ECHO"},
		CapturedContent: []storage.CapturedRequest{{RequestBody: "NO_ECHO"}},
		TokensIn:        88, TokensOut: 4, DurationMs: 1000,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOutcomeAccessAndValidation(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := outcomeTestHandler(db)
	outcomeSession(t, db, "a", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		h                       *Handler
		method, path, key, body string
		code                    int
	}{
		{New(nil, nil, WithHistory(db)), "POST", outcomeURL, "", outcomeJSON, 403},
		{New(nil, nil, WithHistory(db), WithAuth("admin")), "POST", outcomeURL, "admin", outcomeJSON, 403},
		{outcomeTestHandler(nil), "GET", getOutcome, "ci-a", "", 503},
		{h, "GET", getOutcome, "", "", 401},
		{h, "POST", outcomeURL, "admin", outcomeJSON, 401},
		{h, "GET", "/control/stats", "ci-a", "", 401},
		{h, "GET", getOutcome, "ci-b", "", 404},
		{h, "POST", outcomeURL, "ci-b", outcomeJSON, 404},
		{h, "DELETE", getOutcome, "ci-a", "", 405},
		{h, "GET", outcomeURL, "ci-a", "", 400},
		{h, "POST", outcomeURL, "ci-a", strings.Repeat(" ", 8192) + outcomeJSON, 413},
		{h, "POST", outcomeURL, "ci-a", outcomeJSON + "{}", 400},
		{h, "POST", outcomeURL, "ci-a", strings.Replace(outcomeJSON, "2026", "2025", 1), 409},
	} {
		w := outcomeRequest(tc.h, tc.method, tc.path, tc.key, tc.body)
		if w.Code != tc.code {
			t.Errorf("%s %s got %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
	}
	for _, field := range []string{`"client":"b"`, `"prompt":"NO_ECHO"`, `"score":1.1`, `"failure_code":"test_failure"`, `"score":-0.1`} {
		body := strings.TrimSuffix(outcomeJSON, "}") + "," + field + "}"
		w := outcomeRequest(h, "POST", outcomeURL, "ci-a", body)
		if w.Code != 400 || strings.Contains(w.Body.String(), "NO_ECHO") {
			t.Errorf("accepted or reflected %s: %d", field, w.Code)
		}
	}
	for _, change := range [][2]string{
		{`"agent":"codex"`, `"agent":""`},
		{`"retries":0`, `"retries":-1`},
		{`"cost_usd_micros":0`, `"cost_usd_micros":-1`},
		{`"status":"passed"`, `"status":"failed","failure_code":"private data"`},
		{`"start_time":"2026-01-01T00:00:00Z"`, `"start_time":null`},
	} {
		w := outcomeRequest(h, "POST", outcomeURL, "ci-a", strings.Replace(outcomeJSON, change[0], change[1], 1))
		if w.Code != 400 {
			t.Errorf("accepted invalid %s", change[1])
		}
	}
	for _, val := range []string{"invalid", "failed", ""} {
		if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", strings.Replace(outcomeJSON, "passed", val, 1)); w.Code != 400 {
			t.Errorf("accepted %q without valid status and reason", val)
		}
	}
}

func TestOutcomeRequiresOwnedEndedSession(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := outcomeTestHandler(db)
	for _, tc := range []struct{ client, state string }{{"a", "active"}, {"", "completed"}, {"b", "timeout"}} {
		if err := db.SaveSession(storage.SessionRecord{ID: "a:run", State: tc.state, StartTime: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Metadata: map[string]string{"client": tc.client}}); err != nil {
			t.Fatal(err)
		}
		if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON); w.Code != 404 {
			t.Errorf("accepted ineligible session %+v: %d", tc, w.Code)
		}
	}
}

func TestOutcomeIsolationAndLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	h := outcomeTestHandler(db)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, client := range []string{"a", "b"} {
		outcomeSession(t, db, client, start)
	}
	statuses := make(chan int, 10)
	for range cap(statuses) {
		go func() { statuses <- outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON).Code }()
	}
	created := 0
	for range cap(statuses) {
		switch code := <-statuses; code {
		case 201:
			created++
		case 200:
		default:
			t.Fatalf("concurrent report: %d", code)
		}
	}
	if created != 1 {
		t.Fatalf("created %d results", created)
	}
	check := func(key, part string) string {
		t.Helper()
		w := outcomeRequest(h, "GET", getOutcome, key, "")
		s := w.Body.String()
		if w.Code != 200 || !strings.Contains(s, part) || strings.Contains(s, "NO_ECHO") || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected result %d %q", w.Code, s)
		}
		return s
	}
	saved := check("ci-a", `"cost_usd_micros":0`)
	for _, key := range []string{"review-a", "ci-b"} {
		check(key, `"outcome":null`)
		if w := outcomeRequest(h, "POST", outcomeURL, key, strings.Replace(outcomeJSON, "passed", "inconclusive", 1)); w.Code != 201 {
			t.Fatalf("independent report: %d", w.Code)
		}
	}
	// The same instant can be saved with a different UTC offset after a restart.
	outcomeSession(t, db, "a", start.In(time.FixedZone("CET", 3600)))
	check("ci-a", `"cost_usd_micros":0`)
	outcomeSession(t, db, "a", start)
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	h = outcomeTestHandler(db)
	if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", strings.Replace(outcomeJSON, "passed", "inconclusive", 1)); w.Code != 409 {
		t.Fatalf("conflicting retry: %d", w.Code)
	}
	if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON); w.Code != 200 || w.Body.String() != saved {
		t.Fatal("retry changed original result")
	}
	outcomeSession(t, db, "a", start.Add(time.Nanosecond))
	check("ci-a", `"outcome":null`)
	if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON); w.Code != 409 {
		t.Fatal("late write attached to a newer run")
	}
	fresh := strings.Replace(outcomeJSON, "00Z", "00.000000001Z", 1)
	if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", fresh); w.Code != 201 {
		t.Fatalf("new run: %d", w.Code)
	}
	if _, err := db.SweepRetention(t.Context(), storage.RetentionPolicy{HistoryDays: 1}); err != nil {
		t.Fatal(err)
	}
	if w := outcomeRequest(h, "GET", getOutcome, "ci-a", ""); w.Code != 404 {
		t.Fatal("expired outcome remains accessible")
	}
	outcomeSession(t, db, "b", start)
	check("ci-b", `"outcome":null`)
}

type unavailableLiveSessions struct{ *session.MemoryStore }

func (unavailableLiveSessions) GetContext(context.Context, string) (*session.Session, error) {
	return nil, context.DeadlineExceeded
}

func TestOutcomeLiveStoreUnavailable(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	outcomeSession(t, db, "a", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	h := New(unavailableLiveSessions{session.NewMemoryStore()}, nil, WithHistory(db), WithAuth("admin"),
		WithOutcomeReporters([]config.OutcomeReporter{{Client: "a", Name: "ci", Key: "ci-a"}}))
	if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON); w.Code != 503 {
		t.Fatalf("unverified outcome returned %d", w.Code)
	}
}

func TestOutcomeResumeInvalidatesHistoryBeforeEviction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	live := session.NewMemoryStore()
	manager := session.NewManager(live, time.Minute)
	h := New(live, manager, WithHistory(db), WithAuth("admin"),
		WithOutcomeReporters([]config.OutcomeReporter{{Client: "a", Name: "ci", Key: "ci-a"}}))
	sess := session.NewSession("a:run", "backend", "client")
	sess.StartTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sess.SetMetadata("client", "a")
	sess.Kill()
	live.Put(sess)
	rec := storage.SessionRecord{ID: sess.ID, State: "killed", StartTime: sess.StartTime, EndTime: *sess.EndTime,
		Metadata: map[string]string{"client": "a"}}
	if err = db.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON); w.Code != 201 {
		t.Fatal(w.Code)
	}
	if w := outcomeRequest(h, "POST", "/control/sessions/a:run/resume", "admin", ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	// Simulate restart before the next session-end callback.
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	// If persistence fails, resume must not make the live session active.
	sess.Kill()
	if w := outcomeRequest(h, "POST", "/control/sessions/a:run/resume", "admin", ""); w.Code != 503 || sess.IsActive() {
		t.Fatalf("resume with closed history returned %d, active=%v", w.Code, sess.IsActive())
	}
	db, err = storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h = outcomeTestHandler(db)
	check := func() {
		t.Helper()
		if w := outcomeRequest(h, "GET", getOutcome, "ci-a", ""); w.Code != 404 {
			t.Fatal(w.Code)
		}
		if w := outcomeRequest(h, "POST", outcomeURL, "ci-a", outcomeJSON); w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
	check()
	// A late save of the original ending must not restore eligibility.
	if err = db.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	check()
	outcomeSession(t, db, "a", sess.StartTime.Add(time.Hour))
	if w := outcomeRequest(h, "GET", getOutcome, "ci-a", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":null`) {
		t.Fatal(w.Code)
	}
}
