package main

import (
	"bytes"
	"context"
	"encoding/json"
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
