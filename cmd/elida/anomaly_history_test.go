package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"elida/internal/control"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/telemetry"
)

// Drive the real compound rule through warmup with a fast, high-entropy burst.
func triggerCompoundFinding(t *testing.T, a *app, s *session.Session) {
	t.Helper()
	payload := []byte("private-test-marker:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/")
	var times []time.Time
	for i := range 9 {
		times = append(times, s.StartTime.Add(time.Duration(i)*time.Millisecond))
		a.policyEngine.Evaluate(policy.SessionMetrics{SessionID: s.ID, StartTime: s.StartTime, RequestTimes: times})
		a.policyEngine.UpdateDetectorContent(s.ID, payload)
	}
	flagged := a.policyEngine.GetFlaggedSession(s.ID)
	if flagged == nil || len(flagged.Violations) != 1 || flagged.Violations[0].EventCategory != "compound_anomaly" {
		t.Fatal("expected exactly one compound finding before cleanup")
	}
}

func checkCompoundHistory(t *testing.T, db *storage.SQLiteStore, id string) {
	t.Helper()
	live := session.NewMemoryStore()
	handler := control.New(live, session.NewManager(live, time.Minute), control.WithHistory(db))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/control/history/"+id, nil))
	var saved storage.SessionRecord
	if err := json.Unmarshal(response.Body.Bytes(), &saved); err != nil || response.Code != http.StatusOK || len(saved.Violations) != 1 {
		t.Fatalf("history API did not return the finding: %d, %v", response.Code, err)
	}
	v := saved.Violations[0]
	events, err := db.ListEvents(storage.ListEventsOptions{SessionID: id, Type: storage.EventViolationDetected})
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one audit event: %d, %v", len(events), err)
	}
	proof, err := db.GetSDRProof(t.Context(), id, events[0].ID)
	if err != nil || proof == nil || !storage.VerifySDRProof(*proof) {
		t.Fatalf("invalid audit event proof: %v", err)
	}
	var event storage.ViolationDetectedData
	if err = json.Unmarshal(events[0].Data, &event); err != nil {
		t.Fatal(err)
	}
	if v.EventID == "" || event.EventID != v.EventID || v.RuleName != "compound_anomaly" || event.RuleName != v.RuleName ||
		v.EventCategory != "compound_anomaly" || event.EventCategory != v.EventCategory || v.Action != "flag" || event.Action != v.Action || event.Severity != "warning" {
		t.Fatalf("finding mismatch: %+v vs %+v", v, event)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	a := v.Anomaly
	if a == nil || event.Anomaly == nil || *event.Anomaly != *a || !a.DetectedAt.Equal(v.Timestamp) || a.Metric != "compound_score" ||
		a.Comparison != "gt" || a.Threshold != 0.15 || a.Score <= a.Threshold || a.Score != a.RateScore*a.EntropyScore || a.Samples != 9 || a.MinSamples != 5 {
		t.Fatalf("compound evidence missing or inconsistent: %s vs %s", raw, events[0].Data)
	}
	if bytes.Contains(raw, []byte("private-test-marker")) || bytes.Contains(events[0].Data, []byte("private-test-marker")) {
		t.Fatal("prompt in anomaly evidence")
	}
}

func TestCompoundEvidenceSurvivesTimeout(t *testing.T) {
	quietLogs(t)
	synctest.Test(t, func(t *testing.T) {
		a := detectorApp(t, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go a.manager.Run(ctx)
		synctest.Wait()
		s := a.manager.GetOrCreate("timeout-evidence", "backend", "client")
		triggerCompoundFinding(t, a, s)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if a.policyEngine.GetDetector(s.ID) != nil || a.policyEngine.IsFlagged(s.ID) {
			t.Fatal("ended session retained live policy state")
		}
		checkCompoundHistory(t, a.sqliteStore, s.ID)
	})
}

// A rate-only rule has no compound detector. Its alert must retain the
// Poisson probability and use the same event ID as the stored decision.
func TestAnomalyAlertMatchesHistory(t *testing.T) {
	for _, kind := range []string{"rate_anomaly", "compound_anomaly"} {
		t.Run(kind, func(t *testing.T) {
			a := detectorApp(t, true)
			nozzle := &recordingNozzle{}
			a.ocsfEmitter = telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{nozzle})
			s := a.manager.GetOrCreate("alert", "backend", "client")
			if kind == "compound_anomaly" {
				triggerCompoundFinding(t, a, s)
			} else {
				var times []time.Time
				for i := range 5 {
					times = append(times, s.StartTime.Add(time.Duration(i)*time.Second))
				}
				for i := range 5 {
					times = append(times, s.StartTime.Add(5*time.Second+time.Duration(i)*time.Microsecond))
				}
				a.policyEngine.Evaluate(policy.SessionMetrics{SessionID: s.ID, StartTime: s.StartTime, RequestTimes: times})
			}
			alerts := planCNozzleEvents(nozzle)
			if len(alerts) != 1 {
				t.Fatalf("got %d live alerts", len(alerts))
			}
			var alert telemetry.OCSFDetectionFinding
			if err := json.Unmarshal([]byte(alerts[0]), &alert); err != nil {
				t.Fatal(err)
			}
			a.manager.Complete(s.ID)
			saved, err := a.sqliteStore.GetSession(s.ID)
			if err != nil || saved == nil || len(saved.Violations) != 1 {
				t.Fatalf("missing history: %v", err)
			}
			v := saved.Violations[0]
			evidence := v.Anomaly
			if evidence == nil || alert.Unmapped.Anomaly == nil || *evidence != *alert.Unmapped.Anomaly ||
				v.EventID == "" || v.EventID != alert.Unmapped.EventID || alert.Analytic.Name != v.FrameworkRef ||
				len(alert.FindingInfo.Types) != 1 || alert.FindingInfo.Types[0] != kind || alert.Time != v.Timestamp.UnixMilli() {
				t.Fatalf("alert doesn't match stored decision: %s", alerts[0])
			}
			if kind == "rate_anomaly" {
				if evidence.Metric != "p_value" || evidence.Comparison != "lt" || evidence.Threshold != 0.01 ||
					evidence.ObservedRequests != 5 || evidence.ExpectedRequests <= 0 ||
					evidence.Score != policy.PoissonSurvival(evidence.ExpectedRequests, 5) || evidence.Score >= evidence.Threshold ||
					alert.Unmapped.CompoundScore != 0 || strings.Contains(alerts[0], "compound_anomaly") {
					t.Fatalf("incorrect Poisson alert: %s", alerts[0])
				}
			} else if alert.Unmapped.CompoundScore != evidence.Score || alert.Unmapped.EntropyScore != evidence.EntropyScore || alert.Unmapped.RateScore != evidence.RateScore {
				t.Fatal("lost legacy compound fields")
			}
		})
	}
}

func TestResumeDuringKillExportKeepsDetector(t *testing.T) {
	quietLogs(t)
	a := detectorApp(t, true)
	s := a.manager.GetOrCreate("resume-race", "backend", "client")
	triggerCompoundFinding(t, a, s)
	// Hold the only SQLite connection after the kill has taken its snapshot.
	// WaitCount confirms the exporter is blocked before we resume.
	db := a.sqliteStore.DB()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	prev := db.Stats().WaitCount
	done := make(chan bool, 1)
	waited := false
	go func() { done <- a.manager.Kill(s.ID) }()
	defer func() {
		_ = conn.Close()
		if !waited {
			<-done
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for db.Stats().WaitCount == prev && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if db.Stats().WaitCount == prev {
		t.Fatal("kill never entered SQLite export")
	}
	if !a.manager.Resume(s.ID) {
		t.Fatal("failed to resume during export")
	}
	for range 9 {
		detectorTurn(a, s)
	}
	d := a.policyEngine.GetDetector(s.ID)
	if d == nil || d.BurstCount() < 5 {
		t.Fatal("detector not active after resume")
	}
	if closeErr := conn.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	ok := <-done
	waited = true
	if !ok || !s.IsActive() {
		t.Fatal("expected a successful kill followed by resume")
	}
	if a.policyEngine.GetDetector(s.ID) != d {
		t.Fatal("late kill export deleted the resumed detector")
	}
	a.manager.Complete(s.ID)
	if a.policyEngine.GetDetector(s.ID) != nil {
		t.Fatal("resumed detector leaked after completion")
	}
	checkCompoundHistory(t, a.sqliteStore, s.ID)
}

func TestResumePreservesAnomalyHistory(t *testing.T) {
	quietLogs(t)
	for _, action := range []string{"flag", "block"} {
		t.Run(action, func(t *testing.T) {
			a := detectorApp(t, true)
			if action == "block" {
				a.policyEngine = policy.NewEngine(policy.Config{
					Enabled: true, Mode: "enforce",
					RiskLadder: policy.RiskLadderConfig{Enabled: true, Thresholds: []policy.RiskThreshold{{Score: 1, Action: policy.ActionBlock}}},
					Rules:      []policy.Rule{{Name: "compound_anomaly", Type: policy.RuleTypeCompoundAnomaly, MinSamples: 5, Severity: policy.SeverityWarning, Action: action}},
				})
			}
			s := a.manager.GetOrCreate("resume-history", "backend", "client")
			triggerCompoundFinding(t, a, s)
			if !a.manager.Kill(s.ID) {
				t.Fatal("kill failed")
			}
			old, err := a.sqliteStore.GetSession(s.ID)
			if err != nil || old == nil || len(old.Violations) != 1 || old.Violations[0].Anomaly == nil {
				t.Fatal("missing evidence at kill")
			}
			if !a.manager.Resume(s.ID) {
				t.Fatal("resume failed")
			}
			a.manager.Complete(s.ID)
			after, err := a.sqliteStore.GetSession(s.ID)
			if err != nil || after == nil || !after.StartTime.Equal(old.StartTime) {
				t.Fatal("missing resumed session")
			}
			if len(after.Violations) != 1 || after.Violations[0].Anomaly == nil || *after.Violations[0].Anomaly != *old.Violations[0].Anomaly || after.Violations[0].EventID != old.Violations[0].EventID {
				t.Error("same-session completion lost the previously stored anomaly evidence")
			}
			events, err := a.sqliteStore.ListEvents(storage.ListEventsOptions{SessionID: s.ID, Type: storage.EventViolationDetected})
			if err != nil || len(events) != 1 {
				t.Fatalf("got %d audit findings after resume, want one: %v", len(events), err)
			}
		})
	}
}

// Deliver the notification synchronously to force a resume between the
// committed kill and its report, before the exporter even starts.
type killNotificationStore struct {
	*session.MemoryStore
	notify func() error
}

func (s *killNotificationStore) PublishKill(*session.Session) error {
	return s.notify()
}

func TestKillNotificationResume(t *testing.T) {
	quietLogs(t)
	for _, name := range []string{"metric", "instruction", "anomaly"} {
		t.Run(name, func(t *testing.T) {
			history := name == "anomaly"
			a := detectorApp(t, history)
			store := &killNotificationStore{MemoryStore: session.NewMemoryStore()}
			a.manager = session.NewManager(store, time.Minute)
			a.initSessionEndCallback()
			s := a.manager.GetOrCreate("resume-before-export", "backend", "client")
			if history {
				triggerCompoundFinding(t, a, s)
			}
			var risk float64
			var detector *policy.SessionDetector
			store.notify = func() error {
				if !a.manager.Resume(s.ID) {
					return errors.New("resume failed")
				}
				if history {
					for range 5 {
						detectorTurn(a, s)
					}
					detector = a.policyEngine.GetDetector(s.ID)
					if detector == nil {
						return errors.New("missing resumed detector")
					}
					return nil
				}
				if name == "instruction" {
					a.policyEngine.RecordInstructionViolation(s.ID, policy.Violation{RuleName: "after_resume", Severity: policy.SeverityWarning})
				} else {
					a.policyEngine.Evaluate(policy.SessionMetrics{SessionID: s.ID, StartTime: s.StartTime, ResumeCount: s.ResumeCount(), RequestCount: 10000})
				}
				risk, _, _ = a.policyEngine.GetFlaggedSessionRisk(s.ID)
				if risk <= 0 || a.policyEngine.GetDetector(s.ID) != nil {
					return errors.New("expected risk without a detector")
				}
				return nil
			}
			if !a.manager.Kill(s.ID) || !s.IsActive() {
				t.Fatal("expected kill and resume")
			}
			if got, _, ok := a.policyEngine.GetFlaggedSessionRisk(s.ID); !history && (!ok || got != risk) {
				t.Errorf("delayed kill changed resumed risk from %v to %v", risk, got)
			}
			if a.policyEngine.GetDetector(s.ID) != detector {
				t.Error("lost resumed detector")
			}
			a.manager.Complete(s.ID)
			if history {
				checkCompoundHistory(t, a.sqliteStore, s.ID)
			}
			if a.policyEngine.GetDetector(s.ID) != nil || a.policyEngine.IsFlagged(s.ID) {
				t.Error("completed session leaked live policy state")
			}
		})
	}
}

func TestKillNotificationClaimsEachFindingOnce(t *testing.T) {
	quietLogs(t)
	a := detectorApp(t, true)
	store := &killNotificationStore{MemoryStore: session.NewMemoryStore()}
	a.manager = session.NewManager(store, time.Minute)
	a.initSessionEndCallback()
	s := a.manager.GetOrCreate("ordinary-overlap", "backend", "client")
	a.policyEngine.RecordInstructionViolation(s.ID, policy.Violation{RuleName: "before", Severity: policy.SeverityWarning})
	store.notify = func() error {
		if !a.manager.Resume(s.ID) {
			return errors.New("resume failed")
		}
		a.policyEngine.RecordInstructionViolation(s.ID, policy.Violation{RuleName: "after", Severity: policy.SeverityWarning})
		return nil
	}
	if !a.manager.Kill(s.ID) || !s.IsActive() {
		t.Fatal("expected a resumed session")
	}
	a.manager.Complete(s.ID)
	row, err := a.sqliteStore.GetSession(s.ID)
	if err != nil || row == nil || len(row.Violations) != 2 || row.Violations[0].RuleName != "before" || row.Violations[1].RuleName != "after" {
		t.Fatalf("missing findings in completed session: %+v, %v", row, err)
	}
	events, err := a.sqliteStore.ListEvents(storage.ListEventsOptions{SessionID: s.ID, Type: storage.EventViolationDetected})
	if err != nil || len(events) != 2 {
		t.Fatalf("got %d violation events, want exactly one per finding: %v", len(events), err)
	}
	want := map[string]string{"before": row.Violations[0].EventID, "after": row.Violations[1].EventID}
	for _, event := range events {
		var v storage.ViolationDetectedData
		if err := json.Unmarshal(event.Data, &v); err != nil || v.EventID == "" || want[v.RuleName] != v.EventID {
			t.Fatalf("unmatched or repeated finding %s: %v", event.Data, err)
		}
		delete(want, v.RuleName)
	}
}
