package proxy

import (
	"path/filepath"
	"testing"
	"time"

	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
)

func TestDetectorNotRecreatedByLateResponse(t *testing.T) {
	e := policy.NewEngine(policy.Config{
		Enabled: true,
		Rules:   []policy.Rule{{Name: "compound", Type: policy.RuleTypeCompoundAnomaly, MinSamples: 1}},
	})
	p := &Proxy{policy: e}
	s := session.NewSession("late", "backend", "client")
	s.Touch()
	p.evaluatePolicy(s, "POST", "/v1/messages", nil, 200)
	if e.GetDetector(s.ID) == nil {
		t.Fatal("missing live detector")
	}
	s.Kill()
	e.ReleaseFlaggedSession(s.ID)
	p.evaluatePolicy(s, "POST", "/v1/messages", nil, 200)
	if e.GetDetector(s.ID) != nil {
		t.Fatal("late response left a detector after kill")
	}
	// A request holding a stale store copy can see the kill through its
	// closed signal before the snapshot's state changes.
	s.SetState(session.Active)
	p.evaluatePolicy(s, "POST", "/v1/messages", nil, 200)
	if e.GetDetector(s.ID) != nil {
		t.Fatal("stale copy recreated a detector after kill")
	}
}

func TestFlaggedAnomalyEvidence(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "flags.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := policy.NewEngine(policy.Config{
		Enabled: true, Mode: "enforce",
		RiskLadder: policy.RiskLadderConfig{Enabled: true, Thresholds: []policy.RiskThreshold{{Score: 1, Action: policy.ActionBlock}}},
		Rules:      []policy.Rule{{Name: "burst", Type: policy.RuleTypeCompoundAnomaly, MinSamples: 1, Severity: policy.SeverityCritical, Action: "block"}},
	})
	p := &Proxy{policy: e, storage: db}
	s := session.NewSession("live", "backend", "client")
	for i := range 5 {
		s.RequestTimes = append(s.RequestTimes, s.StartTime.Add(time.Duration(i)*time.Millisecond))
		p.evaluatePolicy(s, "POST", "/v1/messages", nil, 200)
		e.UpdateDetectorContent(s.ID, []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"))
	}
	p.persistFlaggedSession(s, "backend")
	saved, err := db.GetSession(s.ID)
	if err != nil || saved == nil || len(saved.Violations) != 1 {
		t.Fatalf("missing live finding: %+v err=%v", saved, err)
	}
	v := saved.Violations[0]
	if v.Anomaly == nil || v.Anomaly.Score <= v.Anomaly.Threshold || v.EventID == "" {
		t.Fatalf("incomplete evidence: %+v", v)
	}

	// Reusing a blocked ID can cause another flagged save after the old
	// detector and its in-memory evidence have been discarded.
	saved.State = "killed"
	if _, err = db.SaveSessionEnd(*saved, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !e.ReleaseSession(s.ID, s.StartTime, s.ResumeCount()) || e.GetDetector(s.ID) != nil || e.GetFlaggedSession(s.ID).Violations[0].Anomaly != nil {
		t.Fatal("expected only the enforcement state to remain")
	}
	s.Kill()
	if !s.Resume() {
		t.Fatal("resume failed")
	}
	p.persistFlaggedSession(s, "backend")
	resumed, err := db.GetSession(s.ID)
	if err != nil || resumed == nil || len(resumed.Violations) != 1 || resumed.Violations[0].Anomaly == nil || resumed.Violations[0].EventID != v.EventID {
		t.Fatalf("mid-session resume save lost the original evidence: %+v, %v", resumed, err)
	}
	next := session.NewSession(s.ID, "backend", "client")
	p.persistFlaggedSession(next, "backend")
	again, err := db.GetSession(s.ID)
	if err != nil || again == nil || len(again.Violations) != 1 || again.Violations[0].Anomaly == nil || *again.Violations[0].Anomaly != *v.Anomaly || again.Violations[0].EventID != v.EventID {
		t.Fatalf("reused ID lost the original evidence: %+v, %v", again, err)
	}
}

func TestDelayedResponseCannotReclaimResumedDetector(t *testing.T) {
	e := policy.NewEngine(policy.Config{Enabled: true, Rules: []policy.Rule{{Name: "compound", Type: policy.RuleTypeCompoundAnomaly, MinSamples: 1}}})
	p := &Proxy{policy: e}
	s := session.NewSession("resume", "backend", "client")
	s.Touch()
	p.evaluatePolicy(s, "POST", "/v1/messages", nil, 200)
	old := e.GetDetector(s.ID)
	s.Kill()
	if !s.Resume() {
		t.Fatal("resume failed")
	}
	s.Touch()
	p.evaluatePolicy(s, "POST", "/v1/messages", nil, 200)
	resumed := e.GetDetector(s.ID)
	if resumed == nil || resumed == old {
		t.Fatal("resume did not start a new detector")
	}
	// A copy-backed request from the earlier lifetime finishes last.
	e.Evaluate(policy.SessionMetrics{SessionID: s.ID, StartTime: s.StartTime, RequestTimes: s.GetRequestTimes()})
	e.ReleaseSession(s.ID, s.StartTime, 0)
	if e.GetDetector(s.ID) != resumed || resumed.BurstCount() != 1 {
		t.Fatal("old generation changed the new detector")
	}
	e.ReleaseSession(s.ID, s.StartTime, s.ResumeCount())
	if e.GetDetector(s.ID) != nil {
		t.Fatal("current generation failed to release")
	}
}
