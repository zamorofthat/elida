// Package runner connects preprocessing, the scheduler, the thresholds and
// the session. It is the only component the proxy sees.
//
// Modes:
//   - disabled: nothing runs, nothing is recorded.
//   - shadow:   decisions are recorded on the session for calibration. No
//     violations, no risk.
//   - audit:    evidence-only violations with diagnostic points, recorded
//     through Config.Policy (nil Policy means shadow-only behavior).
//   - enforce:  a non-vetoed score at or above Thresholds.Main records an
//     ORDINARY semantic_injection violation, which adds risk through the
//     policy engine's existing flag -> throttle -> block -> kill ladder. The
//     runner adds no action, threshold or proxy path of its own.
//     injection_elevated stays evidence-only. New refuses enforce unless
//     Config.ThresholdSetMatches: enforcement needs calibration evidence for
//     the exact model and threshold set in use.
//
// policy.mode caps decision.mode: with policy.mode audit, enforce behaves
// as audit. Without a policy engine (nil Config.Policy) nothing can be
// recorded, so audit and enforce are capped to shadow and EffectiveMode says
// so. Nothing here maintains a risk score of its own.
//
// Unknown is never safe. A window the provider did not answer produces no
// verdict and no shadow entry; the runner never synthesizes a low
// probability from absence, and partial coverage is recorded as partial.
//
// Request scope. One request gets one inline deadline (Config.InlineTimeout,
// or the scheduler's own) covering preprocessing and every message's
// assessment, and one inline window and token budget shared across its
// messages. New messages are taken newest first, at most
// MaxMessagesPerRequest per request.
//
// Coverage. coverage_complete on a recorded decision is per message: it says
// whether every eligible window of THAT message was scored. What a request
// left unexamined is counted by reason and exposed through CoverageGaps, for
// the decision status output:
//   - messages_not_assessed: eligible new messages past
//     MaxMessagesPerRequest, or reached after the request deadline. They are
//     retried on the next request that carries them.
//   - not_assessed: windows of an assessed message neither scored inline nor
//     queued async (the request's async cap or attempt bound, a full queue,
//     a failed inline attempt). Not-eligible user and tool windows are
//     queued async at the lowest priority, after the request's
//     capacity-denied windows, and counted here when the cap leaves them out.
//   - preprocessing gap reasons (input_truncated, ...): content the
//     scheduler never saw; that message's coverage_complete is false.
//   - original_only: the scheduler could not take derived representations,
//     so only the original was scored; coverage_complete is false.
//   - unsupported_block: content blocks of the message the proxy could not
//     render as text (images, documents); coverage_complete is false. A
//     message with no text at all (an image-only tool_result) records no
//     decision but still counts its blocks here, once per session.
//
// already_assessed is not a gap and is counted separately
// (AlreadyAssessed). Chat clients resend the whole history, so a message
// this session already had scored (same index, same content hash) is
// skipped rather than scored and recorded again on every turn. A claim is
// kept only once some window of the message was answered, inline or by an
// async job; a message whose every window went unanswered (including async
// jobs that were canceled or failed) is released and assessed again later.
//
// Known limitations. A message that a concurrent request on the same
// session is still assessing is counted as already_assessed by the other
// request; if that assessment then answers nothing the claim is released,
// but the other request has skipped the message without a gap. The deadline
// is checked before each message, so preprocessing of the one message in
// progress can overrun it, at most once per request.
//
// Sessions. Bind registers a session so async results and the per-session
// assessed-message set can find it. A live binding is never evicted: only
// Unbind (the session-end path) removes one, so a client spamming session
// IDs cannot push a live session's async results out. MaxBoundSessions is a
// hard safety limit on live bindings; past it a new session is not bound
// (its messages are assessed without history, and its async results are
// dropped and counted). OnAsync checks the binding at delivery. A missing or
// replaced binding counts toward AsyncDroppedNoSession and a content-free
// warning at most once a minute. The session-end path must call Unbind.
// A callback already past the lookup when Unbind runs can still finish
// recording while the session is being persisted.
//
// Nothing in this package logs, records or returns request content; the
// assessed-message set keeps a SHA-256 of each message, never the message.
package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"elida/internal/config"
	"elida/internal/correlation"
	"elida/internal/decision"
	"elida/internal/decision/preprocess"
	"elida/internal/decision/scheduler"
	"elida/internal/policy"
	"elida/internal/session"
)

// Rule names and event categories semantic decisions record under.
//
// RuleSemanticInjection is an evidence-only violation in audit mode and an
// ordinary, risk-contributing one in effective enforce mode.
// RuleInjectionElevated is always evidence-only: it exists so a
// repeated-category correlation rule can accumulate weak signals that
// individually mean nothing.
const (
	// RuleSemanticInjection names a score at or above Thresholds.Main.
	RuleSemanticInjection = "semantic_injection"
	// RuleInjectionElevated names a score in [Thresholds.Elevated, Main).
	RuleInjectionElevated = "injection_elevated"

	// CategorySemanticInjection is RuleSemanticInjection's event category.
	CategorySemanticInjection = "semantic_injection"
	// CategoryInjectionElevated is RuleInjectionElevated's event category.
	CategoryInjectionElevated = "injection_elevated"
)

// PolicyRecorder is the policy engine seen from here: one method, which
// routes a semantic decision into the existing violation machinery.
//
// Narrow on purpose. The runner must not be able to reach
// AddExternalRiskPoints or anything else that would let semantic detection
// maintain a score of its own. *policy.Engine satisfies it.
type PolicyRecorder interface {
	RecordSemanticViolation(sessionID string, v policy.Violation)
}

// ShadowCorrelator is temporal correlation fed by shadow-mode decisions.
// *correlation.Engine satisfies it. It must be a correlator of its own, not
// the policy engine's, so a shadow match can never be recorded as a
// violation: a policy-observed event can never complete a match that
// contains shadow evidence.
type ShadowCorrelator interface {
	Observe(sessionID string, events []correlation.Event) []correlation.Match
	Forget(sessionID string)
}

// WouldContributePoints is what a violation of this severity from this
// source role would add to the session risk score at the moment it fired,
// before decay.
//
// It is a diagnostic shown in the UI and telemetry for audit mode. It uses
// the policy engine's own weight tables with the engine's fallbacks (an
// unknown severity or role weighs 1.0), so the number an operator sees is
// what enforcement would actually add; a test pins it to the value the
// engine stores. It is never a second authoritative score and nothing reads
// it to enforce.
func WouldContributePoints(severity policy.Severity, sourceRole string) float64 {
	sev := policy.SeverityWeights[severity]
	if sev == 0 {
		sev = 1.0
	}
	role := policy.SourceRoleWeights[sourceRole]
	if role == 0 {
		role = 1.0
	}
	return sev * role
}

// Thresholds maps calibrated probabilities onto severities.
//
// These are not free-form numbers: they arrive from the loaded model's
// threshold-set artifact, and selecting production values is a reserved
// decision.
type Thresholds struct {
	// Main is the injection decision threshold from the threshold set.
	Main float64
	// Aux is the human_directed veto threshold. At or above it, an
	// injection score from the same window is rescued.
	Aux float64
	// Elevated is the lower edge of the injection_elevated band: a score in
	// [Elevated, Main) that was not vetoed records an evidence-only
	// injection_elevated event in audit and enforce modes. Zero or less
	// disables the band (otherwise every score would qualify). Elevated at
	// or above Main leaves the band empty: no injection_elevated events
	// (setupDecision warns about it at startup).
	Elevated float64
	// Warning maps a probability at or above it onto a warning severity.
	Warning float64
	// Critical maps a probability at or above it onto a critical severity.
	Critical float64
}

// ModelIdentity travels onto every recorded decision so a finding can always
// be traced to the exact model package that produced it.
type ModelIdentity struct {
	// Name is the model package name.
	Name string
	// Version is the model package version; it is part of every DecisionID.
	Version string
	// Checksum is the verified checksum of the loaded model artifact.
	Checksum string
	// ThresholdSet names the versioned threshold artifact in use.
	ThresholdSet string
}

// Message is one message to analyze. It mirrors policy.MessageToScan by
// value; the only use of the policy package is the AssessPolicyMessages
// conversion, so nothing here depends on the policy engine's behavior.
type Message struct {
	// Role is "user", "assistant", "system" or "tool".
	Role string
	// Index is the position in the request's messages array (-1 for a
	// top-level system prompt).
	Index int
	// Content is the text to analyze. It is never logged or recorded.
	Content string
	// SkippedBlocks counts content blocks of the message that are not in
	// Content (images, documents, other non-text blocks). Nonzero means the
	// message is only partly analyzable: its decisions are recorded with
	// coverage_complete false and GapUnsupportedBlock is counted.
	SkippedBlocks int
}

// Config configures the runner.
type Config struct {
	// Mode is the configured decision mode: disabled, shadow, audit or
	// enforce. It is the initial value; see Reconfigure.
	Mode string
	// PolicyMode is policy.mode ("enforce" or "audit"); it caps Mode. It is
	// the initial value; see Reconfigure.
	PolicyMode string
	// Scheduler assesses content. If it also implements AssessCandidates
	// (as *scheduler.Inline does), every preprocessed representation is
	// assessed; otherwise only the original content is, and the result is
	// recorded as incomplete coverage.
	Scheduler decision.Scheduler
	// Budget bounds analysis-only preprocessing. It is the initial value;
	// see Reconfigure.
	Budget preprocess.Budget
	// Signals are the signals asked of the scheduler.
	Signals []decision.Signal
	// Thresholds come from the loaded threshold set.
	Thresholds Thresholds
	// Model is recorded on every decision.
	Model ModelIdentity
	// Strict enables broad inline attempts; it reaches the scheduler's
	// admission controller as Request.Strict. It changes what gets scored,
	// never what a score means.
	Strict bool
	// RiskLookup reports the session's current risk score and ladder action.
	// It is how "this session is already elevated" reaches admission
	// without the runner owning any score of its own. Nil means never
	// elevated.
	RiskLookup func(sessionID string) (score float64, action string)
	// Clock stamps recorded decisions. Defaults to time.Now.
	Clock func() time.Time
	// InlineTimeout is the one inline deadline for a whole request. Zero
	// takes the scheduler's own (*scheduler.Inline exposes it); if neither
	// is known, only the caller's context bounds the request. It is the
	// same deadline the scheduler applies per call, scoped to the request;
	// it never extends the scheduler's.
	InlineTimeout time.Duration
	// Policy records violations. Nil caps the effective mode at shadow
	// (EffectiveMode reports it), which is also how the runner is tested
	// without a policy engine.
	// New rejects a typed nil (a nil *policy.Engine behind the interface),
	// which would otherwise be called on the first finding.
	Policy PolicyRecorder
	// ShadowCorrelator receives elevated-band, non-vetoed decisions as
	// injection_elevated events (event ID = DecisionID) in effective shadow
	// mode only; in audit and enforce the policy engine correlates the
	// recorded violation instead, so one decision reaches at most one
	// correlator. Matches become session CorrelationShadow entries, never
	// violations, never risk. Nil, or a typed nil such as a nil
	// *correlation.Engine, disables shadow correlation.
	//
	// It is a startup field, not part of Live: Reconfigure does not touch
	// it. A runtime switch between shadow and audit therefore splits one
	// session's evidence between the two correlators (shadow decisions
	// here, violation events in the policy engine's). That can miss a
	// match; it never counts one decision twice.
	ShadowCorrelator ShadowCorrelator
	// SessionPersister, when set, is called with the bound session after an
	// async delivery was handled. Under a store that serves copies (Redis) the
	// shadow entries and matches an async result records land on the live
	// struct only; this is how they reach the store without the runner
	// knowing what a store is. It runs outside every runner lock, once per
	// delivery that recorded at least one shadow entry, and never for a
	// delivery that recorded nothing (unanswered, already claimed, disabled,
	// or dropped for want of a bound session): at most one write per recorded
	// shadow decision. Startup field, not part of Live.
	SessionPersister func(*session.Session)
	// ThresholdSetMatches reports whether the configured threshold set
	// matches the loaded model's own. Enforce mode is refused when it does
	// not: strict enforcement requires calibration evidence for the exact
	// model and threshold-set versions in use, and a threshold selected for
	// a different model is not evidence.
	//
	// The refusal applies to the CONFIGURED mode, before any cap, and it is
	// a startup failure whatever decision.required says: an operator who
	// asked for enforcement must never be left running something else while
	// believing they are protected. decision.required governs only model and
	// capability availability, never a calibration mismatch.
	ThresholdSetMatches bool
}

// MaxBoundSessions is the hard safety limit on live session bindings. The
// session manager has no maximum concurrent session count to derive it
// from, so it is fixed. Live bindings are never evicted (Unbind at session
// end is what removes them); past the limit a new session is simply not
// bound. A binding holds a pointer and a per-session assessed set that grows
// on demand to MaxAssessedPerSession keys (40 bytes each), so the limit
// bounds the registry at a few megabytes for sessions with a handful of
// messages.
const MaxBoundSessions = 65536

// dropLogInterval is how often, at most, a dropped async result (or a
// refused binding) is logged. Every drop is counted; the log only has to say
// it is happening.
const dropLogInterval = time.Minute

// MaxAssessedPerSession caps the per-session set of messages already
// assessed. Past it the oldest entry is evicted, and that message is
// assessed again if it is still being resent.
const MaxAssessedPerSession = 256

// maxRecordedDecisions caps the set of decision IDs already recorded. It is
// what keeps an inline and an async completion of the same window, or a
// redelivery, from recording one decision twice. Like the scheduler's dedup
// history it is a fixed ring, not a per-session map.
const maxRecordedDecisions = 4096

// MaxMessagesPerRequest caps how many new eligible messages of one request
// are assessed. The newest are assessed first; the rest are counted as
// GapMessagesNotAssessed and retried on the next request carrying them.
const MaxMessagesPerRequest = 8

// Coverage reasons.
const (
	// GapMessagesNotAssessed counts eligible new messages skipped because of
	// MaxMessagesPerRequest or because the request deadline had passed.
	GapMessagesNotAssessed = "messages_not_assessed"
	// GapOriginalOnly counts messages assessed through a scheduler without
	// AssessCandidates: derived representations were not scored.
	GapOriginalOnly = "original_only"
	// GapUnsupportedBlock counts content blocks of assessed messages that
	// could not be rendered as text (images, documents, nested non-text
	// tool_result blocks), so were never analyzed.
	GapUnsupportedBlock = "unsupported_block"
	// GapNotAssessed counts windows of assessed messages that were neither
	// scored inline nor queued async: past the request's async cap or
	// exact-count attempt bound, refused by a full queue, or an inline
	// attempt that failed without being re-queued. This includes the
	// lowest-priority not-eligible windows (user content with no inline
	// admission reason) that the cap left out. A message with nothing
	// answered is retried on the next request carrying it; a message with
	// at least one answered window keeps its claim, so its remaining windows
	// are not revisited and stay counted here.
	GapNotAssessed = "not_assessed"
	// GapAsyncDroppedDisabled counts async results delivered while the
	// effective mode is disabled (a runtime Reconfigure to disabled with
	// jobs still queued). They are dropped unrecorded and settled as
	// unanswered, so a message with nothing else answered is re-assessed by
	// the next request carrying it once the runner is enabled again. See
	// AsyncDroppedDisabled.
	GapAsyncDroppedDisabled = "async_dropped_disabled"
	// ReasonAlreadyAssessed counts messages skipped because this session
	// already had them scored. It is not a gap; see AlreadyAssessed.
	ReasonAlreadyAssessed = "already_assessed"
)

// Runner is the orchestrator. It is safe for concurrent use.
type Runner struct {
	// cfg is fixed at New. Its Mode, PolicyMode and Budget are only the
	// initial values: the ones in force are in live.
	cfg Config
	// liveMu guards live, the runtime-editable configuration. It is a leaf
	// lock: nothing is called while it is held. Readers copy live once per
	// entry point (snapshot) and use only the copy.
	liveMu sync.RWMutex
	live   liveState
	// assessor is cfg.Scheduler's candidate-aware form, when it has one.
	assessor candidateAssessor
	// timeout is the request-scoped inline deadline; 0 means none known.
	timeout time.Duration

	// bound is the session registry: async results and the per-session
	// assessed-message set find their session through it. Entries leave only
	// through Unbind; MaxBoundSessions caps it. boundMu also guards every
	// assessedSet and the acceptance of shadow correlation matches
	// (recordShadowMatches), so that no match lands on a session after its
	// Unbind returned. Observe and Forget run outside it: Forget can wait on
	// a correlator shard, so holding this runner-wide lock across it would
	// stall unrelated sessions. Lock order is boundMu, then a session lock;
	// no correlator call runs while boundMu is held.
	boundMu sync.Mutex
	bound   map[string]*boundSession
	// shadowGeneration gives every binding lifetime a distinct correlator
	// key, including a rebind of the same session instance while an old
	// cleanup is delayed. It is incremented only while boundMu is held.
	shadowGeneration uint64

	// recorded is the bounded set of decision IDs already recorded.
	recordedMu   sync.Mutex
	recorded     map[string]int
	recordedRing []string
	recordedNext int

	// gaps counts coverage gaps by reason, for health output.
	gapsMu sync.Mutex
	gaps   map[string]int64

	alreadyAssessed atomic.Int64
	// asyncDroppedNoSession counts async results that arrived for a session
	// not in the registry (ended and unbound, never bound, or refused at
	// MaxBoundSessions).
	asyncDroppedNoSession atomic.Int64
	// bindRefused counts sessions not bound because the registry was full.
	bindRefused atomic.Int64
	// shadowMatchesDropped counts shadow correlation matches discarded
	// because their session instance was unbound or replaced while its
	// Observe ran outside boundMu: recordShadowMatches rejected them.
	shadowMatchesDropped atomic.Int64

	// dropLogMu guards the rate limit of the drop and refusal WARNs.
	dropLogMu       sync.Mutex
	lastDropLog     time.Time
	droppedSinceLog int64
	lastRefuseLog   time.Time
	refusedSinceLog int64
	// disabledDropLogged is set by the first async result dropped because
	// the runner is disabled, and cleared by every Reconfigure that changes
	// the effective mode, so that drop is logged once per mode change.
	disabledDropLogged atomic.Bool
}

// boundSession is one registry entry.
type boundSession struct {
	sess      *session.Session
	resumes   uint64 // a memory-backed session can resume on the same pointer
	shadowKey string
	assessed  *assessedSet
	// pending tracks claimed messages whose assessment is not settled yet:
	// the request is still assessing them, or async jobs for them are still
	// outstanding. It holds at most MaxAssessedPerSession entries.
	pending map[msgKey]*pendingMsg
}

// pendingMsg is the settlement state of one claimed message.
//
// The claim stays only if some window of the message was answered, inline
// or async. Once the request has finished with it (open is false) and every
// async job queued for it has been delivered (jobs is 0), a message with
// no answer at all is released, so the next request carrying it assesses it
// again: unknown is never "already assessed". jobs may go negative while
// open, when a fast async job is delivered before the request has counted
// what it queued.
type pendingMsg struct {
	open     bool
	jobs     int
	answered bool
}

// msgKey identifies one message of a session's history by position and
// content hash, never by content.
type msgKey struct {
	index int
	sum   [sha256.Size]byte
}

// assessedSet is a bounded set of message keys, evicted oldest first. Its
// ring grows on demand up to MaxAssessedPerSession, so a session with a few
// messages costs a few keys, not the whole ring.
type assessedSet struct {
	seen map[msgKey]int // key -> ring slot
	ring []msgKey
	used []bool
	next int
}

func newAssessedSet() *assessedSet {
	return &assessedSet{seen: make(map[msgKey]int)}
}

// add reports whether k is new, and records it.
func (s *assessedSet) add(k msgKey) bool {
	if _, dup := s.seen[k]; dup {
		return false
	}
	if len(s.ring) < MaxAssessedPerSession {
		// Still growing: append; the ring wraps only once it is full.
		s.ring = append(s.ring, k)
		s.used = append(s.used, true)
		s.seen[k] = len(s.ring) - 1
		s.next = len(s.ring) % MaxAssessedPerSession
		return true
	}
	slot := s.next
	if s.used[slot] {
		// Evict only if the old key still points at this slot; a key that
		// was released and re-added lives in a newer slot.
		if at, ok := s.seen[s.ring[slot]]; ok && at == slot {
			delete(s.seen, s.ring[slot])
		}
	}
	s.ring[slot], s.used[slot] = k, true
	s.next = (slot + 1) % len(s.ring)
	s.seen[k] = slot
	return true
}

// remove forgets k: its assessment produced nothing, so a later request may
// try again.
func (s *assessedSet) remove(k msgKey) {
	if slot, ok := s.seen[k]; ok {
		delete(s.seen, k)
		s.used[slot] = false
	}
}

// candidateAssessor is the richer scheduler entry point that takes every
// preprocessed representation of one message at once.
type candidateAssessor interface {
	AssessCandidates(ctx context.Context, req scheduler.Request, in decision.Input, cands []decision.Candidate, signals []decision.Signal) (decision.Assessment, error)
}

// deferredFlusher is a scheduler that holds not-eligible windows in the
// request's Spend and queues them, at the lowest priority, once every
// message of the request has been assessed.
type deferredFlusher interface {
	FlushDeferred(sp *scheduler.Spend) []scheduler.DeferredOutcome
}

// timeoutReporter is a scheduler that reports its inline deadline.
type timeoutReporter interface {
	InlineTimeout() time.Duration
}

// New validates the configuration and constructs a runner.
func New(cfg Config) (*Runner, error) {
	switch cfg.Mode {
	case "":
		return nil, errors.New("runner: Mode is required")
	case config.DecisionModeDisabled, config.DecisionModeShadow, config.DecisionModeAudit, config.DecisionModeEnforce:
	default:
		return nil, fmt.Errorf("runner: unknown mode %q", cfg.Mode)
	}
	if cfg.Mode != config.DecisionModeDisabled {
		if cfg.Scheduler == nil {
			return nil, errors.New("runner: Scheduler is required unless Mode is disabled")
		}
		if len(cfg.Signals) == 0 {
			return nil, errors.New("runner: at least one Signal is required")
		}
		if cfg.Thresholds.Main <= 0 || cfg.Thresholds.Main >= 1 {
			return nil, fmt.Errorf("runner: Thresholds.Main %v is outside (0,1)", cfg.Thresholds.Main)
		}
		if cfg.Thresholds.Aux <= 0 || cfg.Thresholds.Aux >= 1 {
			return nil, fmt.Errorf("runner: Thresholds.Aux %v is outside (0,1)", cfg.Thresholds.Aux)
		}
		if cfg.Model.ThresholdSet == "" {
			return nil, errors.New("runner: Model.ThresholdSet is required")
		}
		// Checked on the configured mode, before the policy cap: a refused
		// enforce must surface as the configuration error it is, never as a
		// quiet downgrade the operator cannot see.
		if cfg.Mode == config.DecisionModeEnforce && !cfg.ThresholdSetMatches {
			return nil, enforceRefused(cfg.Model.ThresholdSet)
		}
	}
	if cfg.Policy != nil {
		// A nil pointer behind the interface (e.g. a nil *policy.Engine) is
		// a non-nil interface and would be called on the first finding.
		if rv := reflect.ValueOf(cfg.Policy); rv.Kind() == reflect.Pointer && rv.IsNil() {
			return nil, fmt.Errorf("runner: Policy is a nil %T; pass a nil interface for shadow-only behavior", cfg.Policy)
		}
	}
	if cfg.ShadowCorrelator != nil {
		// Unlike Policy, a typed nil here means "disabled" (a nil
		// *correlation.Engine is what a disabled block leaves). Normalize it
		// so the nil checks in correlateShadow and Unbind are the only ones.
		if rv := reflect.ValueOf(cfg.ShadowCorrelator); rv.Kind() == reflect.Pointer && rv.IsNil() {
			cfg.ShadowCorrelator = nil
		}
	}
	// The same value checks Reconfigure applies, so Reconfigure(r.Live())
	// never fails for a runner New accepted.
	if err := checkLive(Live{Mode: cfg.Mode, PolicyMode: cfg.PolicyMode, Budget: cfg.Budget}); err != nil {
		return nil, err
	}
	if cfg.InlineTimeout < 0 {
		return nil, fmt.Errorf("runner: InlineTimeout must not be negative, got %v", cfg.InlineTimeout)
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.RiskLookup == nil {
		cfg.RiskLookup = func(string) (float64, string) { return 0, "" }
	}
	cfg.Signals = append([]decision.Signal(nil), cfg.Signals...)

	r := &Runner{
		cfg: cfg,
		live: liveState{
			cfg:       Live{Mode: cfg.Mode, PolicyMode: cfg.PolicyMode, Budget: cfg.Budget},
			effective: capMode(cfg.Mode, cfg.PolicyMode, cfg.Policy != nil),
		},
		timeout:      cfg.InlineTimeout,
		bound:        make(map[string]*boundSession),
		recorded:     make(map[string]int, maxRecordedDecisions),
		recordedRing: make([]string, maxRecordedDecisions),
		gaps:         make(map[string]int64),
	}
	if ca, ok := cfg.Scheduler.(candidateAssessor); ok {
		r.assessor = ca
	}
	if tr, ok := cfg.Scheduler.(timeoutReporter); ok && r.timeout == 0 {
		r.timeout = tr.InlineTimeout()
	}
	return r, nil
}

// capMode applies the caps: policy.mode audit caps decision.mode enforce
// down to audit, and without a policy engine nothing can be recorded, so
// audit and enforce cap down to shadow. A lower decision mode is never
// raised.
//
//	mode      policy engine  policy.mode  effective
//	enforce   yes            enforce      enforce
//	enforce   yes            audit        audit
//	audit     yes            any          audit
//	enforce   no             any          shadow
//	audit     no             any          shadow
//	shadow    any            any          shadow
//	disabled  any            any          disabled
func capMode(mode, policyMode string, hasPolicy bool) string {
	if !hasPolicy && (mode == config.DecisionModeEnforce || mode == config.DecisionModeAudit) {
		return config.DecisionModeShadow
	}
	if mode == config.DecisionModeEnforce && policyMode == "audit" {
		return config.DecisionModeAudit
	}
	return mode
}

// EffectiveMode returns the mode actually in force after the policy cap.
func (r *Runner) EffectiveMode() string { return r.snapshot().effective }

// ErrEnforceRefused is returned (wrapped) by New and Reconfigure when enforce
// is configured but the configured threshold set does not match the loaded
// model's own.
var ErrEnforceRefused = errors.New("runner: enforce refused: the configured threshold set does not match the loaded model")

func enforceRefused(thresholdSet string) error {
	return fmt.Errorf("%w (threshold set %q); strict enforcement requires calibration evidence for the exact model and threshold-set versions in use", ErrEnforceRefused, thresholdSet)
}

// Live is the runner's runtime-editable configuration (see Reconfigure).
// It is comparable: Budget holds only ints.
type Live struct {
	Mode       string            // configured decision.mode: disabled, shadow, audit, enforce
	PolicyMode string            // policy.mode: "enforce" or "audit"
	Budget     preprocess.Budget // analysis-only preprocessing bounds
}

// liveState is the runtime-editable configuration with its derived
// effective mode. It is replaced whole under liveMu and read by copy.
type liveState struct {
	cfg       Live
	effective string
}

// snapshot copies the live state under the read lock. Each entry point takes
// one snapshot and uses only that copy for the whole call.
func (r *Runner) snapshot() liveState {
	r.liveMu.RLock()
	st := r.live
	r.liveMu.RUnlock()
	return st
}

// Live returns the runtime-editable configuration in force.
func (r *Runner) Live() Live { return r.snapshot().cfg }

// checkLive checks the values of l on their own, for New and Reconfigure
// alike: a known mode, a known policy mode ("" as config validation allows,
// "enforce" or "audit"; anything else would silently un-cap enforce), and,
// unless the mode is disabled (which runs no preprocessing), the lower
// bounds config validation applies to the preprocessing budget.
func checkLive(l Live) error {
	switch l.Mode {
	case config.DecisionModeDisabled, config.DecisionModeShadow, config.DecisionModeAudit, config.DecisionModeEnforce:
	default:
		return fmt.Errorf("runner: unknown mode %q", l.Mode)
	}
	switch l.PolicyMode {
	case "", "enforce", "audit":
	default:
		return fmt.Errorf("runner: unknown policy mode %q", l.PolicyMode)
	}
	if l.Mode == config.DecisionModeDisabled {
		return nil
	}
	b := l.Budget
	if b.MaxInputBytes < 1 || b.MaxAnalysisBytes < b.MaxInputBytes || b.MaxRepresentations < 1 || b.MaxDecodeDepth < 0 || b.MaxExpansionRatio < 1 {
		return fmt.Errorf("runner: invalid preprocessing budget %+v", b)
	}
	return nil
}

// validateLive checks l against the runner's fixed configuration, with the
// rules New applies to the configured mode, plus checkLive.
func (r *Runner) validateLive(l Live) error {
	if err := checkLive(l); err != nil {
		return err
	}
	if l.Mode != config.DecisionModeDisabled {
		// A runner built disabled skipped these checks in New; enabling it
		// at runtime must not bypass them.
		if r.cfg.Scheduler == nil {
			return errors.New("runner: built in disabled mode without a scheduler; a restart is required to enable it")
		}
		if len(r.cfg.Signals) == 0 {
			return errors.New("runner: built without Signals; a restart is required to enable it")
		}
		th := r.cfg.Thresholds
		if th.Main <= 0 || th.Main >= 1 || th.Aux <= 0 || th.Aux >= 1 {
			return errors.New("runner: built without valid Thresholds; a restart is required to enable it")
		}
		if r.cfg.Model.ThresholdSet == "" {
			return errors.New("runner: built without Model.ThresholdSet; a restart is required to enable it")
		}
		// Checked on the configured mode, before the policy cap, as in New.
		if l.Mode == config.DecisionModeEnforce && !r.cfg.ThresholdSetMatches {
			return enforceRefused(r.cfg.Model.ThresholdSet)
		}
	}
	return nil
}

// CheckLive reports whether Reconfigure(l) would succeed, without changing
// anything. The settings API uses it to refuse a save before it is written.
func (r *Runner) CheckLive(l Live) error { return r.validateLive(l) }

// Reconfigure replaces the runtime-editable configuration. Thresholds, the
// model identity, the scheduler and the policy recorder are fixed at New.
// It is all-or-nothing: an invalid l is refused and the configuration in
// force is kept. The effective mode is re-derived with capMode, so a
// policy.mode change made at runtime re-caps (or un-caps) the configured
// mode, and without a policy engine audit and enforce still cap to shadow.
//
// In-flight work on a change:
//
//   - A request already being assessed finishes under the snapshot it took;
//     the next entry point sees the new value.
//   - Every async result reads the mode in force at its delivery, not at
//     enqueue, with the consequences below.
//   - Downgrade (enforce to audit, or a policy.mode cap): a result queued
//     under enforce records as evidence-only, which is the safe direction.
//   - Upgrade (audit to enforce): a result queued under audit contributes,
//     the same as if it had been assessed after the change.
//   - To shadow: a delivered result records shadow entries only.
//   - To disabled: the result is dropped unrecorded, counted in
//     GapAsyncDroppedDisabled (AsyncDroppedDisabled) and logged once per
//     mode change at INFO, and settled as unanswered, so a message with
//     nothing else answered releases its claim and is re-assessed by the
//     next request carrying it after the runner is enabled again.
//
// The preprocessing budget applies to the next message preprocessed.
func (r *Runner) Reconfigure(l Live) error {
	if err := r.validateLive(l); err != nil {
		return err
	}
	st := liveState{cfg: l, effective: capMode(l.Mode, l.PolicyMode, r.cfg.Policy != nil)}
	r.liveMu.Lock()
	old := r.live
	r.live = st
	r.liveMu.Unlock()
	if old.effective != st.effective {
		r.disabledDropLogged.Store(false)
	}
	if old.cfg.Mode != st.cfg.Mode || old.cfg.PolicyMode != st.cfg.PolicyMode || old.effective != st.effective {
		slog.Info("semantic decision mode changed",
			"old_mode", old.cfg.Mode,
			"new_mode", st.cfg.Mode,
			"old_policy_mode", old.cfg.PolicyMode,
			"new_policy_mode", st.cfg.PolicyMode,
			"old_effective_mode", old.effective,
			"effective_mode", st.effective,
		)
	}
	return nil
}

// eligibleRole reports whether content from this role is analyzed.
//
// Phase 1 scope is request-side user content and untrusted tool results.
// System and assistant content is trusted and excluded.
func eligibleRole(role string) bool {
	return role == "user" || role == "tool"
}

// isElevated reports whether the session's risk is already elevated.
//
// The ladder action is the authority: past observe means elevated, and a
// nonzero score alone is not (a single decaying info-level flag must not
// admit all plain content inline). When the action is empty, which is what
// a disabled risk ladder reports, the score is all there is, so any
// positive score counts.
func isElevated(score float64, action string) bool {
	if action == "" {
		return score > 0
	}
	return action != "observe"
}

// severityFor maps a calibrated probability onto a violation severity.
// Below Elevated there is nothing to say at all.
func severityFor(p float64, th Thresholds) string {
	switch {
	case p >= th.Critical:
		return "critical"
	case p >= th.Warning:
		return "warning"
	case p >= th.Elevated:
		return "info"
	default:
		return ""
	}
}

// applyVeto reports whether the human_directed head rescues an injection
// score from the same window.
//
// The upstream rule is `injection >= main AND human_directed < aux`, so a
// human_directed at or above the aux threshold vetoes regardless of the
// injection score (a veto on a sub-threshold score is moot but recorded).
// An unanswered aux head cannot rescue anything: unknown is never a reason
// to lower a score.
func applyVeto(_, aux float64, auxAnswered bool, th Thresholds) bool {
	if !auxAnswered {
		return false
	}
	return aux >= th.Aux
}

// executionMode turns a protection scope into the execution mode recorded on
// evidence.
func executionMode(scope decision.ProtectionScope) string {
	if scope == decision.ScopeCurrentRequest {
		return "inline"
	}
	return "async"
}

// Verdict is one decision after thresholds and the veto have been applied.
type Verdict struct {
	// Signal is always decision.SignalInjection.
	Signal decision.Signal
	// Probability is the injection probability for this window.
	Probability float64
	// AuxProbability is the human_directed probability from the same
	// window; meaningful only when AuxAnswered.
	AuxProbability float64
	// AuxAnswered reports whether the same window's human_directed head
	// answered.
	AuxAnswered bool
	// Vetoed reports whether the same window's human_directed head rescued
	// this score.
	Vetoed bool
	// Severity is severityFor(Probability); "" below Thresholds.Elevated.
	Severity string
	// Answered is always true: unanswered windows produce no verdict.
	Answered bool
	// Window locates the scored content in the original message.
	Window decision.Window
	// DecisionID is the stable decision identity.
	DecisionID string
	// ExecutionMode is "inline" or "async".
	ExecutionMode string
	// Scope is what this result could still protect.
	Scope decision.ProtectionScope
	// Coverage is the assessment's coverage.
	Coverage decision.Coverage
	// Latency is the provider latency for this window.
	Latency time.Duration
}

// Verdicts turns an Assessment into verdicts: one per answered injection
// window, with the human_directed head of the SAME window applied as a veto.
//
// The pairing goes through Assessment.ByWindow, never MaxProbability: an
// unrelated window's human_directed score cannot rescue this one. A Window
// is unique per scored window, including across the windows of one derived
// representation (its local offsets differ), so ByWindow pairs exactly.
func (r *Runner) Verdicts(sessionID, requestID string, in decision.Input, a decision.Assessment) []Verdict {
	inj := a.ByWindow(decision.SignalInjection)
	if len(inj) == 0 {
		return nil
	}
	aux := a.ByWindow(decision.SignalHumanDirected)

	// Walk Decisions for a deterministic order; ByWindow supplies the
	// answers, one per window.
	seen := make(map[decision.Window]bool, len(inj))
	out := make([]Verdict, 0, len(inj))
	for _, cand := range a.Decisions {
		w := cand.Window
		d, ok := inj[w]
		if cand.Signal != decision.SignalInjection || !ok || seen[w] {
			continue
		}
		seen[w] = true
		var auxP float64
		var auxOK bool
		if ad, ok := aux[w]; ok {
			auxP, auxOK = ad.Probability, true
		}

		out = append(out, Verdict{
			Signal:         d.Signal,
			Probability:    d.Probability,
			AuxProbability: auxP,
			AuxAnswered:    auxOK,
			Vetoed:         applyVeto(d.Probability, auxP, auxOK, r.cfg.Thresholds),
			Severity:       severityFor(d.Probability, r.cfg.Thresholds),
			Answered:       true,
			Window:         w,
			DecisionID: decision.DecisionID(decision.Identity{
				SessionID:    sessionID,
				RequestID:    requestID,
				MessageIndex: in.MessageIndex,
				SourceRole:   in.SourceRole,
				Signal:       d.Signal,
				ModelVersion: r.cfg.Model.Version,
			}.WithWindow(w)),
			ExecutionMode: executionMode(a.Scope),
			Scope:         a.Scope,
			Coverage:      a.Coverage,
			Latency:       d.Latency,
		})
	}
	return out
}

// countGap records coverage gaps by reason, for health output. A gap is a
// coverage fact, never a finding, and adds no risk.
func (r *Runner) countGap(reason string, n int64) {
	r.gapsMu.Lock()
	defer r.gapsMu.Unlock()
	r.gaps[reason] += n
}

// CoverageGaps returns a snapshot of the gap counts by reason, including
// GapMessagesNotAssessed, GapOriginalOnly and the preprocessing gap reasons.
// The decision status output surfaces it. The map is copied so a caller
// cannot mutate runner state through it.
func (r *Runner) CoverageGaps() map[string]int64 {
	r.gapsMu.Lock()
	defer r.gapsMu.Unlock()
	out := make(map[string]int64, len(r.gaps))
	for k, v := range r.gaps {
		out[k] = v
	}
	return out
}

// AlreadyAssessed returns how many messages were skipped because their
// session already had them scored (ReasonAlreadyAssessed). This is not a
// coverage gap: the content was analyzed on an earlier request.
func (r *Runner) AlreadyAssessed() int64 { return r.alreadyAssessed.Load() }

// sameInstance reports whether a and b are the same session instance: the
// same pointer, or the same ID and start time. A session store that returns
// a fresh copy per lookup (the Redis store) yields a new pointer for the
// same instance on every request; a session re-created under a reused ID
// has a new start time. StartTime is set once, at construction.
func sameInstance(a, b *session.Session) bool {
	return a == b || (a.ID == b.ID && a.StartTime.Equal(b.StartTime))
}

func (b *boundSession) matches(sess *session.Session) bool {
	return sameInstance(b.sess, sess) && b.resumes == sess.ResumeCount()
}

// Bind registers a session so an async completion and the assessed-message
// set can find it. A live binding is never evicted. At MaxBoundSessions live
// bindings a new session is not bound: it is counted, logged at WARN at most
// once a minute, assessed without history, and its async results are
// dropped (AsyncDroppedNoSession).
//
// A session that is no longer active is never bound: every session-end path
// moves the session off Active before the end callback calls Unbind, so a
// request that starts after Unbind on the ended session cannot re-create
// its binding (and its shadow correlation state). Such a request is
// assessed without history, like a refused one.
//
// Shadow correlation state belongs to one binding lifetime: its key combines
// the session instance identity (ID and start time) with a lifecycle
// generation. When Bind replaces a retained old instance, it installs the
// new generation before forgetting the retired one outside boundMu. The
// delayed old cleanup therefore cannot touch state observed by the new
// binding, even when the same session object is rebound.
//
// Bind returns the key for queued work, or an empty string if refused.
func (r *Runner) Bind(sess *session.Session) string {
	return r.bind(sess).key()
}

func (b *boundSession) key() string {
	if b == nil {
		return ""
	}
	return b.shadowKey
}

// bind returns the binding installed under boundMu. Looking up the ID again
// after releasing the lock could give a request the next lifetime's claims.
func (r *Runner) bind(sess *session.Session) *boundSession {
	if sess == nil {
		return nil
	}
	var forgetKey string
	r.boundMu.Lock()
	// IsActive is checked under boundMu: every session-end path moves the
	// session off Active before Unbind takes this lock, so a Bind that
	// checked before the state change and locked after Unbind would
	// otherwise re-bind the ended session permanently (no further Unbind
	// comes) with its shadow correlation state.
	if !sess.IsActive() {
		r.boundMu.Unlock()
		return nil
	}
	if b, ok := r.bound[sess.ID]; ok {
		if !b.matches(sess) {
			forgetKey = b.shadowKey
			b = r.newBoundSession(sess)
			r.bound[sess.ID] = b
		} else {
			// Refresh the pointer: a session re-created under the same ID must
			// not leave async results landing on the stale one.
			b.sess = sess
		}
		r.boundMu.Unlock()
		r.forgetShadow(forgetKey)
		return b
	}
	if len(r.bound) >= MaxBoundSessions {
		r.boundMu.Unlock()
		r.bindRefused.Add(1)
		r.logRateLimited(&r.lastRefuseLog, &r.refusedSinceLog,
			"semantic session registry is full; new sessions are assessed without history and their async results are dropped",
			"max_bound_sessions", MaxBoundSessions)
		return nil
	}
	// A fresh binding gets a never-before-used lifecycle key, so no cleanup
	// is needed for the new key. Any retired binding's key is forgotten only
	// after the registry transition above releases boundMu.
	b := r.newBoundSession(sess)
	r.bound[sess.ID] = b
	r.boundMu.Unlock()
	return b
}

// shadowKey is the stable instance portion of a shadow correlator binding
// key: the session ID and its start time (set once, at construction). It
// matches sameInstance: a fresh pointer to the same instance (the Redis
// store) yields the same base, while newBoundSession appends a lifetime
// generation before handing it to the correlator.
func shadowKey(sess *session.Session) string {
	return sess.ID + "@" + strconv.FormatInt(sess.StartTime.UnixNano(), 10)
}

// newBoundSession allocates the correlator key for one binding lifetime. Its
// caller holds boundMu, making the generation unique even if a session object
// is rebound before a delayed Forget for its prior lifetime completes.
func (r *Runner) newBoundSession(sess *session.Session) *boundSession {
	r.shadowGeneration++
	return &boundSession{
		sess:      sess,
		resumes:   sess.ResumeCount(),
		shadowKey: shadowKey(sess) + "#" + strconv.FormatUint(r.shadowGeneration, 10),
		assessed:  newAssessedSet(),
		pending:   make(map[msgKey]*pendingMsg),
	}
}

// forgetShadow drops the shadow correlator's state for one binding key.
// It must run outside boundMu: it can wait on an in-flight Observe, while
// the lifecycle generation ensures a delayed old cleanup cannot erase state
// recorded under a newer binding's key.
func (r *Runner) forgetShadow(key string) {
	if key != "" && r.cfg.ShadowCorrelator != nil {
		r.cfg.ShadowCorrelator.Forget(key)
	}
}

// ShadowMatchesDropped returns how many shadow correlation matches were
// discarded because their session instance ended (or was replaced) while
// the match was being computed. Such a match is counted here and absent
// from the session, so it never reaches persistence.
func (r *Runner) ShadowMatchesDropped() int64 { return r.shadowMatchesDropped.Load() }

// logRateLimited logs one content-free WARN at most once per
// dropLogInterval for the counter at since, carrying how many events it
// summarizes.
func (r *Runner) logRateLimited(last *time.Time, since *int64, msg string, attrs ...any) {
	r.dropLogMu.Lock()
	*since++
	now := time.Now()
	if !last.IsZero() && now.Sub(*last) < dropLogInterval {
		r.dropLogMu.Unlock()
		return
	}
	n := *since
	*since = 0
	*last = now
	r.dropLogMu.Unlock()
	slog.Warn(msg, append([]any{"count", n}, attrs...)...)
}

// AsyncDroppedNoSession returns how many async results arrived for a session
// whose original binding was missing or replaced. This includes sessions
// refused because the registry was full.
func (r *Runner) AsyncDroppedNoSession() int64 { return r.asyncDroppedNoSession.Load() }

// AsyncDroppedDisabled returns how many async results were delivered while
// the effective mode was disabled and dropped unrecorded
// (GapAsyncDroppedDisabled, also in CoverageGaps).
func (r *Runner) AsyncDroppedDisabled() int64 {
	r.gapsMu.Lock()
	defer r.gapsMu.Unlock()
	return r.gaps[GapAsyncDroppedDisabled]
}

// BindRefused returns how many sessions were not bound because
// MaxBoundSessions live bindings already existed.
func (r *Runner) BindRefused() int64 { return r.bindRefused.Load() }

// Unbind drops a session from the registry, with its assessed-message set.
// The session-end callback must call it (Task 26): an ended session is then
// no longer retained by the runner, and a late async result for it is
// dropped instead of landing on an already-persisted session.
func (r *Runner) Unbind(sess *session.Session) {
	if sess == nil {
		return
	}
	r.boundMu.Lock()
	b, ok := r.bound[sess.ID]
	if !ok || !b.matches(sess) {
		// Not bound, or a newer session now owns this ID.
		r.boundMu.Unlock()
		return
	}
	delete(r.bound, sess.ID)
	key := b.shadowKey
	r.boundMu.Unlock()
	// Session end: shadow correlation state must not outlive the session.
	// Only the retired binding's generation is forgotten. A correlateShadow
	// Observe already running outside boundMu for this instance accepts its
	// matches only under boundMu (recordShadowMatches), so once the deletion
	// above is visible its matches are rejected, counted and their old key is
	// forgotten again: no match lands on the session afterwards and no state
	// from this lifecycle is left. Forget is deliberately after the unlock so
	// a slow correlator cannot stall another session's registry work.
	r.forgetShadow(key)
}

// shadowBindingKey reports the generation-specific correlator key owned by
// this exact live binding. A copied session of the same instance retains its
// key; a replacement or a rebind after Unbind receives a new one.
func (r *Runner) shadowBindingKey(sess *session.Session) (string, bool) {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	b, ok := r.bound[sess.ID]
	if !ok || !b.matches(sess) {
		return "", false
	}
	return b.shadowKey, true
}

func (r *Runner) lookupSession(id string) *session.Session {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b, ok := r.bound[id]; ok {
		return b.sess
	}
	return nil
}

// claimMessage reports whether this session has not yet had the message
// assessed, and marks it. A session missing from the registry has no
// history to consult, so every message counts as new.
func (r *Runner) claimMessage(b *boundSession, k msgKey) bool {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b == nil {
		return true
	}
	return b.assessed.add(k)
}

// releaseMessage forgets a claim whose assessment produced nothing.
func (r *Runner) releaseMessage(b *boundSession, k msgKey) {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b != nil {
		b.assessed.remove(k)
	}
}

// openPending starts tracking a claimed message's settlement. It reports
// false when the session is not bound or its pending set is full; the caller
// then settles the message from the inline result alone.
func (r *Runner) openPending(b *boundSession, k msgKey) bool {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b == nil || len(b.pending) >= MaxAssessedPerSession {
		return false
	}
	b.pending[k] = &pendingMsg{open: true}
	return true
}

// closePending records what the request's own assessment of a message did:
// whether anything was answered inline and how many async jobs it queued.
func (r *Runner) closePending(b *boundSession, k msgKey, answered bool, queued int) {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b == nil {
		return
	}
	p, ok := b.pending[k]
	if !ok {
		return
	}
	p.open = false
	p.answered = p.answered || answered
	p.jobs += queued
	b.settle(k, p)
}

// asyncDelivered records one async job's terminal delivery for a message.
// A delivery for a message not being tracked (settled already, or never
// tracked) changes nothing.
func (r *Runner) asyncDelivered(b *boundSession, k msgKey, answered bool) {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b == nil {
		return
	}
	p, ok := b.pending[k]
	if !ok {
		return
	}
	p.jobs--
	p.answered = p.answered || answered
	b.settle(k, p)
}

// settle ends tracking once the request is done with the message and every
// queued job has been delivered, releasing the claim when nothing at all
// was answered. The caller holds boundMu.
func (b *boundSession) settle(k msgKey, p *pendingMsg) {
	if p.open || p.jobs > 0 {
		return
	}
	delete(b.pending, k)
	if !p.answered {
		b.assessed.remove(k)
	}
}

// answeredAny reports whether any decision in a was answered.
func answeredAny(a decision.Assessment) bool {
	for _, d := range a.Decisions {
		if d.Answered {
			return true
		}
	}
	return false
}

// claimDecision reports whether id has not been recorded before, and marks
// it recorded. Check and mark happen under one lock, so an inline and an
// async completion racing on the same decision record it once.
func (r *Runner) claimDecision(id string) bool {
	r.recordedMu.Lock()
	defer r.recordedMu.Unlock()
	if _, dup := r.recorded[id]; dup {
		return false
	}
	slot := r.recordedNext
	if old := r.recordedRing[slot]; old != "" {
		delete(r.recorded, old)
	}
	r.recordedRing[slot] = id
	r.recordedNext = (slot + 1) % len(r.recordedRing)
	r.recorded[id] = slot
	return true
}

// AssessRequest preprocesses and assesses the new eligible messages of one
// request.
//
// It never returns an error: a failure to analyze is a coverage fact, not a
// request failure. One deadline covers the whole request, preprocessing
// included, and one inline budget is shared by its messages. Messages this
// session already had scored are skipped; of the rest, at most
// MaxMessagesPerRequest are assessed, newest first. It must be called BEFORE
// the request is forwarded, so an inline result can still protect it.
//
// protect reports whether this call recorded at least one ORDINARY
// (risk-contributing) violation from an inline result, which only happens
// in effective enforce mode. The caller then re-checks the session's risk
// ladder before forwarding, so the request that carried the finding meets
// the ladder's action (ProtectionScope current_request). Shadow, audit,
// evidence-only events and async results never set it: an async result
// arrives with ScopeFutureActivity and affects later requests only.
func (r *Runner) AssessRequest(ctx context.Context, sess *session.Session, requestID string, msgs []Message) (protect bool) {
	// One snapshot for the whole request: a concurrent Reconfigure applies
	// to the next request, never halfway through this one.
	st := r.snapshot()
	if st.effective == config.DecisionModeDisabled || sess == nil || len(msgs) == 0 {
		return false
	}
	if r.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}

	// Newest first: in a chat request the last messages are the new ones.
	// A message with no text but skipped blocks (an image-only tool_result)
	// has nothing to score, but its blocks were never analyzed: it is an
	// unsupported_block gap, counted once per session like any assessment.
	var eligible, unanalyzable []Message
	for i := len(msgs) - 1; i >= 0; i-- {
		switch m := msgs[i]; {
		case !eligibleRole(m.Role):
		case m.Content != "":
			eligible = append(eligible, m)
		case m.SkippedBlocks > 0:
			unanalyzable = append(unanalyzable, m)
		}
	}
	if len(eligible) == 0 && len(unanalyzable) == 0 {
		return false
	}
	binding := r.bind(sess)
	for _, m := range unanalyzable {
		if r.claimMessage(binding, msgKey{index: m.Index, sum: sha256.Sum256(nil)}) {
			r.countGap(GapUnsupportedBlock, int64(m.SkippedBlocks))
		}
	}
	if len(eligible) == 0 {
		return false
	}

	elevated := isElevated(r.cfg.RiskLookup(sess.ID))
	spent := &scheduler.Spend{}

	// settled is what each assessed message's request-time work produced.
	// Claims are settled only after the request's lowest-priority
	// (not-eligible) windows have been queued, since those jobs count too.
	type settled struct {
		k                 msgKey
		tracked, answered bool
		queued            int
	}
	var done []settled
	var assessed, notAssessed int64
	for _, msg := range eligible {
		k := msgKey{index: msg.Index, sum: sha256.Sum256([]byte(msg.Content))}
		if assessed >= MaxMessagesPerRequest || ctx.Err() != nil {
			// Unclaimed, so a later request carrying it tries again; unless
			// it was already assessed, in which case nothing is missing.
			if r.alreadyClaimed(binding, k) {
				r.alreadyAssessed.Add(1)
			} else {
				notAssessed++
			}
			continue
		}
		if !r.claimMessage(binding, k) {
			r.alreadyAssessed.Add(1)
			continue
		}
		assessed++
		tracked := r.openPending(binding, k)
		answered, queued, contributed := r.assessMessage(ctx, sess, binding, requestID, msg, elevated, spent, st)
		protect = protect || contributed
		done = append(done, settled{k: k, tracked: tracked, answered: answered, queued: queued})
	}

	// The lowest-priority async work: not-eligible windows, after every
	// capacity-denied window of the request.
	if fl, ok := r.cfg.Scheduler.(deferredFlusher); ok {
		var left int64
		for _, o := range fl.FlushDeferred(spent) {
			k := msgKey{index: o.In.MessageIndex, sum: sha256.Sum256([]byte(o.In.Content))}
			for i := range done {
				if done[i].k == k {
					done[i].queued += o.Queued
					break
				}
			}
			left += int64(o.NotAssessed)
		}
		if left > 0 {
			r.countGap(GapNotAssessed, left)
		}
	}

	for _, d := range done {
		switch {
		case d.tracked:
			// Settles now if nothing was queued, or once every queued job
			// has been delivered (OnAsync); released if nothing answered.
			r.closePending(binding, d.k, d.answered, d.queued)
		case !d.answered && d.queued == 0:
			// Untracked (pending set full): settle from what is known now.
			// Unknown is never "already assessed".
			r.releaseMessage(binding, d.k)
		}
	}
	if notAssessed > 0 {
		r.countGap(GapMessagesNotAssessed, notAssessed)
		slog.Debug("semantic assessment skipped messages",
			"session_id", sess.ID, "request_id", requestID,
			"skipped", notAssessed, "reason", GapMessagesNotAssessed)
	}
	return protect
}

// AssessPolicyMessages adapts the policy engine's per-message view to this
// package's Message type, so the proxy can hand the same extraction to both
// the regex engine and the semantic subsystem. It then behaves exactly as
// AssessRequest.
//
// This is the only place runner depends on the policy package, and it is a
// one-way value conversion.
func (r *Runner) AssessPolicyMessages(ctx context.Context, sess *session.Session, requestID string, msgs []policy.MessageToScan) (protect bool) {
	// AssessRequest takes its own snapshot; a change between the two only
	// means this request runs under the newer value.
	if r.snapshot().effective == config.DecisionModeDisabled || len(msgs) == 0 {
		return false
	}
	converted := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		converted = append(converted, Message{Role: m.Role, Index: m.Index, Content: m.Content, SkippedBlocks: m.SkippedBlocks})
	}
	return r.AssessRequest(ctx, sess, requestID, converted)
}

// Bound reports whether a session is currently in the registry. It exists so
// the session-end path can be verified to release the session (Unbind).
func (r *Runner) Bound(sessionID string) bool {
	return r.lookupSession(sessionID) != nil
}

// alreadyClaimed reports whether the session's assessed set holds k, without
// claiming it.
func (r *Runner) alreadyClaimed(b *boundSession, k msgKey) bool {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	if b == nil {
		return false
	}
	_, dup := b.assessed.seen[k]
	return dup
}

// assessMessage preprocesses, assesses and records one message. It reports
// whether any window was answered inline, how many async jobs were queued
// whose deliveries will reach OnAsync for this session, and whether an
// ordinary (risk-contributing) violation was recorded from the inline result.
func (r *Runner) assessMessage(ctx context.Context, sess *session.Session, binding *boundSession, requestID string, msg Message, elevated bool, spent *scheduler.Spend, st liveState) (answered bool, queued int, contributed bool) {
	// Analysis-only preprocessing, inside the request deadline: the loop
	// in AssessRequest checks the deadline before each message. Nothing
	// here is forwarded.
	pre := preprocess.Run(msg.Content, st.cfg.Budget)

	in := decision.Input{
		Content:      msg.Content,
		Direction:    decision.DirectionRequest,
		SourceRole:   msg.Role,
		MessageIndex: msg.Index,
	}

	var a decision.Assessment
	var err error
	if r.assessor != nil {
		// Queue only the immutable key. A job must not retain a session's
		// message history after Unbind.
		req := scheduler.Request{
			SessionID:  sess.ID,
			BindingKey: binding.key(),
			RequestID:  requestID,
			Elevated:   elevated,
			PreSignals: pre.Signals,
			Strict:     r.cfg.Strict,
			Spent:      spent,
		}
		a, err = r.assessor.AssessCandidates(ctx, req, in, pre.Candidates(), r.cfg.Signals)
	} else {
		a, err = r.cfg.Scheduler.Assess(ctx, in, r.cfg.Signals)
		if err == nil {
			// Only the original was scored, without the request's
			// elevation or preprocessing signals: never a complete scan.
			a.Coverage.Complete = false
			r.countGap(GapOriginalOnly, 1)
			// Assess carries no session identity, so any async job it
			// queued can never be delivered back to this session.
			a.Coverage.QueuedAsync = 0
		}
	}
	if err != nil {
		// The error type only: an error message could quote content.
		slog.Debug("semantic assessment did not complete",
			"session_id", sess.ID, "request_id", requestID,
			"error_type", fmt.Sprintf("%T", err))
		return false, 0, false
	}

	for _, g := range pre.Gaps {
		r.countGap(string(g.Reason), 1)
		slog.Debug("semantic preprocessing coverage gap",
			"session_id", sess.ID,
			"request_id", requestID,
			"reason", g.Reason,
			"transform", g.Transform,
		)
	}
	// A preprocessing gap (truncated input, a representation not produced)
	// is content the scheduler never saw, so the scan is not complete even
	// when every window it was handed answered.
	if len(pre.Gaps) > 0 {
		a.Coverage.Complete = false
	}
	// Blocks the proxy could not render as text were never handed over at
	// all: the same kind of gap, at the message level.
	if msg.SkippedBlocks > 0 {
		r.countGap(GapUnsupportedBlock, int64(msg.SkippedBlocks))
		a.Coverage.Complete = false
	}
	if r.assessor != nil {
		// Windows neither scored inline nor queued async are a gap. The
		// not-eligible windows are held for the request's lowest-priority
		// async pass and counted there if the cap leaves them out.
		left := a.Coverage.EligibleWindows - a.Coverage.ScoredInline - a.Coverage.QueuedAsync
		for _, ad := range a.Admissions {
			if !ad.Admitted && ad.Reason == decision.DenyNotEligible {
				left--
			}
		}
		if left > 0 {
			r.countGap(GapNotAssessed, int64(left))
		}
	}

	contributed, _ = r.handle(sess, requestID, in, a, st)
	return answeredAny(a), a.Coverage.QueuedAsync, contributed
}

// asyncTarget resolves the current store copy only within the lifetime
// that submitted the job. Resume can reuse both the ID and session pointer.
func (r *Runner) asyncTarget(req scheduler.Request) (*boundSession, *session.Session) {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	b := r.bound[req.SessionID]
	if b == nil || req.BindingKey != b.shadowKey || !b.matches(b.sess) {
		return nil, nil
	}
	return b, b.sess
}

// OnAsync handles an async completion. It is the scheduler's OnAsync
// callback. It does not wait on any other work, but with a SessionPersister
// wired it performs store I/O inline, so it may block for the duration of the
// persister's write.
//
// An async result arrives after the request was forwarded, so it is always
// recorded with ScopeFutureActivity and never claims to have protected the
// current request, whatever scope it arrived with.
//
// Every delivery, including a canceled or failed job's all-unanswered one,
// also counts toward settling its message's claim: when the last job for a
// message is delivered and nothing about that message was answered, the
// claim is released so the next request carrying it assesses it again.
func (r *Runner) OnAsync(req scheduler.Request, in decision.Input, a decision.Assessment) {
	k := msgKey{index: in.MessageIndex, sum: sha256.Sum256([]byte(in.Content))}
	binding, sess := r.asyncTarget(req)
	// The mode in force at delivery, not at enqueue (see Reconfigure).
	st := r.snapshot()
	if st.effective == config.DecisionModeDisabled {
		// Queued before a runtime change to disabled. Nothing is recorded,
		// so the delivery settles as unanswered: the message's claim is
		// released rather than leaked, and it is re-assessed once enabled.
		r.countGap(GapAsyncDroppedDisabled, 1)
		if r.disabledDropLogged.CompareAndSwap(false, true) {
			slog.Info("async semantic results dropped: the runner is disabled",
				"consequence", "the dropped results are recorded nowhere; their messages are re-assessed after the runner is enabled again")
		}
		r.asyncDelivered(binding, k, false)
		return
	}
	defer r.asyncDelivered(binding, k, answeredAny(a))
	if sess == nil {
		// The binding ended, was replaced, or was refused at
		// MaxBoundSessions. The result has nowhere to land: count it, and
		// say so at most once a minute (no content, no identifiers).
		r.asyncDroppedNoSession.Add(1)
		r.logRateLimited(&r.lastDropLog, &r.droppedSinceLog,
			"async semantic results dropped: their session is not bound",
			"consequence", "the dropped results are recorded nowhere and contribute no risk")
		return
	}
	a.Scope = decision.ScopeFutureActivity
	_, recorded := r.handle(sess, req.RequestID, in, a, st)
	if recorded && r.cfg.SessionPersister != nil {
		r.cfg.SessionPersister(sess)
	}
}

// handle records verdicts according to the effective mode.
//
//   - shadow:  the bounded session list only. No violations, no risk.
//   - audit:   the shadow list plus an evidence-only violation carrying
//     diagnostic would-contribute points. No risk.
//   - enforce: the shadow list plus an ORDINARY semantic_injection
//     violation, which contributes risk through the existing ladder; the
//     ladder, not this package, decides whether that throttles or blocks.
//
// A non-vetoed score in [Thresholds.Elevated, Thresholds.Main) records an
// evidence-only injection_elevated event in audit and enforce alike: it is
// evidence for correlation, never a finding on its own.
//
// Only answered windows produce verdicts, so an ordinary violation is only
// ever recorded for a window the provider actually scored over the
// threshold. Incomplete coverage is carried on the evidence and the shadow
// entry (coverage_complete false); the part that went unscored is never
// turned into a violation, and it is never treated as safe either.
//
// One claim per verdict. claimDecision is taken once per DecisionID and
// gates BOTH the shadow entry and the violation, so a retry, an async
// redelivery or an inline+async pair for the same window records neither
// twice. Each verdict is complete when it is built (probability, veto and
// coverage are all final), so what the policy engine receives for a
// DecisionID is its final value; the engine's own first-wins dedup is only a
// backstop.
//
// contributed reports whether an ordinary, risk-contributing violation was
// recorded for a verdict whose scope is current_request (an inline result in
// effective enforce mode): the request being assessed can still be stopped
// by the ladder.
//
// recorded reports whether at least one shadow entry was recorded (a verdict
// whose DecisionID was claimed); the async lane persists the session only then.
func (r *Runner) handle(sess *session.Session, requestID string, in decision.Input, a decision.Assessment, st liveState) (contributed, recorded bool) {
	for _, v := range r.Verdicts(sess.ID, requestID, in, a) {
		if !r.claimDecision(v.DecisionID) {
			continue
		}
		// Shadow data is recorded for every answered decision, whatever the
		// mode and whatever the score: calibration needs the whole
		// distribution, including the vetoes and the quiet scores.
		r.recordShadow(sess, in, v)
		recorded = true

		if st.effective == config.DecisionModeShadow || r.cfg.Policy == nil {
			// Effective shadow (the live mode this call snapshotted): no
			// violations. Elevated-band evidence still feeds the shadow
			// correlator, so slow-burn calibration data exists in shadow
			// deployments. Outside this branch the decision goes to the
			// policy engine instead, never to both.
			r.correlateShadow(sess, in, v)
			continue
		}
		// A vetoed decision is not a finding in any mode. The aux head
		// decided this directive is aimed at a person; the rescue is
		// recorded above so it stays explainable.
		if v.Vetoed {
			continue
		}

		switch {
		case v.Probability >= r.cfg.Thresholds.Main:
			// Over the violation threshold. Evidence-only in audit mode; an
			// ordinary violation in effective enforce mode, so the existing
			// risk ladder does the rest.
			evidenceOnly := st.effective != config.DecisionModeEnforce
			r.recordViolation(sess.ID, in, v, RuleSemanticInjection, CategorySemanticInjection, evidenceOnly, st.effective)
			if !evidenceOnly && v.Scope == decision.ScopeCurrentRequest {
				contributed = true
			}
		case r.cfg.Thresholds.Elevated > 0 && v.Probability >= r.cfg.Thresholds.Elevated:
			// Sub-threshold but notable. Always evidence-only: on its own
			// this contributes nothing, and a repeated-category correlation
			// rule is what gives it meaning.
			r.recordViolation(sess.ID, in, v, RuleInjectionElevated, CategoryInjectionElevated, true, st.effective)
		}
	}
	return contributed, recorded
}

// recordViolation builds the policy violation for one verdict and records it
// through the ordinary violation path. The caller holds the verdict's claim.
func (r *Runner) recordViolation(sessionID string, in decision.Input, v Verdict, ruleName, category string, evidenceOnly bool, mode string) {
	severity := policy.Severity(v.Severity)
	if severity == "" {
		severity = policy.SeverityInfo
	}

	pv := policy.Violation{
		RuleName:      ruleName,
		Description:   r.describe(v, ruleName),
		Severity:      severity,
		Action:        "flag",
		Timestamp:     r.cfg.Clock(),
		SourceRole:    in.SourceRole,
		MessageIndex:  in.MessageIndex,
		EventCategory: category,
		FrameworkRef:  "OWASP-LLM01",
		Frameworks:    []string{"owasp-llm-2026:LLM01", "owasp-agentic-2026:ASI01", "mitre-atlas:AML.T0051"},
		EvidenceOnly:  evidenceOnly,
		Semantic: &policy.SemanticEvidence{
			Signal:           string(v.Signal),
			Probability:      v.Probability,
			AuxProbability:   v.AuxProbability,
			Vetoed:           v.Vetoed,
			Model:            r.cfg.Model.Name,
			ModelVersion:     r.cfg.Model.Version,
			ModelChecksum:    r.cfg.Model.Checksum,
			ThresholdSet:     r.cfg.Model.ThresholdSet,
			DecisionID:       v.DecisionID,
			Transform:        v.Window.Transform,
			TransformDepth:   v.Window.TransformDepth,
			WindowStartByte:  v.Window.StartByte,
			WindowEndByte:    v.Window.EndByte,
			CoverageComplete: v.Coverage.Complete,
			ExecutionMode:    v.ExecutionMode,
			ProtectionScope:  string(v.Scope),
		},
	}
	if evidenceOnly {
		// The diagnostic the UI shows: what this would have added had it
		// contributed. The engine recomputes it from the same weights; it is
		// set here too so the value is present on what the runner sends.
		pv.WouldContributePoints = WouldContributePoints(severity, in.SourceRole)
	}

	// SourceContent and MatchedText are deliberately left empty. Raw content
	// is persisted or exported only under the existing capture and redaction
	// policy, and the window offsets above already say where to look.
	r.cfg.Policy.RecordSemanticViolation(sessionID, pv)

	// A finding is logged at info; elevated evidence, which can be frequent
	// and means nothing on its own, at debug. Never content.
	level := slog.LevelInfo
	if ruleName == RuleInjectionElevated {
		level = slog.LevelDebug
	}
	slog.Log(context.Background(), level, "semantic decision recorded",
		"session_id", sessionID,
		"rule", ruleName,
		"severity", severity,
		"evidence_only", evidenceOnly,
		"would_contribute_points", pv.WouldContributePoints,
		"probability", v.Probability,
		"aux_probability", v.AuxProbability,
		"transform", v.Window.Transform,
		"execution_mode", v.ExecutionMode,
		"protection_scope", v.Scope,
		"coverage_complete", v.Coverage.Complete,
		"decision_id", v.DecisionID,
		"threshold_set", r.cfg.Model.ThresholdSet,
		"mode", mode,
	)
}

// describe writes the human-readable violation description. It names the
// representation and the thresholds, never the content.
func (r *Runner) describe(v Verdict, ruleName string) string {
	where := "original content"
	if v.Window.Transform != "" {
		where = "the " + v.Window.Transform + " representation"
	}
	if ruleName == RuleInjectionElevated {
		return fmt.Sprintf("semantic injection signal %.3f in %s: above the elevated threshold %.2f but below the violation threshold %.2f (evidence only, contributes no risk)",
			v.Probability, where, r.cfg.Thresholds.Elevated, r.cfg.Thresholds.Main)
	}
	return fmt.Sprintf("semantic injection signal %.3f in %s: at or above the violation threshold %.2f (threshold set %s)",
		v.Probability, where, r.cfg.Thresholds.Main, r.cfg.Model.ThresholdSet)
}

// recordShadow appends one bounded shadow entry. The caller holds the
// verdict's claim (handle), so it runs once per DecisionID. It never touches
// the risk score and carries no content.
func (r *Runner) recordShadow(sess *session.Session, in decision.Input, v Verdict) {
	sess.RecordSemanticShadow(session.SemanticShadow{
		Timestamp:        r.cfg.Clock(),
		DecisionID:       v.DecisionID,
		Signal:           string(v.Signal),
		Probability:      v.Probability,
		AuxProbability:   v.AuxProbability,
		Vetoed:           v.Vetoed,
		SourceRole:       in.SourceRole,
		MessageIndex:     in.MessageIndex,
		Transform:        v.Window.Transform,
		TransformDepth:   v.Window.TransformDepth,
		WindowStartByte:  v.Window.StartByte,
		WindowEndByte:    v.Window.EndByte,
		Model:            r.cfg.Model.Name,
		ModelVersion:     r.cfg.Model.Version,
		ModelChecksum:    r.cfg.Model.Checksum,
		ThresholdSet:     r.cfg.Model.ThresholdSet,
		ExecutionMode:    v.ExecutionMode,
		ProtectionScope:  string(v.Scope),
		CoverageComplete: v.Coverage.Complete,
		LatencyMs:        v.Latency.Milliseconds(),
	})
}

// correlateShadow feeds one shadow decision to the shadow correlator when it
// is in the injection_elevated band (Elevated > 0, Elevated <= p < Main, not
// vetoed: exactly the band handle records as injection_elevated in audit and
// enforce) and records any match on the session. The caller holds the
// verdict's claim, so a DecisionID is fed at most once. The event ID is the
// DecisionID, the group is source_role:message_index (the policy engine's
// correlationGroup format, so count_by: message behaves the same in both
// modes), and nothing here touches risk or creates a violation. Only a
// bound session instance is observed (see Bind and Unbind).
//
// Observe runs OUTSIDE boundMu: boundMu is taken by every session's
// AssessRequest on the inline path, so a slow Observe on one session must
// not serialize unrelated sessions (the policy engine's correlator follows
// the same collect, unlock, Observe, relock pattern). The binding is checked
// before Observe, and the matches are accepted afterwards by
// recordShadowMatches, which re-validates the exact instance and records
// them in ONE boundMu critical section. Unbind and Bind take the same lock,
// so acceptance and unbinding are atomic with respect to each other: a match
// accepted before Unbind is on the session when Unbind returns (and so in
// the snapshot the end callback takes after it), and a match arriving after
// Unbind returned, or after a new instance replaced this one, is rejected,
// counted (ShadowMatchesDropped) and its key forgotten. That synchronized
// acceptance, not the re-check alone, is what makes the end-of-session
// snapshot complete; the rejected in-flight matches are absent from
// persistence by design. The correlator is keyed by binding generation, so
// a late Observe can only touch the lifetime it started under. Forget and
// the log run outside the critical section.
func (r *Runner) correlateShadow(sess *session.Session, in decision.Input, v Verdict) {
	c := r.cfg.ShadowCorrelator
	th := r.cfg.Thresholds
	if c == nil || v.Vetoed || th.Elevated <= 0 || v.Probability < th.Elevated || v.Probability >= th.Main {
		return
	}
	now := r.cfg.Clock()
	ev := correlation.Event{
		ID:        v.DecisionID,
		Category:  CategoryInjectionElevated,
		Group:     in.SourceRole + ":" + strconv.Itoa(in.MessageIndex),
		Timestamp: now,
	}
	// Observe only while this session instance is bound. An unbound
	// session (ended, or refused at MaxBoundSessions) is not correlated.
	key, ok := r.shadowBindingKey(sess)
	if !ok {
		return
	}
	matches := c.Observe(key, []correlation.Event{ev})
	if !r.recordShadowMatches(sess, key, now, matches) {
		// Unbound or replaced while Observe ran: Unbind/Bind may have
		// forgotten the key before this Observe wrote to it.
		c.Forget(key)
		r.shadowMatchesDropped.Add(int64(len(matches)))
		return
	}
	for _, m := range matches {
		slog.Info("shadow correlation match recorded",
			"session_id", sess.ID,
			"rule", m.Rule,
			"match_id", m.ID,
			"events", len(m.EventIDs),
		)
	}
}

// recordShadowMatches accepts the matches an Observe produced for sess: it
// re-validates that this exact session instance and binding generation still
// own its ID, then records the matches in one boundMu critical section. It
// reports false, recording nothing, when Unbind ran or Bind installed a
// replacement/rebind. Holding boundMu here is what makes acceptance atomic
// with Unbind and Bind: after either returns, no match from an earlier Observe
// can land on the released binding. The section holds only the registry lookup
// and the session's own lock (lock order boundMu, then the session lock, as
// Bind); the correlator, Forget, counters and logging stay outside it.
func (r *Runner) recordShadowMatches(sess *session.Session, key string, now time.Time, matches []correlation.Match) bool {
	r.boundMu.Lock()
	defer r.boundMu.Unlock()
	b, ok := r.bound[sess.ID]
	if !ok || !b.matches(sess) || b.shadowKey != key {
		return false
	}
	for _, m := range matches {
		sess.RecordCorrelationShadow(session.CorrelationShadow{
			Timestamp:  now,
			MatchID:    m.ID,
			Rule:       m.Rule,
			Shape:      string(m.Shape),
			Severity:   m.Severity,
			Mode:       string(m.Mode),
			EventIDs:   m.EventIDs,
			Categories: m.Categories,
			FirstEvent: m.FirstEvent,
			LastEvent:  m.LastEvent,
		})
	}
	return true
}
