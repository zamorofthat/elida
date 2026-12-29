package policy

import (
	"fmt"
	"regexp"
	"testing"
	"time"
)

func TestEventIDFor(t *testing.T) {
	v := Violation{
		RuleName:   "semantic_injection",
		SourceRole: "user",
		Timestamp:  time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
		Semantic:   &SemanticEvidence{DecisionID: "dec_abc"},
	}
	a := eventIDFor("sess-1", 0, v)
	if !regexp.MustCompile(`^ev_[0-9a-f]{32}$`).MatchString(a) {
		t.Fatalf("eventIDFor = %q, want ev_ + 32 hex chars", a)
	}
	// Stable.
	if b := eventIDFor("sess-1", 0, v); b != a {
		t.Fatalf("eventIDFor is not stable: %q != %q", a, b)
	}
	// A semantic violation's identity is its decision ID: the same decision
	// arriving twice is one event.
	v2 := v
	v2.Timestamp = v.Timestamp.Add(time.Hour)
	if b := eventIDFor("sess-1", 0, v2); b != a {
		t.Fatalf("a different timestamp must not change a semantic event's ID: %q != %q", b, a)
	}
	// Different session, different event.
	if b := eventIDFor("sess-2", 0, v); b == a {
		t.Fatal("a different session must produce a different event ID")
	}
	// Different decision, different event.
	v3 := v
	v3.Semantic = &SemanticEvidence{DecisionID: "dec_xyz"}
	if b := eventIDFor("sess-1", 0, v3); b == a {
		t.Fatal("a different decision must produce a different event ID")
	}
}

func TestEventIDFor_NonSemanticUsesRuleAndTime(t *testing.T) {
	// A regex violation has no decision ID, so its identity is rule, role
	// and timestamp: two firings of the same rule at different moments are
	// two events, which is what cumulative risk depends on.
	base := Violation{
		RuleName:   "prompt_injection",
		SourceRole: "user",
		Timestamp:  time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
	}
	a := eventIDFor("sess-1", 0, base)
	later := base
	later.Timestamp = base.Timestamp.Add(time.Second)
	if b := eventIDFor("sess-1", 0, later); b == a {
		t.Fatal("two firings at different times must be two events")
	}
	same := base
	if b := eventIDFor("sess-1", 0, same); b != a {
		t.Fatal("the same firing must produce the same ID")
	}
}

func TestCalculateRiskScore_SkipsEvidenceOnly(t *testing.T) {
	e := NewEngine(Config{Enabled: true, Mode: "enforce", RiskLadder: RiskLadderConfig{Enabled: true}})
	now := time.Now()
	fs := &FlaggedSession{
		SessionID: "s",
		ViolationEvents: []ViolationEvent{
			{RuleName: "a", Severity: SeverityWarning, SourceRole: "user", Timestamp: now},
			{RuleName: "b", Severity: SeverityCritical, SourceRole: "user", Timestamp: now, EvidenceOnly: true},
			{RuleName: "c", Severity: SeverityCritical, SourceRole: "user", Timestamp: now, EvidenceOnly: true},
		},
	}
	got := e.calculateRiskScore(fs)
	// Only the warning/user event counts: 3.0 x 1.0 x ~1.0.
	if got < 2.9 || got > 3.1 {
		t.Fatalf("calculateRiskScore = %v, want ~3.0 (evidence-only events must be skipped)", got)
	}
}

func TestScoreAt_SkipsEvidenceOnly(t *testing.T) {
	e := NewEngine(Config{Enabled: true, Mode: "enforce", RiskLadder: RiskLadderConfig{Enabled: true}})
	now := time.Now()
	events := []ViolationEvent{
		{RuleName: "a", Severity: SeverityWarning, SourceRole: "user", Timestamp: now},
		{RuleName: "b", Severity: SeverityCritical, SourceRole: "user", Timestamp: now, EvidenceOnly: true},
	}
	got := e.scoreAt(events, now)
	if got < 2.9 || got > 3.1 {
		t.Fatalf("scoreAt = %v, want ~3.0 (evidence-only events must be skipped here too)", got)
	}
}

func TestEventIDFor_SequenceSeparatesSameMicrosecondFirings(t *testing.T) {
	// Review M1: on darwin, wall-clock time has ~1µs resolution, so two
	// firings of one rule from one role can share a timestamp. The per-rule
	// ordinal tells them apart.
	v := Violation{
		RuleName:   "prompt_injection",
		SourceRole: "user",
		Timestamp:  time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
	}
	if eventIDFor("sess-1", 0, v) == eventIDFor("sess-1", 1, v) {
		t.Fatal("two firings with the same timestamp but different ordinals must be two events")
	}
	// A semantic event's identity is its DecisionID alone: the ordinal
	// must not change it, or a replay would not be recognized.
	v.Semantic = &SemanticEvidence{DecisionID: "dec_abc"}
	if eventIDFor("sess-1", 0, v) != eventIDFor("sess-1", 7, v) {
		t.Fatal("the ordinal must not change a semantic event's ID")
	}
}

func TestRecordViolations_TenThousandSameTimestampEventsGetDistinctIDs(t *testing.T) {
	e := NewEngine(Config{Enabled: true, Mode: "enforce", RiskLadder: RiskLadderConfig{Enabled: true}})
	ts := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	batch := make([]Violation, 10000)
	for i := range batch {
		batch[i] = Violation{RuleName: "prompt_injection", Severity: SeverityWarning, SourceRole: "user", Timestamp: ts}
	}
	e.recordViolations("sess-10k", batch)

	fs := e.GetFlaggedSession("sess-10k")
	if len(fs.ViolationEvents) != 10000 {
		t.Fatalf("expected 10000 events, got %d", len(fs.ViolationEvents))
	}
	ids := make(map[string]struct{}, 10000)
	for _, ev := range fs.ViolationEvents {
		ids[ev.EventID] = struct{}{}
	}
	if len(ids) != 10000 {
		t.Fatalf("expected 10000 distinct event IDs, got %d", len(ids))
	}
}

func TestSeenDecisionIDs_CapEvictsOldest(t *testing.T) {
	e := NewEngine(Config{Enabled: true, Mode: "enforce", RiskLadder: RiskLadderConfig{Enabled: true}})
	sem := func(id string) Violation {
		return Violation{
			RuleName: "injection_elevated", Severity: SeverityInfo, SourceRole: "user",
			EvidenceOnly: true, Semantic: &SemanticEvidence{DecisionID: id},
		}
	}
	// One more than the cap: dec_0 is evicted.
	for i := 0; i <= maxSeenDecisionIDsPerSession; i++ {
		e.RecordSemanticViolation("sess-cap", sem(fmt.Sprintf("dec_%d", i)))
	}
	e.mu.RLock()
	size := len(e.seenSemanticEvents["sess-cap"].ids)
	e.mu.RUnlock()
	if size != maxSeenDecisionIDsPerSession {
		t.Fatalf("seen set holds %d IDs, want the cap %d", size, maxSeenDecisionIDsPerSession)
	}
	want := maxSeenDecisionIDsPerSession + 1

	// The newest is still refused.
	e.RecordSemanticViolation("sess-cap", sem(fmt.Sprintf("dec_%d", maxSeenDecisionIDsPerSession)))
	if got := len(e.EvidenceEvents("sess-cap")); got != want {
		t.Fatalf("the newest DecisionID must still be refused: %d events, want %d", got, want)
	}
	// The oldest was evicted, so it is accepted again.
	e.RecordSemanticViolation("sess-cap", sem("dec_0"))
	if got := len(e.EvidenceEvents("sess-cap")); got != want+1 {
		t.Fatalf("the evicted oldest DecisionID should be accepted: %d events, want %d", got, want+1)
	}
}

func TestSessionEndRiskPoints(t *testing.T) {
	e := NewEngine(Config{Enabled: true})
	old := SessionMetrics{SessionID: "reused", StartTime: time.Now()}
	current := func() bool { return true }
	e.AddSessionEndRiskPoints(old, 20, "tool-chain", nil)
	if e.IsFlagged(old.SessionID) {
		t.Fatal("unverified ending contributed risk")
	}

	// The policy engine can see a replacement session before its first ending.
	next := SessionMetrics{SessionID: old.SessionID, StartTime: old.StartTime.Add(time.Second)}
	e.detectors[next.SessionID] = &SessionDetector{sessionGeneration: sessionGeneration{startedAt: next.StartTime}}
	e.AddSessionEndRiskPoints(old, 20, "tool-chain", current)
	if e.IsFlagged(next.SessionID) {
		t.Fatal("old report scored a replacement detector")
	}
	e.ReleaseSession(next.SessionID, next.StartTime, 0)

	// A newer ending can also have points without any detector.
	next.ResumeCount = 1
	e.AddSessionEndRiskPoints(next, 5, "tool-chain", current)
	prior := next
	prior.ResumeCount = 0
	e.AddSessionEndRiskPoints(prior, 20, "tool-chain", current)
	e.ReleaseSession(prior.SessionID, prior.StartTime, prior.ResumeCount)
	if risk, _, _ := e.GetSessionRiskScore(next.SessionID); risk != 5 {
		t.Errorf("old report changed newer risk to %v", risk)
	}
}

func TestClaimSessionFindingsAcrossResume(t *testing.T) {
	e := NewEngine(Config{Enabled: true, Rules: []Rule{
		{Name: "requests", Type: RuleTypeRequestCount, Severity: SeverityWarning, Threshold: 1},
		{Name: "input", Type: RuleTypeBytesIn, Severity: SeverityWarning, Threshold: 10},
	}})
	m := SessionMetrics{SessionID: "overlap", StartTime: time.Now(), RequestCount: 2}
	e.Evaluate(m)
	m.RequestCount, m.BytesIn, m.ResumeCount = 0, 25, 1
	e.Evaluate(m)

	claim := func(resumes uint64, rule string) string {
		t.Helper()
		fs := e.ClaimSessionFindings(m.SessionID, m.StartTime, resumes)
		if fs == nil || len(fs.Violations) != 1 || fs.Violations[0].RuleName != rule || fs.Violations[0].EventID == "" {
			t.Fatalf("expected just %q at resume %d, got %+v", rule, resumes, fs)
		}
		return fs.Violations[0].EventID
	}
	first := claim(0, "requests")
	e.ReleaseSession(m.SessionID, m.StartTime, 0)
	claim(1, "input")
	// A new occurrence of a claimed rule must get a new event.
	m.RequestCount, m.BytesIn, m.ResumeCount = 3, 0, 2
	e.Evaluate(m)
	if claim(2, "requests") == first {
		t.Fatal("new firing reused the first event ID")
	}
	if fs := e.ClaimSessionFindings(m.SessionID, m.StartTime, 2); fs == nil || len(fs.Violations) != 0 {
		t.Fatal("an ending claimed the same finding twice")
	}
}

func TestResumedCorrelationBelongsToNewEnding(t *testing.T) {
	for _, source := range []string{"policy", "tools"} {
		t.Run(source, func(t *testing.T) {
			start := time.Now()
			const id = "resumed-match"
			var e *Engine
			resumes := uint64(1)
			resume := func(string) (time.Time, uint64) { return start, resumes }
			if source == "policy" {
				e = lockTestEngine(t, 1)
				e.activeResume = resume
				e.recordViolations(id, []Violation{lockInput("ev_a", start)})
				// Resume again after collecting the batch but before the match.
				e.beforeObserve = func() { resumes++ }
				e.recordViolations(id, []Violation{lockInput("ev_b", start.Add(time.Millisecond))})
			} else {
				cfg := toolLaneConfig(0, 64)
				cfg.ActiveResume = resume
				e = NewEngine(cfg)
				defer func() {
					if err := e.CloseToolLane(t.Context()); err != nil {
						t.Fatal(err)
					}
				}()
				// Resume again before the worker can process either batch.
				ready := make(chan struct{})
				e.tools.beforeCategorize = func() { <-ready }
				e.EvaluateToolCalls(id, credCall)
				e.EvaluateToolCalls(id, credCall)
				resumes++
				close(ready)
				flushLane(t, e)
			}
			matches := func(ending uint64) int {
				t.Helper()
				n := 0
				if fs := e.ClaimSessionFindings(id, start, ending); fs != nil {
					for _, v := range fs.Violations {
						if v.Correlation != nil {
							n++
						}
					}
				}
				return n
			}
			if matches(0) != 0 {
				t.Error("kill claimed a correlation match from after resume")
			}
			e.ReleaseSession(id, start, 0)
			if matches(1) != 1 || matches(1) != 0 {
				t.Error("resumed match must be claimed once by the new ending")
			}
		})
	}
}

func TestResumedSemanticDecisionAfterRetainedBlock(t *testing.T) {
	for _, probability := range []float64{0.9, 0.6, 0.95} {
		t.Run(fmt.Sprint(probability), func(t *testing.T) {
			start := time.Now()
			const id = "semantic-block"
			var resumes uint64
			e := NewEngine(Config{Enabled: true, Mode: "enforce",
				ActiveResume: func(string) (time.Time, uint64) { return start, resumes },
				RiskLadder:   RiskLadderConfig{Enabled: true, Thresholds: []RiskThreshold{{Score: 1, Action: ActionBlock}}},
			})
			record := func(decision string, p float64) {
				e.RecordSemanticViolation(id, Violation{RuleName: "semantic_injection", SourceRole: "user",
					Severity: SeverityWarning, Semantic: &SemanticEvidence{DecisionID: decision, Probability: p}})
			}
			record("first", 0.9)
			before := e.ClaimSessionFindings(id, start, 0)
			if before == nil || len(before.Violations) != 1 || !e.ReleaseSession(id, start, 0) {
				t.Fatal("expected a retained block")
			}
			resumes++
			record("weak", 0.4)
			record("second", probability)
			if late := e.ClaimSessionFindings(id, start, 0); late == nil || len(late.Violations) != 0 {
				t.Fatal("late kill claimed the resumed semantic finding")
			}
			after := e.ClaimSessionFindings(id, start, resumes)
			if after == nil || len(after.Violations) != 1 || after.Violations[0].Semantic.DecisionID != "second" ||
				after.Violations[0].EventID == before.Violations[0].EventID || after.CurrentAction != string(ActionBlock) {
				t.Fatal("missing fresh decision after a retained block")
			}
			live := e.GetFlaggedSession(id)
			want := "first"
			if probability > 0.9 {
				want = "second"
			}
			if live.Violations[0].Semantic.DecisionID != want {
				t.Fatal("claiming the resumed finding changed the strongest display decision")
			}
			if len(e.ClaimSessionFindings(id, start, resumes).Violations) != 0 {
				t.Fatal("semantic event claimed twice")
			}
		})
	}
}
