package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/policy"
	"elida/internal/session"
)

func blockedHistory(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.DB().Exec("CREATE TRIGGER unavailable BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT, 'unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestPendingEndingPreservesOrderAndBlocksResume(t *testing.T) {
	db, path := blockedHistory(t)
	now := time.Now()
	rec := SessionRecord{ID: "reused", StartTime: now, EndTime: now.Add(time.Second), State: "killed", Metadata: map[string]string{"client": "first"},
		Violations: []Violation{{RuleName: "first", MatchedText: "[REDACTED]"}}}
	if _, err := db.SaveSessionEnd(rec, nil, nil); err == nil {
		t.Fatal("write failure was hidden")
	}
	view := db.WithLiveSessions(session.NewMemoryStore())
	if err := view.MarkResumed(t.Context(), rec.ID, now); !errors.Is(err, errHistoryPending) {
		t.Fatalf("stale resume accepted: %v", err)
	}
	rec.Metadata["client"] = "second"
	rec.Violations[0].MatchedText = "changed"
	newer := SessionRecord{ID: rec.ID, StartTime: now.Add(time.Minute), EndTime: now.Add(2 * time.Minute), State: "completed", TokensIn: 9}
	if err := db.SaveSession(newer); !errors.Is(err, errHistoryPending) {
		t.Fatalf("flagged save overtook pending ending: %v", err)
	}
	if _, err := db.SaveSessionEnd(newer, nil, nil); err == nil {
		t.Fatal("second ending overtook first")
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, openErr := NewSQLiteStore(path)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer reopened.Close()
	saved, err := reopened.GetSession(rec.ID)
	if err != nil || saved == nil || !saved.StartTime.Equal(newer.StartTime) || saved.TokensIn != 9 || len(saved.Violations) != 1 || saved.Violations[0].MatchedText != "[REDACTED]" {
		t.Fatalf("unexpected history after final flush: %+v %v", saved, err)
	}
	events, err := reopened.ListEvents(ListEventsOptions{SessionID: rec.ID, Type: EventViolationDetected})
	if err != nil || len(events) != 1 {
		t.Fatalf("violation events: %+v %v", events, err)
	}
	var info ViolationDetectedData
	if err := json.Unmarshal(events[0].Data, &info); err != nil || info.MatchedText != "[REDACTED]" {
		t.Fatal("queued event changed")
	}
}

func TestSessionEndQueueAccountsForOverflowAndShutdown(t *testing.T) {
	db, _ := blockedHistory(t)
	for i := 0; i < maxPendingEndings+1; i++ {
		if _, err := db.SaveSessionEnd(SessionRecord{ID: fmt.Sprint(i)}, nil, nil); err == nil {
			t.Fatal("unavailable store reported success")
		}
	}
	stats := db.HistoryStats()
	if stats.Pending != maxPendingEndings || stats.Dropped != 1 || stats.PendingBytes <= 0 || stats.PendingBytes > maxPendingBytes || !stats.Degraded {
		t.Fatalf("buffer escaped its bounds: %+v", stats)
	}
	if err := db.Close(); err == nil {
		t.Fatal("close concealed an undrained queue")
	}
	stats = db.HistoryStats()
	if stats.Dropped != maxPendingEndings+1 || stats.Pending != 0 || stats.PendingBytes != 0 {
		t.Fatalf("unaccounted records on shutdown: %+v", stats)
	}
}

func TestOversizeFailureRecoversOnNextWrite(t *testing.T) {
	db, _ := blockedHistory(t)
	rec := SessionRecord{ID: "large", CapturedContent: []CapturedRequest{{RequestBody: strings.Repeat("x", maxPendingBytes)}}}
	if _, err := db.SaveSessionEnd(rec, nil, nil); err == nil {
		t.Fatal("oversized failure was hidden")
	}
	if st := db.HistoryStats(); st.Dropped != 1 || st.PendingBytes != 0 || st.Pending != 0 {
		t.Fatalf("oversize retained: %+v", st)
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveSessionEnd(SessionRecord{ID: "small", EndTime: time.Now()}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if st := db.HistoryStats(); st.Degraded || st.Dropped != 1 || st.Recovered != 0 {
		t.Fatalf("stale readiness after successful write: %+v", st)
	}
}

func TestBadEndingDoesNotBlockOtherSessions(t *testing.T) {
	db, path := blockedHistory(t)
	for _, id := range []string{"pending", "also-pending"} {
		if _, err := db.SaveSessionEnd(SessionRecord{ID: id, EndTime: time.Now()}, nil, nil); err == nil {
			t.Fatal("write failure was hidden")
		}
	}
	if _, err := db.DB().Exec("DROP TRIGGER unavailable; CREATE TRIGGER broken BEFORE INSERT ON sessions WHEN NEW.id='pending' BEGIN SELECT RAISE(ABORT, 'unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveSessionEnd(SessionRecord{ID: "healthy", EndTime: time.Now()}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if st := db.HistoryStats(); !st.Degraded {
		t.Fatalf("pending ending was forgotten: %+v", st)
	}
	if err := db.Close(); err == nil {
		t.Fatal("failed ending missing at shutdown")
	}
	if st := db.HistoryStats(); st.Dropped != 1 || st.Recovered != 1 {
		t.Fatalf("one bad record blocked a healthy one: %+v", st)
	}
	after, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	for _, id := range []string{"also-pending", "healthy"} {
		if saved, readErr := after.GetSession(id); readErr != nil || saved == nil {
			t.Fatalf("missing %q, %v", id, readErr)
		}
	}
}

func TestAnomalyEncodingFailurePreservesHistory(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rec := SessionRecord{ID: "flagged", State: "flagged", StartTime: time.Now(), Violations: []Violation{{RuleName: "legacy"}}}
	if err = db.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	rec.Violations = []Violation{{RuleName: "invalid", Anomaly: &policy.AnomalyEvidence{Score: math.NaN()}}}
	if err = db.SaveSession(rec); err == nil {
		t.Fatal("invalid evidence silently replaced history")
	}
	saved, err := db.GetSession(rec.ID)
	if err != nil || saved == nil || len(saved.Violations) != 1 || saved.Violations[0].RuleName != "legacy" || saved.Violations[0].Anomaly != nil {
		t.Fatalf("prior finding lost: %+v, %v", saved, err)
	}
}

func TestResumedHistoryCarriesOnlyLatestAnomalyPerRule(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "resume.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now().UTC().Truncate(time.Microsecond)
	finding := func(id string, at time.Time) Violation {
		return Violation{RuleName: "burst", EventID: id, Timestamp: at, Anomaly: &policy.AnomalyEvidence{DetectedAt: at, Score: 0.61}}
	}
	first := finding("prior", start.Add(-time.Minute))
	record := SessionRecord{ID: "reuse", State: "killed", StartTime: start.Add(-time.Hour), EndTime: first.Timestamp, Violations: []Violation{first}}
	if err = db.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	original := finding("on-kill", start.Add(time.Second))
	record.StartTime = start
	record.EndTime = start.Add(2 * time.Second)
	record.Violations = []Violation{original}
	if _, err = db.SaveSessionEnd(record, nil, nil); err != nil {
		t.Fatal(err)
	}
	record.Metadata = map[string]string{"resumed": "true"}
	record.State = "flagged"
	record.Violations = nil
	check := func(want string) {
		t.Helper()
		if saveErr := db.SaveSession(record); saveErr != nil {
			t.Fatal(saveErr)
		}
		row, getErr := db.GetSession(record.ID)
		if getErr != nil || row == nil || len(row.Violations) != 2 || row.Violations[0].EventID != "prior" || row.Violations[1].EventID != want || row.Violations[1].Anomaly == nil {
			t.Fatalf("want prior instance plus %s: %+v %v", want, row, getErr)
		}
	}
	check("on-kill")
	check("on-kill")
	record.Violations = []Violation{finding("new", start.Add(3*time.Second))}
	check("new")
	// A delayed update from before resume cannot roll back the finding.
	record.Violations = []Violation{original}
	check("new")
	record.Violations = nil
	check("new")
}

func TestLateKillPreservesResumedCompletion(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "endings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now().UTC()
	completed := SessionRecord{ID: "late", State: "completed", StartTime: start, EndTime: start.Add(3 * time.Second), RequestCount: 9, Metadata: map[string]string{"resumed": "true"}, Violations: []Violation{{RuleName: "resumed", EventID: "after", Timestamp: start.Add(2 * time.Second)}}}
	if _, err = db.SaveSessionEnd(completed, nil, nil); err != nil {
		t.Fatal(err)
	}
	killed := SessionRecord{ID: completed.ID, State: "killed", StartTime: start, EndTime: start.Add(time.Second), RequestCount: 2, Violations: []Violation{{RuleName: "burst", EventID: "before", Timestamp: start.Add(time.Millisecond), Anomaly: &policy.AnomalyEvidence{Score: 0.7}}}}
	if _, err = db.SaveSessionEnd(killed, nil, nil); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetSession(completed.ID)
	if err != nil || row == nil || row.State != completed.State || row.RequestCount != completed.RequestCount || !row.EndTime.Equal(completed.EndTime) {
		t.Fatalf("late kill replaced completion: %+v, %v", row, err)
	}
	if len(row.Violations) != 2 || row.Violations[0].EventID != "before" || row.Violations[1].EventID != "after" {
		t.Fatalf("missing findings: %+v", row.Violations)
	}
	for _, kind := range []EventType{EventSessionEnded, EventViolationDetected} {
		events, err := db.ListEvents(ListEventsOptions{SessionID: completed.ID, Type: kind})
		if err != nil || len(events) != 2 {
			t.Fatalf("got %d %s events, want two: %v", len(events), kind, err)
		}
	}
}

func TestResumedEvidenceInEitherSaveOrder(t *testing.T) {
	for _, order := range []string{"kill-first", "kill-last"} {
		t.Run(order, func(t *testing.T) {
			db, path := blockedHistory(t)
			queue := filepath.Join(t.TempDir(), "queue")
			if err := db.EnableRecovery(queue, 1<<20, true); err != nil {
				t.Fatal(err)
			}
			start := time.Now().UTC().Truncate(time.Microsecond)
			makeEnd := func(state, id string, n int) SessionRecord {
				at := start.Add(time.Duration(n) * time.Second)
				return SessionRecord{ID: "resumed", State: state, StartTime: start, EndTime: at, RequestCount: n,
					Violations:        []Violation{{RuleName: "requests", EventID: id, Timestamp: at}},
					CapturedContent:   []CapturedRequest{{Timestamp: at, Method: "POST", Path: "/v1/messages", RequestBody: id}},
					SemanticShadow:    []SemanticShadow{{DecisionID: id, Timestamp: at}},
					CorrelationShadow: []CorrelationShadow{{MatchID: id, Timestamp: at}},
					SemanticDecisions: []SemanticDecision{{EventID: id, Timestamp: at}},
				}
			}
			kill := makeEnd("killed", "before", 1)
			done := makeEnd("completed", "after", 3)
			done.Metadata = map[string]string{"resumed": "true", "client": "agent"}
			done.TokensIn = 42
			ends := []SessionRecord{kill, done}
			if order == "kill-last" {
				ends[0], ends[1] = ends[1], ends[0]
			}
			for _, end := range ends {
				if _, err := db.SaveSessionEnd(end, nil, nil); err == nil {
					t.Fatal("expected a queued ending during the outage")
				}
			}
			if stats := db.HistoryStats(); stats.Pending != 2 || stats.Dropped != 0 {
				t.Fatalf("failed to queue both endings: %+v", stats)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, openErr := NewSQLiteStore(path)
			if openErr != nil {
				t.Fatal(openErr)
			}
			defer db.Close()
			if _, err := db.DB().Exec("DROP TRIGGER unavailable"); err != nil {
				t.Fatal(err)
			}
			if err := db.EnableRecovery(queue, 1<<20, true); err != nil {
				t.Fatal(err)
			}
			waitRecovery(t, db)
			check := func() {
				t.Helper()
				row, err := db.GetSession(done.ID)
				if err != nil || row == nil || row.State != done.State || !row.EndTime.Equal(done.EndTime) ||
					row.RequestCount != done.RequestCount || row.TokensIn != done.TokensIn || row.Metadata["client"] != "agent" {
					t.Fatalf("lost completion: %+v, %v", row, err)
				}
				if len(row.Violations) != 2 || row.Violations[0].EventID != "before" || row.Violations[1].EventID != "after" {
					t.Errorf("expected both occurrences of the rule, got %+v", row.Violations)
				}
				if len(row.CapturedContent) != 2 || row.CapturedContent[0].RequestBody != "before" || row.CapturedContent[1].RequestBody != "after" {
					t.Errorf("captures missing or repeated: %+v", row.CapturedContent)
				}
				if len(row.SemanticShadow) != 2 || row.SemanticShadow[0].DecisionID != "after" ||
					len(row.CorrelationShadow) != 2 || row.CorrelationShadow[0].MatchID != "after" ||
					len(row.SemanticDecisions) != 2 || row.SemanticDecisions[0].EventID != "before" {
					t.Error("missing, duplicate or out-of-order decision evidence")
				}
			}
			check()
			if err := db.SaveSession(done); err != nil {
				t.Fatal(err)
			}
			check()
			events, err := db.ListEvents(ListEventsOptions{SessionID: done.ID, Type: EventViolationDetected})
			if err != nil || len(events) != 2 {
				t.Fatalf("expected two audit events, got %d: %v", len(events), err)
			}
			want := map[string]bool{"before": true, "after": true}
			for _, event := range events {
				var v ViolationDetectedData
				if err := json.Unmarshal(event.Data, &v); err != nil || !want[v.EventID] {
					t.Fatalf("unexpected or duplicate event %s: %v", event.Data, err)
				}
				delete(want, v.EventID)
				proof, err := db.GetSDRProof(t.Context(), done.ID, event.ID)
				if err != nil || proof == nil || !VerifySDRProof(*proof) {
					t.Fatalf("invalid proof for %s: %v", v.EventID, err)
				}
			}
		})
	}
}

func TestResumedHistorySeparatesReusedIDAndOverlappingCaptures(t *testing.T) {
	db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "overlap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now().UTC().Truncate(time.Microsecond)
	prior := SessionRecord{ID: "overlap", StartTime: start.Add(-time.Hour), State: "completed",
		SemanticDecisionsDropped: 3, SemanticDecisions: []SemanticDecision{{EventID: "prior"}},
		CapturedContent: []CapturedRequest{{Timestamp: start.Add(-time.Minute), RequestBody: "prior"}}}
	kill := SessionRecord{ID: prior.ID, StartTime: start, EndTime: start.Add(time.Second), State: "killed",
		SemanticDecisionsDropped: 2, SemanticDecisions: []SemanticDecision{{EventID: "before"}},
		CapturedContent: []CapturedRequest{{Timestamp: start, RequestBody: "earlier body", ResponseBody: "reply", StatusCode: 200}}}
	resumed := SessionRecord{ID: prior.ID, StartTime: start, EndTime: start.Add(time.Minute), State: "flagged",
		Metadata: map[string]string{"resumed": "true"}, SemanticDecisionsDropped: 2,
		SemanticDecisions: []SemanticDecision{{EventID: "before"}, {EventID: "after"}},
		CapturedContent:   []CapturedRequest{{Timestamp: start, RequestBody: "[REDACTED]"}, {Timestamp: start.Add(time.Second), RequestBody: "[REDACTED]"}}}
	for _, rec := range []SessionRecord{prior, kill, resumed, resumed} {
		if err = db.SaveSession(rec); err != nil {
			t.Fatal(err)
		}
	}
	row, err := db.GetSession(prior.ID)
	if err != nil || row == nil {
		t.Fatalf("missing resumed history: %v", err)
	}
	if len(row.SemanticDecisions) != 3 || row.SemanticDecisions[0].EventID != "prior" || row.SemanticDecisionsDropped != 5 {
		t.Errorf("decisions counted twice: %+v, dropped %d", row.SemanticDecisions, row.SemanticDecisionsDropped)
	}
	if c := row.CapturedContent; len(c) != 3 || c[0].RequestBody != "prior" || c[1].RequestBody != "[REDACTED]" ||
		c[1].ResponseBody != "reply" || c[1].StatusCode != 200 || c[2].RequestBody != "[REDACTED]" {
		t.Errorf("lost capture details or collapsed separate requests: %+v", c)
	}
	if resumed.CapturedContent[0].ResponseBody != "" {
		t.Error("history merge changed the caller's telemetry")
	}
}

func TestCorruptHistoryRejectsOverwrite(t *testing.T) {
	for _, column := range []string{"prior_history", "violations", "captured_content", "semantic_shadow", "semantic_decisions", "correlation_shadow"} {
		t.Run(column, func(t *testing.T) {
			db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rec := SessionRecord{ID: "agent", StartTime: time.Now().UTC(), State: "killed"}
			if err := db.SaveSession(rec); err != nil {
				t.Fatal(err)
			}
			if _, err := db.DB().Exec("UPDATE sessions SET "+column+" = ? WHERE id = ?", "{", rec.ID); err != nil {
				t.Fatal(err)
			}

			rec.State = "completed"
			rec.Metadata = map[string]string{"resumed": "true"}
			for range 2 {
				var malformed *json.SyntaxError
				if err := db.SaveSession(rec); !errors.As(err, &malformed) {
					t.Fatalf("expected a JSON error on each save, got %v", err)
				}
			}
			var state, raw string
			if err := db.DB().QueryRow("SELECT state, "+column+" FROM sessions WHERE id = ?", rec.ID).Scan(&state, &raw); err != nil {
				t.Fatal(err)
			}
			if state != "killed" || raw != "{" {
				t.Fatal("failed save replaced the stored row")
			}
		})
	}
}

func TestCorruptHistoryReplayAfterRepair(t *testing.T) {
	for _, mode := range []string{"memory", "durable"} {
		t.Run(mode, func(t *testing.T) {
			db, err := NewSQLiteStore(filepath.Join(t.TempDir(), "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if mode == "durable" {
				if err := db.EnableRecovery(filepath.Join(t.TempDir(), "queue"), 1<<20, true); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now().UTC()
			rec := SessionRecord{ID: "agent", State: "killed", StartTime: start, EndTime: start.Add(time.Second),
				Violations: []Violation{{RuleName: "burst", EventID: "before", Timestamp: start}}}
			if _, err := db.SaveSessionEnd(rec, nil, nil); err != nil {
				t.Fatal(err)
			}
			var original string
			if err := db.DB().QueryRow("SELECT violations FROM sessions WHERE id = ?", rec.ID).Scan(&original); err != nil {
				t.Fatal(err)
			}
			const update = "UPDATE sessions SET violations = ? WHERE id = ?"
			if _, err := db.DB().Exec(update, "{", rec.ID); err != nil {
				t.Fatal(err)
			}

			rec.State, rec.EndTime = "completed", start.Add(time.Minute)
			rec.Metadata = map[string]string{"resumed": "true"}
			rec.Violations = []Violation{{RuleName: "burst", EventID: "after", Timestamp: rec.EndTime}}
			var malformed *json.SyntaxError
			if _, err := db.SaveSessionEnd(rec, nil, nil); !errors.As(err, &malformed) {
				t.Fatalf("expected queued ending with a JSON error, got %v", err)
			}
			events := ListEventsOptions{SessionID: rec.ID, Type: EventViolationDetected}
			if got, err := db.ListEvents(events); err != nil || len(got) != 1 {
				t.Fatalf("failed transaction changed the audit trail: %v, %v", got, err)
			}
			other := SessionRecord{ID: "other", State: "completed", StartTime: start, EndTime: rec.EndTime}
			_, otherErr := db.SaveSessionEnd(other, nil, nil)
			wantPending := 1
			if mode == "durable" {
				wantPending = 2
				if !errors.Is(otherErr, errHistoryPending) {
					t.Fatalf("durable replay must preserve queue order, got %v", otherErr)
				}
			} else if otherErr != nil {
				t.Fatalf("unrelated session blocked: %v", otherErr)
			}
			if st := db.HistoryStats(); !st.Degraded || st.Pending != wantPending || st.Dropped != 0 {
				t.Fatalf("unexpected backlog: %+v", st)
			}

			if _, err := db.DB().Exec(update, original, rec.ID); err != nil {
				t.Fatal(err)
			}
			waitRecovery(t, db)
			if st := db.HistoryStats(); st.Pending != 0 || st.Dropped != 0 || st.Recovered != uint64(wantPending) {
				t.Fatalf("replay did not drain cleanly: %+v", st)
			}
			got, readErr := db.GetSession(rec.ID)
			if readErr != nil || got == nil || got.State != "completed" || len(got.Violations) != 2 ||
				got.Violations[0].EventID != "before" || got.Violations[1].EventID != "after" {
				t.Fatalf("lost or duplicated session evidence: %+v, %v", got, readErr)
			}
			if got, err := db.ListEvents(events); err != nil || len(got) != 2 {
				t.Fatalf("expected exactly two violation events after recovery: %v, %v", got, err)
			}
			if got, err := db.GetSession(other.ID); err != nil || got == nil || got.State != other.State {
				t.Fatalf("missing unrelated ending: %+v, %v", got, err)
			}
		})
	}
}
