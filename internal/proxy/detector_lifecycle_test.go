package proxy

import (
	"testing"

	"elida/internal/policy"
	"elida/internal/session"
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
