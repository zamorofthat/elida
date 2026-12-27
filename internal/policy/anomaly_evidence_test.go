package policy

import (
	"sync"
	"testing"
	"time"
)

func TestDetectorConcurrentEvidence(t *testing.T) {
	e := NewEngine(Config{Enabled: true, Rules: []Rule{{Name: "compound", Type: RuleTypeCompoundAnomaly, MinSamples: 1}}})
	m := SessionMetrics{SessionID: "concurrent", RequestTimes: []time.Time{time.Now()}}
	e.Evaluate(m)
	d := e.GetDetector(m.SessionID)
	if d == nil {
		t.Fatal("missing detector")
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			e.UpdateDetectorContent(m.SessionID, []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"))
		}
	})
	wg.Go(func() {
		for range 100 {
			e.Evaluate(m)
		}
	})
	wg.Go(func() {
		for range 100 {
			d.EntropyScore()
			d.RateScore()
			d.BurstCount()
		}
	})
	wg.Wait()
}

// External callers see copies. Keep only the latest firing for the rule,
// including when a reload changes its threshold.
func TestAnomalyEvidenceSnapshots(t *testing.T) {
	cfg := Config{Enabled: true, Rules: []Rule{{Name: "burst", Type: RuleTypeRateAnomaly, Severity: SeverityWarning, Action: "flag", MinSamples: 4}}}
	e := NewEngine(cfg)
	now := time.Now()
	m := SessionMetrics{SessionID: "burst", RequestTimes: []time.Time{now, now.Add(time.Second), now.Add(2 * time.Second), now.Add(2*time.Second + time.Millisecond)}}
	e.SetAnomalyCallback(func(_ string, v Violation, _ *SessionDetector) {
		v.Anomaly.Score = 100
	})
	first := e.Evaluate(m)
	if len(first) != 1 || first[0].Anomaly == nil || first[0].Anomaly.Score >= 0.01 {
		t.Fatal("callback changed the score")
	}
	first[0].Anomaly.Threshold = 99
	view := e.GetFlaggedSession(m.SessionID)
	if view.Violations[0].Anomaly.Threshold != 0.01 {
		t.Fatal("returned violation changed the snapshot")
	}
	view.Violations[0].Anomaly.Threshold = 99
	if e.GetFlaggedSession(m.SessionID).Violations[0].Anomaly.Threshold != 0.01 {
		t.Fatal("history reader changed the snapshot")
	}

	cfg.Rules = []Rule{{Name: "burst", Type: RuleTypeRateAnomaly, Severity: SeverityCritical, Action: "flag", ThresholdFloat: 0.003, MinSamples: 4}}
	e.ReloadConfig(cfg)
	latest := e.Evaluate(m)
	saved := e.GetFlaggedSession(m.SessionID)
	if len(latest) != 1 || len(saved.Violations) != 1 || saved.ViolationCounts["burst"] != 2 {
		t.Fatal("expected a single representative for two firings")
	}
	v := saved.Violations[0]
	if v.EventID == first[0].EventID || v.EventID != latest[0].EventID || v.Severity != SeverityCritical || v.Anomaly.Threshold != 0.003 || !v.Anomaly.DetectedAt.Equal(v.Timestamp) {
		t.Fatalf("mixed evidence from different firings: %+v", v)
	}
	cfg.Rules = []Rule{{Name: "burst", Type: RuleTypeRequestCount, Severity: SeverityWarning, Threshold: 1}}
	e.ReloadConfig(cfg)
	m.RequestCount = 4
	e.Evaluate(m)
	if e.GetFlaggedSession(m.SessionID).Violations[0].Anomaly != nil {
		t.Fatal("stale anomaly survived a change of rule type")
	}
}
