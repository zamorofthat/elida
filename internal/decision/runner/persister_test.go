package runner

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/decision"
	"elida/internal/decision/preprocess"
	"elida/internal/decision/scheduler"
	"elida/internal/session"
)

func persisterRunner(t *testing.T, mode string, persist func(*session.Session)) *Runner {
	t.Helper()
	r, err := New(Config{
		Mode:             mode,
		Thresholds:       testThresholds(),
		Budget:           preprocess.Budget{MaxInputBytes: 1024, MaxAnalysisBytes: 1024, MaxRepresentations: 1, MaxDecodeDepth: 0, MaxExpansionRatio: 1},
		Model:            ModelIdentity{ThresholdSet: "test"},
		Signals:          []decision.Signal{decision.SignalInjection},
		Scheduler:        lifecycleNoopScheduler{},
		SessionPersister: persist,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func asyncDelivery(id string) (scheduler.Request, decision.Input) {
	return scheduler.Request{SessionID: id, RequestID: "req-1"},
		decision.Input{SourceRole: "tool", MessageIndex: 0, Content: "payload"}
}

// answeredAssessment is one answered injection window: handle claims its
// DecisionID and records exactly one shadow entry for it.
func answeredAssessment() decision.Assessment {
	return decision.Assessment{Decisions: []decision.Decision{{
		Signal: decision.SignalInjection, Probability: 0.1, Answered: true,
		Window: decision.Window{StartByte: 0, EndByte: 7},
	}}}
}

func countingPersister(calls *atomic.Int32, got *atomic.Pointer[session.Session]) func(*session.Session) {
	return func(s *session.Session) {
		calls.Add(1)
		if got != nil {
			got.Store(s)
		}
	}
}

// captureJobs lets a test deliver queued results in any order.
type captureJobs []scheduler.Request

func (jobs *captureJobs) AssessCandidates(_ context.Context, req scheduler.Request, _ decision.Input, _ []decision.Candidate, _ []decision.Signal) (decision.Assessment, error) {
	*jobs = append(*jobs, req)
	return decision.Assessment{Coverage: decision.Coverage{EligibleWindows: 1, QueuedAsync: 1}}, nil
}

func TestAssessRequest_RebindBeforeClaim(t *testing.T) {
	r := persisterRunner(t, config.DecisionModeShadow, nil)
	var jobs captureJobs
	r.assessor = &jobs
	sess := lifecycleSession("before-claim")
	// Risk lookup runs after binding, before the first eligible message.
	var nextKey string
	r.cfg.RiskLookup = func(string) (float64, string) {
		if nextKey == "" {
			r.Unbind(sess)
			nextKey = r.Bind(sess)
		}
		return 0, ""
	}
	msgs := []Message{{Role: "tool", Content: "payload"}}
	r.AssessRequest(t.Context(), sess, "before", msgs)
	r.AssessRequest(t.Context(), sess, "after", msgs)
	if len(jobs) != 2 {
		t.Fatalf("old request claimed the new binding's message: queued %d jobs", len(jobs))
	}
	if jobs[0].BindingKey == "" || jobs[0].BindingKey == nextKey || jobs[1].BindingKey != nextKey {
		t.Fatal("each job must carry the binding captured at request start")
	}
}

func TestOnAsync_RebindKeepsItsOwnMessageClaim(t *testing.T) {
	var calls atomic.Int32
	var got atomic.Pointer[session.Session]
	r := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, &got))
	var jobs captureJobs
	r.assessor = &jobs
	sess := lifecycleSession("rebound")
	_, in := asyncDelivery(sess.ID)
	assess := func(id string) {
		r.AssessRequest(t.Context(), sess, id, []Message{{Role: in.SourceRole, Content: in.Content}})
	}
	assess("before")
	r.Unbind(sess)
	assess("after")
	if len(jobs) != 2 {
		t.Fatalf("queued %d jobs, want 2", len(jobs))
	}

	// An unanswered old job must not release the new job's identical claim.
	r.OnAsync(jobs[0], in, decision.Assessment{})
	assess("retry")
	if len(jobs) != 2 || r.AlreadyAssessed() != 1 {
		t.Fatalf("current claim lost: %d jobs, %d duplicates", len(jobs), r.AlreadyAssessed())
	}

	// A store refresh in the same lifetime should receive the answer.
	fresh := sess.Snapshot()
	r.Bind(&fresh)
	r.OnAsync(jobs[1], in, answeredAssessment())
	if calls.Load() != 1 || got.Load() != &fresh || len(fresh.GetSemanticShadow()) != 1 || r.AsyncDroppedNoSession() != 1 {
		t.Fatalf("persists=%d fresh=%v shadows=%d drops=%d", calls.Load(), got.Load() == &fresh, len(fresh.GetSemanticShadow()), r.AsyncDroppedNoSession())
	}
}

func TestOnAsync_UnboundJobCannotAdoptALaterBinding(t *testing.T) {
	var calls atomic.Int32
	r := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, nil))
	var jobs captureJobs
	r.assessor = &jobs
	sess := lifecycleSession("unbound")
	sess.Kill()
	_, in := asyncDelivery(sess.ID)
	r.AssessRequest(t.Context(), sess, "unbound", []Message{{Role: in.SourceRole, Content: in.Content}})
	if len(jobs) != 1 || r.Bound(sess.ID) {
		t.Fatal("expected one job submitted without a binding before resume")
	}
	resumed := sess.Resume()
	if !resumed {
		t.Fatal("could not resume the killed session")
	}
	r.Bind(sess)
	r.OnAsync(jobs[0], in, answeredAssessment())
	if calls.Load() != 0 || len(sess.GetSemanticShadow()) != 0 || r.AsyncDroppedNoSession() != 1 {
		t.Fatalf("persists=%d shadows=%d drops=%d", calls.Load(), len(sess.GetSemanticShadow()), r.AsyncDroppedNoSession())
	}
}

func TestOnAsync_MissingKeyCannotTargetALiveSession(t *testing.T) {
	var calls atomic.Int32
	r := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, nil))
	sess := lifecycleSession("missing-key")
	r.Bind(sess)
	req, in := asyncDelivery(sess.ID)
	r.OnAsync(req, in, answeredAssessment())
	if calls.Load() != 0 || len(sess.GetSemanticShadow()) != 0 || r.AsyncDroppedNoSession() != 1 {
		t.Fatalf("persists=%d shadows=%d drops=%d", calls.Load(), len(sess.GetSemanticShadow()), r.AsyncDroppedNoSession())
	}
}

func TestOnAsync_PersistsOnceWhenTheDeliveryRecordedAShadowEntry(t *testing.T) {
	var calls atomic.Int32
	var got atomic.Pointer[session.Session]
	r := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, &got))
	sess := lifecycleSession("sess-persist")
	req, in := asyncDelivery(sess.ID)
	req.BindingKey = r.Bind(sess)
	r.OnAsync(req, in, answeredAssessment())

	if len(sess.GetSemanticShadow()) != 1 {
		t.Fatalf("fixture: want one recorded shadow entry, have %d", len(sess.GetSemanticShadow()))
	}
	if calls.Load() != 1 || got.Load() != sess {
		t.Fatalf("persister calls = %d, session match = %v; want exactly one call with the bound session", calls.Load(), got.Load() == sess)
	}
}

// The write budget is bounded by what was recorded, not by scored windows:
// a delivery that recorded nothing must not cost a Redis round trip.
func TestOnAsync_DoesNotPersistADeliveryThatRecordedNothing(t *testing.T) {
	var calls atomic.Int32
	r := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, nil))
	sess := lifecycleSession("sess-quiet")
	req, in := asyncDelivery(sess.ID)
	req.BindingKey = r.Bind(sess)

	r.OnAsync(req, in, decision.Assessment{}) // empty/unanswered
	unanswered := decision.Assessment{Decisions: []decision.Decision{{
		Signal: decision.SignalInjection, Probability: 0.9, Answered: false, Window: decision.Window{StartByte: 0, EndByte: 7},
	}}}
	r.OnAsync(req, in, unanswered)
	if calls.Load() != 0 || len(sess.GetSemanticShadow()) != 0 {
		t.Fatalf("unanswered deliveries: %d persists, %d shadow entries; want 0 and 0", calls.Load(), len(sess.GetSemanticShadow()))
	}

	r.OnAsync(req, in, answeredAssessment()) // records and persists
	r.OnAsync(req, in, answeredAssessment()) // same DecisionID: already claimed, records nothing
	if calls.Load() != 1 || len(sess.GetSemanticShadow()) != 1 {
		t.Fatalf("a redelivered (claimed) decision must not persist again: %d persists, %d shadow entries; want 1 and 1", calls.Load(), len(sess.GetSemanticShadow()))
	}
}

func TestOnAsync_DoesNotPersistWhenTheResultHasNowhereToLand(t *testing.T) {
	var calls atomic.Int32
	r := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, nil))

	req, in := asyncDelivery("sess-unbound") // never bound
	r.OnAsync(req, in, answeredAssessment())
	if calls.Load() != 0 || r.AsyncDroppedNoSession() != 1 {
		t.Fatalf("an unbound session's dropped result must not persist: %d calls, %d dropped", calls.Load(), r.AsyncDroppedNoSession())
	}

	sess := lifecycleSession("sess-ended")
	req, in = asyncDelivery(sess.ID)
	req.BindingKey = r.Bind(sess)
	r.Unbind(sess)
	r.OnAsync(req, in, answeredAssessment())
	if calls.Load() != 0 {
		t.Fatalf("an ended session must not be persisted by a late result: %d calls", calls.Load())
	}
}

func TestOnAsync_DoesNotPersistInDisabledMode(t *testing.T) {
	var calls atomic.Int32
	r := persisterRunner(t, config.DecisionModeDisabled, countingPersister(&calls, nil))
	sess := lifecycleSession("sess-disabled")
	req, in := asyncDelivery(sess.ID)
	req.BindingKey = r.Bind(sess)
	r.OnAsync(req, in, answeredAssessment())
	if calls.Load() != 0 || len(sess.GetSemanticShadow()) != 0 || r.AsyncDroppedDisabled() != 1 {
		t.Fatalf("disabled mode records and persists nothing: %d persists, %d entries, %d dropped-disabled", calls.Load(), len(sess.GetSemanticShadow()), r.AsyncDroppedDisabled())
	}
}

// With no persister the delivery records exactly what it records with one;
// only the write-back is absent.
func TestOnAsync_WithoutAPersisterRecordsTheSameState(t *testing.T) {
	var calls atomic.Int32
	with := persisterRunner(t, config.DecisionModeShadow, countingPersister(&calls, nil))
	without := persisterRunner(t, config.DecisionModeShadow, nil)

	a, b := lifecycleSession("sess-with"), lifecycleSession("sess-without")
	reqA, in := asyncDelivery(a.ID)
	reqB, _ := asyncDelivery(b.ID)
	reqA.BindingKey = with.Bind(a)
	reqB.BindingKey = without.Bind(b)
	with.OnAsync(reqA, in, answeredAssessment())
	without.OnAsync(reqB, in, answeredAssessment())

	if len(a.GetSemanticShadow()) != 1 || len(b.GetSemanticShadow()) != 1 {
		t.Fatalf("shadow entries: with=%d without=%d, want 1 and 1", len(a.GetSemanticShadow()), len(b.GetSemanticShadow()))
	}
	if without.AsyncDroppedNoSession() != 0 || with.AsyncDroppedNoSession() != 0 {
		t.Fatal("neither delivery may be dropped")
	}
	if calls.Load() != 1 {
		t.Fatalf("persister calls = %d, want 1 for the runner that has one", calls.Load())
	}
}

// Persist must leave the live session Active even when the stored lifecycle
// moved on, so Runner.Bind (which refuses non-Active sessions) still accepts
// the session on its next request and async results keep landing.
func TestBind_StillAcceptsASessionAfterPersistSawAMovedOnStoredLifecycle(t *testing.T) {
	store := session.NewCopyStore()
	m := session.NewManager(store, time.Minute)
	var calls atomic.Int32
	r := persisterRunner(t, config.DecisionModeShadow, func(s *session.Session) {
		calls.Add(1)
		m.Persist(s)
	})

	sess := m.GetOrCreate("sess-bind", "http://b", "127.0.0.1")
	m.Complete("sess-bind") // another replica ended it: stored lifecycle is Completed
	m.Persist(sess)         // the request-end write-back

	if !sess.IsActive() {
		t.Fatalf("Persist flipped the live session to %v", sess.GetState())
	}
	req, in := asyncDelivery(sess.ID)
	req.BindingKey = r.Bind(sess)
	r.OnAsync(req, in, answeredAssessment())
	if r.AsyncDroppedNoSession() != 0 || len(sess.GetSemanticShadow()) != 1 || calls.Load() != 1 {
		t.Fatalf("Bind refused the session: dropped=%d shadow=%d persists=%d", r.AsyncDroppedNoSession(), len(sess.GetSemanticShadow()), calls.Load())
	}
}
