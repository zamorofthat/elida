package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"elida/internal/decision"
)

// AdmissionPolicy selects which messages may attempt the inline fast lane.
// These flags decide eligibility only; admission additionally requires an
// immediately free worker and remaining inline budget.
type AdmissionPolicy struct {
	// UntrustedToolResults admits tool-result content.
	UntrustedToolResults bool
	// EncodedOrObfuscated admits content whose preprocessing reported any
	// signal (Request.PreSignals non-empty).
	EncodedOrObfuscated bool
	// WeakInjectionSignal admits content where any window carries a cheap
	// injection cue (SuspicionScore > 0).
	WeakInjectionSignal bool
	// ElevatedSessionRisk admits content from a session whose risk is
	// already elevated (Request.Elevated).
	ElevatedSessionRisk bool
	// BroadStrictMode admits any user or tool message when the request is
	// marked strict (Request.Strict).
	BroadStrictMode bool
}

// Request carries the orchestration-level facts the scheduler needs and that
// a Provider must never see. Session and request identifiers live here, not
// in decision.Input, so an HTTP provider cannot receive them.
type Request struct {
	// SessionID identifies the proxied session.
	SessionID string
	// BindingKey accompanies queued windows back to their originating runner.
	// A nil key means the caller supplied only an ID. The runner always
	// supplies a key, including an empty one when it could not bind.
	BindingKey *string
	// RequestID identifies the proxied request within the session.
	RequestID string
	// Elevated is true when the session's risk score is already elevated.
	Elevated bool
	// PreSignals are the preprocessing signals for this message, e.g.
	// "zero_width_removed" or "encoded_payload".
	PreSignals []string
	// Strict is true when the operator has enabled broad inline attempts.
	Strict bool
	// Spent, when non-nil, is the budget already spent by earlier messages
	// of the same proxied request. AssessCandidates starts from it and adds
	// what it spends, so MaxInlineWindows, MaxInlineTokens, MaxAsyncWindows
	// and the exact-count attempt bound all apply to the whole request
	// rather than to each message. Nil gives each call a fresh budget. One
	// Spend belongs to one request goroutine and is not safe for concurrent
	// use; it never reaches an async job.
	Spent *Spend
}

// Spend is the budget a request has spent so far.
type Spend struct {
	// InlineWindows and InlineTokens are the inline windows and tokens
	// scored so far.
	InlineWindows int
	InlineTokens  int
	// AsyncWindows is the windows queued for async continuation so far.
	AsyncWindows int
	// Considered is the windows exact-counted so far.
	Considered int
	// AsyncRefused records that the async queue refused this request's
	// work; later windows are dropped without being counted.
	AsyncRefused bool
	// LastDenied is the capacity reason of the most recent exact-counted
	// window that was denied the inline lane. Windows left uncounted by the
	// attempt bound carry it, so the admission record names the capacity
	// that actually ran out rather than always DenyInlineBudgetSpent.
	LastDenied decision.AdmissionReason

	// lowRefused records that the LOW queue refused this request's
	// not-eligible work; later not-eligible windows are not offered.
	lowRefused bool

	// deferred holds the not-eligible windows of this request's messages,
	// waiting for FlushDeferred: they take the async lane at the lowest
	// priority, after every capacity-denied window of the request.
	deferred []deferredMsg
}

// deferredMsg is one message's not-eligible windows, held in a Spend until
// FlushDeferred.
type deferredMsg struct {
	req  Request
	in   decision.Input
	sigs []decision.Signal
	wins []WindowedText
}

// DeferredOutcome is what FlushDeferred did with one message's not-eligible
// windows.
type DeferredOutcome struct {
	// In is the message the windows came from.
	In decision.Input
	// Queued is the async jobs queued for it; each is delivered to OnAsync
	// exactly once, like any other async job.
	Queued int
	// NotAssessed is the windows left unscored and unqueued: the async cap,
	// the exact-count attempt bound, a full queue, or async disabled. Each
	// is a coverage gap. A window deduplicated against a job already
	// claimed is neither queued nor counted here.
	NotAssessed int
}

// Config configures the scheduler.
type Config struct {
	// Provider scores one window per call. Required.
	Provider decision.Provider
	// TokenCounter is the EXACT token counter (the embedded provider's
	// tokenizer). It may be expensive, so it is called only for windows
	// that are actually about to be scored inline or queued async (at most
	// MaxInlineWindows + MaxAsyncWindows per request, plus the counts of any
	// hard split), immediately before admission. A window whose exact count
	// exceeds MaxWindowTokens is hard-split by exact count; the extra pieces
	// take inline budget or async slots like any other window and are never
	// silently truncated. Required.
	//
	// The bound is by attempts: once MaxInlineWindows + MaxAsyncWindows
	// windows have been counted, the rest are denied uncounted, whether the
	// counted ones were scored, deduplicated or refused by a full queue.
	// Counts for async-bound windows run on the request goroutine and can
	// run after InlineTimeout has passed: up to MaxAsyncWindows exact counts
	// (about 2 ms each with the embedded tokenizer) per request.
	TokenCounter decision.TokenCounter
	// Estimator is the cheap counter used ONLY to split content into
	// windows. It must be O(n) in its input and should rarely undercount
	// TokenCounter, since an undercount costs an exact hard split later.
	// Nil selects DefaultEstimator (EstimateTokens). Windowing never calls
	// TokenCounter.
	Estimator decision.TokenCounter
	// Signals are asked when a caller passes none. Required, non-empty.
	Signals []decision.Signal

	// MaxConcurrency is the physical worker pool size, split into two lanes
	// that never share slots, so async backlog can never take a worker the
	// hot path needs. Inline is the hot path and holds the majority:
	//
	//	async workers = 0                        when MaxConcurrency == 1
	//	async workers = max(1, MaxConcurrency/4) otherwise
	//	inline slots  = MaxConcurrency - async workers
	//
	//	MaxConcurrency | inline | async
	//	1              | 1      | 0
	//	2              | 1      | 1
	//	4              | 3      | 1
	//	8              | 6      | 2
	//	16             | 12     | 4
	//
	// MaxConcurrency 1 disables async continuation entirely, exactly like
	// MaxAsyncWindows 0: every window that misses the inline lane keeps its
	// real capacity reason (DenyInlineBudgetSpent, DenyDeadlineSpent or
	// DenyNoWorkerAvailable), is a coverage gap, and is never counted in
	// AsyncDropped. Metrics.InlineSlots and Metrics.AsyncWorkers report the
	// split.
	//
	// A slot is held until its provider call actually returns, which is what
	// keeps a timed-out inference from creating an unbounded compute
	// backlog: the slot it still occupies is a slot its lane will not find
	// free. A provider that ignores its context can therefore outlive
	// Shutdown, just as it outlives an inline deadline.
	MaxConcurrency int

	// InlineCapable reports whether the provider can meet an inline budget
	// on this build; production wiring passes the embedded provider's
	// Capability() == inline. Nil means capable. When it reports false the
	// inline lane is never tried: every eligible window goes straight to the
	// async lane in suspicion order, recorded with DenyCapabilityAsyncOnly
	// and bounded by MaxAsyncWindows like any other async continuation, so
	// an async_only host never spends the request's deadline on an
	// inference that cannot finish inside it.
	InlineCapable func() bool

	// InlineTimeout is the one global deadline for an inline assessment. It
	// covers admission, windowing, tokenization and inference together. An
	// inline window whose attempt misses the deadline is re-queued to the
	// async lane (bounded by MaxAsyncWindows and the request's Spend, and
	// counted in Metrics.InlineRequeued), so a timed-out window is scored
	// later rather than lost. The abandoned inline call may still be
	// computing on its slot, so a re-queued window can briefly cost two
	// inferences; both are bounded by their lanes' slots.
	InlineTimeout time.Duration

	// MaxInlineTokens caps the tokens one request may send inline. Windows
	// past it are denied with DenyInlineBudgetSpent.
	MaxInlineTokens int
	// MaxInlineWindows caps the windows one request may score inline.
	// Windows past it are denied with DenyInlineBudgetSpent.
	//
	// Windows within one request run sequentially under the one global
	// deadline, so with N inline windows each gets roughly InlineTimeout/N
	// of wall time in the worst case. A request holds one worker at a time
	// and returns it between windows; another request can take that slot in
	// the gap, which surfaces as DenyNoWorkerAvailable for a later window of
	// this request.
	MaxInlineWindows int
	// MaxAsyncWindows caps the windows one request may queue for async
	// continuation. Zero is valid and disables async continuation.
	//
	// Each async-bound window is exact-counted on the request goroutine
	// before it is queued, possibly after InlineTimeout has passed, so this
	// also bounds post-deadline tokenizer work on the request path (about
	// 2 ms per window with the embedded tokenizer). See TokenCounter.
	MaxAsyncWindows int
	// AsyncQueueSize is the async job queue capacity. Must be at least 1. A
	// full queue drops the window (DenyQueueFull) rather than blocking.
	//
	// There are two async queues of this size each. The HIGH queue takes
	// windows denied the inline lane for capacity, capability or a missed
	// deadline (content that had an admission reason). The LOW queue takes
	// not-eligible windows (DenyNotEligible). Async workers always drain
	// HIGH first and take a LOW job only while HIGH is empty, so a flood of
	// plain messages can never crowd suspicious windows out of the queue.
	AsyncQueueSize int

	// AsyncTimeout bounds one async job's lifetime. It is not an operator
	// key: async work must be bounded, but its exact bound is not something
	// the configuration reference exposes. Defaults to 30x InlineTimeout,
	// clamped to [1s, 30s].
	AsyncTimeout time.Duration

	// MaxWindowTokens defaults to DefaultWindowTokens.
	MaxWindowTokens int

	// Admission selects which messages are eligible for the inline lane.
	Admission AdmissionPolicy

	// OnAsync is called on an async worker exactly once for every queued
	// job, whatever its end: answered, unanswered, failed, or canceled by
	// AsyncTimeout or Shutdown (Assessment.Outcome says which; a canceled or
	// failed job is all-unanswered). Its Assessment always has Scope
	// decision.ScopeFutureActivity. After a Shutdown whose deadline passed,
	// the remaining canceled jobs may be delivered after Shutdown returns.
	// It must not
	// block: the worker running it consumes no further queued jobs until it
	// returns, and Shutdown's drain waits for it. A panic in it is recovered
	// and counted in AsyncCallbackPanics.
	OnAsync func(req Request, in decision.Input, a decision.Assessment)

	// Clock measures TotalLatency. Defaults to time.Now. The deadline itself
	// always runs on the real clock via context.WithTimeout.
	Clock func() time.Time
}

// Metrics is a snapshot of scheduler counters. Health output reports these,
// and they are what tells an operator whether to add replicas or lower
// concurrency — not a fixed requests-per-second claim. Metrics never affect
// a decision.
type Metrics struct {
	// InlineAttempted counts windows that were admitted and handed a worker.
	InlineAttempted int64
	// InlineCompleted counts admitted windows that produced at least one
	// answered decision before the deadline. Attempted minus Completed is
	// the count of timeouts, provider errors, provider panics and
	// all-unanswered results.
	InlineCompleted int64
	// InlineDenied counts windows that were not admitted, for any reason.
	InlineDenied int64
	// AsyncQueued counts windows accepted onto the async queue. Every
	// queued job ends as exactly one of AsyncCompleted or AsyncCanceled.
	AsyncQueued int64
	// AsyncCompleted counts async jobs that ran and were delivered to
	// OnAsync, answered or not (a provider error or panic is a delivered
	// unknown, not a cancellation).
	AsyncCompleted int64
	// AsyncDropped counts windows the HIGH async queue refused: the queue
	// was full, or the scheduler was shut down. Each is a coverage gap.
	AsyncDropped int64
	// AsyncQueueDepth is the current HIGH async queue length.
	AsyncQueueDepth int
	// AsyncLowQueued counts not-eligible windows accepted onto the LOW
	// queue (also counted in AsyncQueued; each ends as exactly one of
	// AsyncCompleted or AsyncCanceled like any queued job).
	AsyncLowQueued int64
	// AsyncLowDropped counts not-eligible windows the LOW queue refused
	// (full, or shut down). Each is a not_assessed coverage gap.
	AsyncLowDropped int64
	// AsyncLowDepth is the current LOW async queue length.
	AsyncLowDepth int
	// DuplicatesSuppressed counts windows not queued because the same job
	// (decision.JobID) was already claimed inline or async.
	DuplicatesSuppressed int64
	// MaxInFlight is the highest number of concurrent provider calls seen.
	MaxInFlight int64
	// AdmissionReasons is a copy of the per-reason admission counts.
	AdmissionReasons map[decision.AdmissionReason]int64
	// InlinePanics counts provider panics recovered on a worker. Each one is
	// also an unanswered window, so it is included in InlineAttempted minus
	// InlineCompleted.
	InlinePanics int64
	// InFlight is a gauge: the provider calls running right now, including
	// calls a caller already abandoned at its deadline that still hold a
	// worker.
	InFlight int64
	// AsyncCanceled counts queued jobs whose context ended (AsyncTimeout or
	// Shutdown) before they produced an answer. Like the embedded provider's
	// Canceled count, these are budget outcomes, not provider failures. Each
	// is delivered to OnAsync all-unanswered with Outcome AsyncCanceled, so a
	// sink can settle the work it was waiting on, and is not counted in
	// AsyncCompleted.
	AsyncCanceled int64
	// AsyncPanics counts provider panics recovered on an async job. Each is
	// delivered to OnAsync as an unknown and counted in AsyncCompleted.
	AsyncPanics int64
	// AsyncCallbackPanics counts panics recovered from OnAsync itself. The
	// worker survives and goes on to the next job.
	AsyncCallbackPanics int64
	// InlineSlots is the inline lane's share of MaxConcurrency (fixed at
	// New; see Config.MaxConcurrency).
	InlineSlots int
	// AsyncWorkers is the async lane's share of MaxConcurrency; 0 means
	// async continuation is disabled.
	AsyncWorkers int
	// InlineRequeued counts inline attempts that missed the deadline and
	// were re-queued to the async lane (each is also counted in
	// AsyncQueued).
	InlineRequeued int64
}

// poolSplit returns the inline and async shares of a MaxConcurrency pool.
// Inline holds the majority; MaxConcurrency 1 disables async entirely.
func poolSplit(maxConcurrency int) (inlineSlots, asyncWorkers int) {
	if maxConcurrency > 1 {
		asyncWorkers = max(1, maxConcurrency/4)
	}
	return maxConcurrency - asyncWorkers, asyncWorkers
}

// queueFullLogInterval is how often, at most, a queue-full drop is logged.
// Every drop is still counted in AsyncDropped; the log line carries how
// many drops it summarizes.
const queueFullLogInterval = time.Minute

// DedupHistory is how many recent job identities are remembered for
// deduplication. It is a fixed ring, not a per-session map: unbounded
// retained history is exactly the failure mode the bounds exist to prevent.
// At 4096 entries it covers far more than any single session's windows while
// costing a few hundred kilobytes.
const DedupHistory = 4096

// asyncJob is one window waiting for an async worker.
type asyncJob struct {
	id     string // dedup claim held by this job; "" when not deduplicated
	req    Request
	in     decision.Input
	win    WindowedText
	sigs   []decision.Signal
	denied decision.AdmissionReason // why the window missed the inline lane
	low    bool                     // queued on the LOW queue (not eligible)
}

// Inline is the scheduler. It is safe for concurrent use.
type Inline struct {
	cfg Config

	// workers is the inline lane's slot pool. An available slot is a token
	// in this channel; a non-blocking receive is how inline admission asks
	// "is a worker free right now?" without ever waiting. Async work never
	// touches it.
	workers chan struct{}
	// asyncSlots is the async lane's slot pool, asyncWorkers tokens. Async
	// jobs wait on it; a slot is held until its provider call returns, so
	// abandoned async inference cannot exceed the lane's share.
	asyncSlots chan struct{}
	// asyncWorkers is the async lane's size; 0 disables async continuation.
	asyncWorkers int
	// inlineSlots is the inline lane's size (cap of workers).
	inlineSlots int

	// dropLogMu guards the queue-full log suppression state.
	dropLogMu       sync.Mutex
	lastDropLog     time.Time
	droppedSinceLog int64

	// queue is the bounded async continuation queue. A full queue drops the
	// job (counted and reported) rather than blocking the hot path.
	queue chan asyncJob
	// lowQueue is the LOW priority queue for not-eligible windows. Workers
	// take from it only while queue (HIGH) is empty.
	lowQueue chan asyncJob
	// lifeMu guards closed and the close of queue: enqueue sends under the
	// read lock, Shutdown closes under the write lock, so a send can never
	// race the close into a panic.
	lifeMu sync.RWMutex
	closed bool
	// baseCtx is the lifetime of async work. Shutdown cancels it when the
	// drain finishes or its deadline passes, so a job cannot outlive it.
	baseCtx      context.Context
	cancelBase   context.CancelFunc
	asyncWG      sync.WaitGroup
	shutdownOnce sync.Once
	// drained is closed once every async worker has exited after Shutdown.
	drained chan struct{}

	// seen and seenRing are the bounded deduplication set: seen maps a job
	// ID to its ring slot, and the ring evicts the oldest ID on wrap.
	seenMu   sync.Mutex
	seen     map[string]int
	seenRing []string
	seenNext int

	inlineAttempted atomic.Int64
	inlineCompleted atomic.Int64
	inlineDenied    atomic.Int64
	asyncQueued     atomic.Int64
	asyncCompleted  atomic.Int64
	asyncDropped    atomic.Int64
	asyncLowQueued  atomic.Int64
	asyncLowDropped atomic.Int64
	duplicates      atomic.Int64
	inFlight        atomic.Int64
	maxInFlight     atomic.Int64
	inlinePanics    atomic.Int64
	asyncCanceled   atomic.Int64
	asyncPanics     atomic.Int64
	callbackPanics  atomic.Int64
	inlineRequeued  atomic.Int64

	reasonsMu sync.Mutex
	reasons   map[decision.AdmissionReason]int64
}

// New validates the configuration and constructs a scheduler.
func New(cfg Config) (*Inline, error) {
	if cfg.Provider == nil {
		return nil, errors.New("scheduler: Provider is required")
	}
	if cfg.TokenCounter == nil {
		// Required even when an Estimator is set: windows are only ever
		// scored after an exact count.
		return nil, errors.New("scheduler: TokenCounter (the exact counter) is required")
	}
	if cfg.Estimator == nil {
		cfg.Estimator = DefaultEstimator
	}
	if len(cfg.Signals) == 0 {
		return nil, errors.New("scheduler: at least one Signal is required")
	}
	if cfg.MaxConcurrency < 1 {
		return nil, fmt.Errorf("scheduler: MaxConcurrency must be at least 1, got %d", cfg.MaxConcurrency)
	}
	if cfg.InlineTimeout <= 0 {
		return nil, fmt.Errorf("scheduler: InlineTimeout must be positive, got %v", cfg.InlineTimeout)
	}
	if cfg.MaxInlineWindows < 1 {
		return nil, fmt.Errorf("scheduler: MaxInlineWindows must be at least 1, got %d", cfg.MaxInlineWindows)
	}
	if cfg.MaxInlineTokens < 1 {
		return nil, fmt.Errorf("scheduler: MaxInlineTokens must be at least 1, got %d", cfg.MaxInlineTokens)
	}
	if cfg.AsyncQueueSize < 1 {
		return nil, fmt.Errorf("scheduler: AsyncQueueSize must be at least 1, got %d", cfg.AsyncQueueSize)
	}
	if cfg.MaxAsyncWindows < 0 {
		return nil, fmt.Errorf("scheduler: MaxAsyncWindows must not be negative, got %d", cfg.MaxAsyncWindows)
	}
	if cfg.MaxWindowTokens <= 0 {
		cfg.MaxWindowTokens = DefaultWindowTokens
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.AsyncTimeout <= 0 {
		cfg.AsyncTimeout = 30 * cfg.InlineTimeout
		if cfg.AsyncTimeout < time.Second {
			cfg.AsyncTimeout = time.Second
		}
		if cfg.AsyncTimeout > 30*time.Second {
			cfg.AsyncTimeout = 30 * time.Second
		}
	}
	// Copy the signal list so a caller mutating its slice cannot change
	// what a running scheduler asks.
	cfg.Signals = append([]decision.Signal(nil), cfg.Signals...)

	inlineSlots, asyncWorkers := poolSplit(cfg.MaxConcurrency)

	baseCtx, cancelBase := context.WithCancel(context.Background())
	s := &Inline{
		cfg:          cfg,
		workers:      make(chan struct{}, inlineSlots),
		asyncSlots:   make(chan struct{}, asyncWorkers),
		asyncWorkers: asyncWorkers,
		inlineSlots:  inlineSlots,
		queue:        make(chan asyncJob, cfg.AsyncQueueSize),
		lowQueue:     make(chan asyncJob, cfg.AsyncQueueSize),
		baseCtx:      baseCtx,
		cancelBase:   cancelBase,
		drained:      make(chan struct{}),
		seen:         make(map[string]int, DedupHistory),
		seenRing:     make([]string, DedupHistory),
		reasons:      make(map[decision.AdmissionReason]int64),
	}
	for i := 0; i < inlineSlots; i++ {
		s.workers <- struct{}{}
	}
	// One async worker per async slot. The lanes never share slots, so
	// total inference concurrency stays at MaxConcurrency and a backlog of
	// async work can never starve inline admission.
	for i := 0; i < asyncWorkers; i++ {
		s.asyncSlots <- struct{}{}
		s.asyncWG.Add(1)
		go s.asyncWorker()
	}
	if asyncWorkers == 0 && cfg.MaxAsyncWindows > 0 {
		slog.Warn("semantic async continuation disabled: max_concurrency=1 disables async continuation entirely",
			"max_concurrency", cfg.MaxConcurrency,
			"inline_slots", inlineSlots,
			"async_workers", asyncWorkers,
			"consequence", "windows that miss the inline lane are coverage gaps, recorded with their capacity reason",
		)
	}
	return s, nil
}

// InlineTimeout returns the configured global inline deadline, so a caller
// that assesses several messages of one request can scope that one deadline
// to the whole request instead of granting it once per message.
func (s *Inline) InlineTimeout() time.Duration { return s.cfg.InlineTimeout }

// Assess implements decision.Scheduler. It treats the whole input as one
// original candidate and supplies a zero Request, so admission depends only
// on the content and the source role.
func (s *Inline) Assess(ctx context.Context, in decision.Input, signals []decision.Signal) (decision.Assessment, error) {
	cands := []decision.Candidate{{Content: in.Content, StartByte: 0, EndByte: len(in.Content)}}
	return s.AssessCandidates(ctx, Request{}, in, cands, signals)
}

// AssessCandidates scores the candidates for one message under one global
// deadline and composes the Assessment.
//
// Admission is zero-queue: a window is scored inline only if a worker is
// free at the instant it is considered. Windows run one at a time on the
// caller's behalf, each returning its worker before the next is admitted,
// so one request never holds more than one worker.
//
// Coverage is window-level: a window counts as scored (ScoredInline,
// ScoredBytes) when ANY requested signal on it was answered. Coverage.Complete
// therefore means "every eligible window produced at least one answer", not
// "every signal was answered on every window"; per-signal answeredness is
// read from the decisions themselves (MaxProbability, ByWindow).
//
// It never returns an error for a denied admission, a timeout, a provider
// error or a provider panic: all of those are "unknown", which is a
// coverage and answeredness fact, not a request failure.
//
// A window admitted inline whose attempt misses the deadline is re-queued
// to the async lane (bounded by MaxAsyncWindows and the request's Spend): an
// async_only-class provider, or a saturated host, must not turn the most
// suspicious window into a permanent gap. A window that fails inline for
// any other reason (provider error, panic, all-unanswered) is a coverage
// gap; its dedup claim is released, so a retry can score it.
//
// When Config.InlineCapable reports false, no window is ever attempted
// inline: every eligible window goes to the async lane in suspicion order
// with DenyCapabilityAsyncOnly.
func (s *Inline) AssessCandidates(ctx context.Context, req Request, in decision.Input, cands []decision.Candidate, signals []decision.Signal) (decision.Assessment, error) {
	if len(signals) == 0 {
		signals = s.cfg.Signals
	}

	start := s.cfg.Clock()
	// One global deadline. Everything below draws from this budget; a
	// shorter caller deadline wins because WithTimeout never extends.
	ctx, cancel := context.WithTimeout(ctx, s.cfg.InlineTimeout)
	defer cancel()

	var a decision.Assessment
	a.Scope = decision.ScopeCurrentRequest

	// Window every candidate with the cheap estimator, then order the whole
	// set together so a suspicious derived representation can outrank a
	// bland original window. Windowing draws from the same deadline: content
	// it never reached is an unscored remainder, so coverage is incomplete.
	var all, remainders []WindowedText
	for _, c := range cands {
		if ctx.Err() != nil {
			remainders = append(remainders, remainderWindow(c, 0))
			continue
		}
		ws, rest := SplitWindowsContext(ctx, c, s.cfg.Estimator, s.cfg.MaxWindowTokens)
		all = append(all, ws...)
		if rest >= 0 && rest < len(c.Content) {
			remainders = append(remainders, remainderWindow(c, rest))
		}
	}
	for _, rw := range remainders {
		a.Coverage.EligibleWindows++
		a.Coverage.EligibleBytes += len(rw.Text)
		s.deny(&a, rw, decision.DenyDeadlineSpent)
	}
	a.Coverage.EligibleWindows += len(all)
	for _, w := range all {
		a.Coverage.EligibleBytes += len(w.Text)
	}
	if len(all) == 0 {
		a.Coverage.Complete = a.Coverage.IsComplete()
		a.TotalLatency = s.cfg.Clock().Sub(start)
		return a, nil
	}
	ordered := OrderWindows(all)

	eligible, eligibleReason := s.eligible(req, in, ordered)
	// Untrusted content (user, tool) that misses inline admission is still
	// analyzed: its windows take the async lane at the lowest priority.
	// Inline eligibility is a hot-path budget decision, not a decision
	// about what gets scored. Trusted roles are never queued.
	lowPriority := !eligible && untrustedRole(in.SourceRole)
	var low []WindowedText
	// capable is read once per call: a provider that cannot meet an inline
	// budget never gets an inline attempt it is bound to miss.
	capable := s.cfg.InlineCapable == nil || s.cfg.InlineCapable()

	var inlineWindows, inlineTokens, asyncWindows int
	// Exact counting is bounded by attempts, not outcomes: at most
	// MaxInlineWindows + MaxAsyncWindows windows are ever counted (plus the
	// counts a hard split makes), however many of them end up denied,
	// deduplicated or refused by a full queue. asyncRefused records that the
	// async queue refused a job in this request; later windows are dropped
	// without being counted.
	var considered int
	var asyncRefused bool
	// lastDenied is the capacity reason of the most recent counted window
	// denied the inline lane; windows left uncounted by the attempt bound
	// carry it (see Spend.LastDenied).
	var lastDenied decision.AdmissionReason
	if sp := req.Spent; sp != nil {
		// A request-scoped budget: start from what earlier messages of this
		// request spent, and hand back what this one spends, so every bound
		// below is per request rather than per message.
		inlineWindows, inlineTokens = sp.InlineWindows, sp.InlineTokens
		asyncWindows, considered, asyncRefused = sp.AsyncWindows, sp.Considered, sp.AsyncRefused
		lastDenied = sp.LastDenied
		defer func() {
			sp.InlineWindows, sp.InlineTokens = inlineWindows, inlineTokens
			sp.AsyncWindows, sp.Considered, sp.AsyncRefused = asyncWindows, considered, asyncRefused
			sp.LastDenied = lastDenied
		}()
	}
	maxConsidered := s.cfg.MaxInlineWindows + s.cfg.MaxAsyncWindows
	var tmpl asyncTemplate
	// exact[i] records that queue[i].Tokens is the exact count. Pieces of a
	// hard split are spliced in place and are exact by construction.
	queue := ordered
	exact := make([]bool, len(queue))
	for i := 0; i < len(queue); i++ {
		w := queue[i]
		// 1. Is this message eligible for the inline lane at all? A
		// not_eligible window of untrusted content is held for the async
		// lane at the lowest priority (after this request's capacity-denied
		// windows); trusted content is never queued.
		if !eligible {
			s.deny(&a, w, eligibleReason)
			if lowPriority {
				low = append(low, w)
			}
			continue
		}

		// Exact count, only for a window that can still be scored inline
		// or queued async. Windowing used the estimate; this is the count
		// the model will actually see. An over-limit window is hard-split
		// by exact count and its pieces join the queue in its place.
		inlineOpen := capable && inlineWindows < s.cfg.MaxInlineWindows && ctx.Err() == nil
		asyncOpen := s.asyncWorkers > 0 && !asyncRefused && asyncWindows < s.cfg.MaxAsyncWindows
		if !exact[i] && (inlineOpen || asyncOpen) && considered < maxConsidered {
			considered++
			pieces := s.exactPieces(w)
			queue = append(queue[:i], append(pieces, queue[i+1:]...)...)
			grown := make([]bool, len(queue))
			copy(grown, exact[:i])
			for j := range pieces {
				grown[i+j] = true
			}
			copy(grown[i+len(pieces):], exact[i+1:])
			exact = grown
			a.Coverage.EligibleWindows += len(pieces) - 1
			w = queue[i]
		}

		var denied decision.AdmissionReason
		switch {
		// The provider cannot meet an inline budget on this build: the
		// inline lane is never tried, whatever budget or deadline is left.
		case !capable:
			denied = decision.DenyCapabilityAsyncOnly
		// A window that was never counted exactly is never scored: its
		// token count is only an estimate. It is a capacity denial.
		case !exact[i] && ctx.Err() != nil:
			denied = decision.DenyDeadlineSpent
		case !exact[i] && considered >= maxConsidered && lastDenied != "":
			// Past the attempt bound: name the capacity the counted
			// attempts were actually denied for (a worker, the token
			// budget), not always the inline budget.
			denied = lastDenied
		case !exact[i]:
			denied = decision.DenyInlineBudgetSpent
		// 2. Is there inline budget left?
		case inlineWindows >= s.cfg.MaxInlineWindows || inlineTokens+w.Tokens > s.cfg.MaxInlineTokens:
			denied = decision.DenyInlineBudgetSpent
		// 3. Is any of the deadline left?
		case ctx.Err() != nil:
			denied = decision.DenyDeadlineSpent
		// 4. Is a physical worker free RIGHT NOW? Never wait.
		default:
			select {
			case <-s.workers:
			default:
				denied = decision.DenyNoWorkerAvailable
			}
		}
		if denied != "" {
			if !exact[i] {
				switch {
				case asyncRefused:
					// The queue already refused this request's work.
					s.asyncDropped.Add(1)
					s.deny(&a, w, decision.DenyQueueFull)
				default:
					// Past the attempt bound: a gap, never enqueued with
					// an estimated count.
					s.deny(&a, w, denied)
				}
				continue
			}
			lastDenied = denied
			// 5. Bounded async continuation for capacity denials.
			switch s.continueAsync(&a, &tmpl, req, in, w, signals, denied, asyncWindows, true) {
			case asyncQueued:
				asyncWindows++
			case asyncRefusedByQueue:
				asyncRefused = true
			}
			continue
		}

		inlineWindows++
		inlineTokens += w.Tokens
		s.inlineAttempted.Add(1)
		s.note(&a, w, true, eligibleReason)
		// Claim the job so a retry of this request does not queue this
		// window async after it was already scored inline. The inline lane
		// itself never consults the claim: protecting the current request
		// outranks deduplication, and decision IDs collapse the repeat.
		id := jobIDFor(req, in, w)
		claimed := id != "" && s.claim(id)

		// runOnWorker takes ownership of the worker token acquired above.
		ds, ok, _ := s.runOnWorker(ctx, in, w, signals, &s.inlinePanics, s.workers)
		if !ok && claimed {
			// Nothing was learned; release only the claim this call made.
			s.unclaim(id)
		}
		if ok {
			s.inlineCompleted.Add(1)
			a.Coverage.ScoredInline++
			a.Coverage.ScoredBytes += len(w.Text)
		} else if ctx.Err() != nil && !asyncRefused {
			// The attempt missed the deadline. Re-queue the window to the
			// async lane rather than lose it: ordering put it first, so it
			// is the window most worth scoring. Its unanswered inline
			// decisions stay on this assessment (unknown, never safe); the
			// async result arrives with ScopeFutureActivity.
			switch s.continueAsync(&a, &tmpl, req, in, w, signals, decision.DenyDeadlineSpent, asyncWindows, false) {
			case asyncQueued:
				asyncWindows++
				s.inlineRequeued.Add(1)
			case asyncRefusedByQueue:
				asyncRefused = true
			}
		}
		a.Decisions = append(a.Decisions, ds...)
	}

	if len(low) > 0 {
		if sp := req.Spent; sp != nil {
			// Request-scoped: wait until every message of the request has
			// queued its capacity-denied windows (FlushDeferred).
			sp.deferred = append(sp.deferred, deferredMsg{req: req, in: in, sigs: signals, wins: low})
		} else {
			// No request scope: this message is the whole request, so its
			// windows are queued now, within this call's budget.
			tmp := Spend{AsyncWindows: asyncWindows, Considered: considered}
			s.queueLowPriority(&tmp, &a, &tmpl, req, in, signals, low)
			asyncWindows, considered = tmp.AsyncWindows, tmp.Considered
		}
	}

	a.Coverage.Complete = a.Coverage.IsComplete()
	a.TotalLatency = s.cfg.Clock().Sub(start)
	return a, nil
}

// FlushDeferred queues the not-eligible windows that AssessCandidates held
// in sp, message by message in the order they were assessed, after every
// capacity-denied window of the request: they are the lowest-priority async
// work. The request's async cap, exact-count attempt bound and queue state
// in sp all apply. It never blocks, and returns one outcome per message so
// the caller can settle each message's claim and count what was left
// unassessed. sp's held windows are consumed.
func (s *Inline) FlushDeferred(sp *Spend) []DeferredOutcome {
	if sp == nil || len(sp.deferred) == 0 {
		return nil
	}
	held := sp.deferred
	sp.deferred = nil
	out := make([]DeferredOutcome, 0, len(held))
	for _, d := range held {
		var scratch decision.Assessment
		var tmpl asyncTemplate
		q, n := s.queueLowPriority(sp, &scratch, &tmpl, d.req, d.in, d.sigs, d.wins)
		out = append(out, DeferredOutcome{In: d.in, Queued: q, NotAssessed: n})
	}
	return out
}

// queueLowPriority offers not-eligible windows to the async lane within
// sp's request budget. Each window is exact-counted (and hard-split if it
// must be) before it is queued, exactly like a capacity-denied window. The
// windows already carry their not_eligible admission record, so nothing
// more is recorded on a beyond Coverage.QueuedAsync.
func (s *Inline) queueLowPriority(sp *Spend, a *decision.Assessment, tmpl *asyncTemplate, req Request, in decision.Input, sigs []decision.Signal, wins []WindowedText) (queued, notAssessed int) {
	maxConsidered := s.cfg.MaxInlineWindows + s.cfg.MaxAsyncWindows
	closed := func() bool {
		return s.asyncWorkers == 0 || sp.lowRefused || sp.AsyncWindows >= s.cfg.MaxAsyncWindows
	}
	for i, w := range wins {
		if closed() || sp.Considered >= maxConsidered {
			notAssessed += len(wins) - i
			return queued, notAssessed
		}
		sp.Considered++
		pieces := s.exactPieces(w)
		a.Coverage.EligibleWindows += len(pieces) - 1
		for j, p := range pieces {
			if closed() {
				notAssessed += len(pieces) - j
				break
			}
			switch s.continueAsync(a, tmpl, req, in, p, sigs, decision.DenyNotEligible, sp.AsyncWindows, false) {
			case asyncQueued:
				sp.AsyncWindows++
				queued++
			case asyncRefusedByQueue:
				// The LOW queue is full: a not_assessed gap, exactly like
				// the cap-exhausted case. HIGH work is unaffected.
				sp.lowRefused = true
				notAssessed++
			}
		}
	}
	return queued, notAssessed
}

// exactPieces counts w with the exact counter and, when it exceeds
// MaxWindowTokens, hard-splits it by exact count. Each piece carries its
// exact count and a local byte range inside w's (and, for original content,
// an absolute one), so pieces stay distinct in Window, DecisionID and JobID
// even within a derived representation. A window built by SplitWindows is
// bounded by the estimate (at most about 4*MaxWindowTokens bytes), so a
// split yields a handful of pieces.
func (s *Inline) exactPieces(w WindowedText) []WindowedText {
	tc := s.cfg.TokenCounter
	n := tc.CountTokens(w.Text)
	if n <= s.cfg.MaxWindowTokens {
		w.Tokens = n
		return []WindowedText{w}
	}
	parts := hardSplit(w.Text, tc, s.cfg.MaxWindowTokens)
	out := make([]WindowedText, 0, len(parts))
	off := 0
	for _, part := range parts {
		pw := w.Window
		pw.LocalStartByte = w.Window.LocalStartByte + off
		pw.LocalEndByte = pw.LocalStartByte + len(part)
		if pw.Transform == "" {
			// Original content: a real absolute range. A derived window
			// keeps its ancestor's range (see SplitWindows); its local
			// range, set above, is what distinguishes the pieces.
			pw.StartByte = w.Window.StartByte + off
			pw.EndByte = pw.StartByte + len(part)
		}
		out = append(out, WindowedText{Window: pw, Text: part, Tokens: tc.CountTokens(part)})
		off += len(part)
	}
	return out
}

// remainderWindow is the part of a candidate, from byte rest of its
// content, that windowing never reached before the deadline. It is recorded
// as eligible and denied, never scored or queued, so coverage reports it as
// a gap.
func remainderWindow(c decision.Candidate, rest int) WindowedText {
	w := decision.Window{
		LocalStartByte: rest,
		LocalEndByte:   len(c.Content),
		Transform:      c.Transform,
		TransformDepth: c.TransformDepth,
	}
	if c.Transform != "" {
		w.StartByte, w.EndByte = c.StartByte, c.EndByte
	} else {
		w.StartByte, w.EndByte = c.StartByte+rest, c.StartByte+len(c.Content)
	}
	return WindowedText{Window: w, Text: c.Content[rest:]}
}

// untrustedRole reports whether content from this role is ever analyzed:
// user messages and tool results (and an unspecified role, which Assess
// callers use). System and assistant content is trusted and never queued.
func untrustedRole(role string) bool {
	switch role {
	case "user", "tool", "":
		return true
	}
	return false
}

// eligible decides whether this message may attempt the inline fast lane,
// and returns the reason — an admit reason when eligible, DenyNotEligible
// otherwise.
//
// Trusted content is excluded: only user messages and tool results are
// considered, which is the Phase 1 scope. System and assistant content is
// not analyzed unless an operator configures it, which Phase 1 does not
// expose.
func (s *Inline) eligible(req Request, in decision.Input, ws []WindowedText) (bool, decision.AdmissionReason) {
	if !untrustedRole(in.SourceRole) {
		return false, decision.DenyNotEligible
	}

	p := s.cfg.Admission
	if p.UntrustedToolResults && in.SourceRole == "tool" {
		return true, decision.AdmitUntrustedToolResult
	}
	if p.EncodedOrObfuscated && len(req.PreSignals) > 0 {
		return true, decision.AdmitEncodedOrObfuscated
	}
	if p.WeakInjectionSignal {
		for _, w := range ws {
			if SuspicionScore(w.Text) > 0 {
				return true, decision.AdmitWeakInjectionSignal
			}
		}
	}
	if p.ElevatedSessionRisk && req.Elevated {
		return true, decision.AdmitElevatedSessionRisk
	}
	if p.BroadStrictMode && req.Strict {
		return true, decision.AdmitBroadStrictMode
	}
	return false, decision.DenyNotEligible
}

// workerResult is what a worker goroutine hands back to the caller.
type workerResult struct {
	ds  []decision.Decision
	err error
}

// errProviderPanic marks a recovered provider panic.
var errProviderPanic = errors.New("scheduler: provider panicked")

// runOnWorker runs one provider call on a worker goroutine that owns the
// worker token the caller acquired, and waits for it only until the global
// deadline. Every failure mode becomes unanswered decisions.
//
// The caller waits on a select over the result and ctx.Done(), so the
// deadline bounds the caller's wait even for a provider that ignores ctx.
// The token, by contrast, is held until Decide actually returns: the
// deadline does not prove the backend stopped burning CPU, and a token still
// held is a worker the next inline admission will not find free. That is
// what keeps abandoned inference from becoming an unbounded backlog.
//
// A provider panic is recovered on the worker goroutine, where an
// unrecovered panic would crash the process, and reported as an error.
//
// panics is the counter a recovered panic increments, so inline and async
// panics are reported separately. slots is the lane's pool the acquired
// token is returned to.
//
// errClass is "" on success or an all-unanswered normalize; otherwise it
// classifies the failure without its message.
func (s *Inline) runOnWorker(ctx context.Context, in decision.Input, w WindowedText, signals []decision.Signal, panics *atomic.Int64, slots chan struct{}) (ds []decision.Decision, ok bool, errClass string) {
	cur := s.inFlight.Add(1)
	for {
		m := s.maxInFlight.Load()
		if cur <= m || s.maxInFlight.CompareAndSwap(m, cur) {
			break
		}
	}

	windowed := in
	windowed.Content = w.Text
	done := make(chan workerResult, 1)
	go func() {
		var r workerResult
		defer func() {
			if p := recover(); p != nil {
				panics.Add(1)
				// Never log the panic value: a provider's panic message can
				// quote request content. The type and a short hash are enough
				// to group recurrences without disclosing anything.
				slog.Error("semantic inference panicked; decision is unknown",
					"panic_type", fmt.Sprintf("%T", p),
					"panic_hash", panicHash(p),
					"transform", w.Window.Transform,
				)
				r = workerResult{err: errProviderPanic}
			}
			// Release before publishing the result, so a caller that moves
			// on to its next window finds this worker free again rather
			// than racing the release into a spurious no_worker denial.
			s.inFlight.Add(-1)
			slots <- struct{}{}
			done <- r
		}()
		r.ds, r.err = s.cfg.Provider.Decide(ctx, windowed, signals)
	}()

	var r workerResult
	select {
	case r = <-done:
	case <-ctx.Done():
		// Prefer a result that arrived together with the deadline.
		select {
		case r = <-done:
		default:
			class := errorClass(ctx.Err())
			slog.Debug("semantic inference abandoned at the deadline",
				"error_class", class,
				"transform", w.Window.Transform,
			)
			return unanswered(signals, w.Window), false, class
		}
	}
	if r.err != nil {
		class := errorClass(r.err)
		slog.Debug("semantic inference did not answer",
			"error_class", class,
			"transform", w.Window.Transform,
		)
		return unanswered(signals, w.Window), false, class
	}
	ds, ok = normalize(r.ds, signals, w.Window)
	return ds, ok, ""
}

// errorClass classifies a provider error for logging without its message,
// which a provider may have built from request content.
func errorClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errProviderPanic):
		return "provider_panic"
	default:
		return fmt.Sprintf("%T", err)
	}
}

// panicHash returns the first 12 hex characters of the SHA-256 of a panic
// value's printed form: stable for grouping, useless for recovering content.
func panicHash(p any) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(p)))
	return hex.EncodeToString(sum[:])[:12]
}

// normalize turns a provider's output into exactly one decision per
// requested signal, in request order, stamped with the window: a Provider
// scores one window and does not know where it came from. A signal the
// provider omitted, or answered with a probability outside [0, 1] or NaN,
// is unanswered rather than absent or trusted, and every unanswered
// decision carries Probability 0 so no stale value can be read off it.
//
// ok reports whether ANY requested signal was answered. That is the
// window-level definition of "scored" that Coverage uses: a window with at
// least one answer counts as scored even if other signals on it are
// unanswered, and a window with no answers does not count.
func normalize(out []decision.Decision, signals []decision.Signal, w decision.Window) ([]decision.Decision, bool) {
	res := make([]decision.Decision, 0, len(signals))
	var ok bool
	for _, sig := range signals {
		d := decision.Decision{Signal: sig}
		for _, o := range out {
			if o.Signal == sig {
				d = o
				break
			}
		}
		if d.Answered && (d.Probability < 0 || d.Probability > 1 || math.IsNaN(d.Probability)) {
			d.Answered = false
		}
		if !d.Answered {
			d.Probability = 0
		}
		d.Window = w
		ok = ok || d.Answered
		res = append(res, d)
	}
	return res, ok
}

// unanswered builds one unanswered decision per signal for a window.
func unanswered(signals []decision.Signal, w decision.Window) []decision.Decision {
	out := make([]decision.Decision, 0, len(signals))
	for _, sig := range signals {
		out = append(out, decision.Decision{Signal: sig, Window: w})
	}
	return out
}

// deny records a denied admission that is not continued asynchronously.
func (s *Inline) deny(a *decision.Assessment, w WindowedText, reason decision.AdmissionReason) {
	s.inlineDenied.Add(1)
	s.note(a, w, false, reason)
}

// note appends an admission record and counts its reason.
func (s *Inline) note(a *decision.Assessment, w WindowedText, admitted bool, reason decision.AdmissionReason) {
	a.Admissions = append(a.Admissions, decision.Admission{
		Window:   w.Window,
		Admitted: admitted,
		Reason:   reason,
	})
	s.reasonsMu.Lock()
	s.reasons[reason]++
	s.reasonsMu.Unlock()
}

// Metrics returns a snapshot. The reason map is copied, so a caller cannot
// mutate scheduler state through it.
func (s *Inline) Metrics() Metrics {
	s.reasonsMu.Lock()
	reasons := make(map[decision.AdmissionReason]int64, len(s.reasons))
	for k, v := range s.reasons {
		reasons[k] = v
	}
	s.reasonsMu.Unlock()

	return Metrics{
		InlineAttempted:      s.inlineAttempted.Load(),
		InlineCompleted:      s.inlineCompleted.Load(),
		InlineDenied:         s.inlineDenied.Load(),
		AsyncQueued:          s.asyncQueued.Load(),
		AsyncCompleted:       s.asyncCompleted.Load(),
		AsyncDropped:         s.asyncDropped.Load(),
		AsyncQueueDepth:      len(s.queue),
		AsyncLowQueued:       s.asyncLowQueued.Load(),
		AsyncLowDropped:      s.asyncLowDropped.Load(),
		AsyncLowDepth:        len(s.lowQueue),
		DuplicatesSuppressed: s.duplicates.Load(),
		MaxInFlight:          s.maxInFlight.Load(),
		AdmissionReasons:     reasons,
		InlinePanics:         s.inlinePanics.Load(),
		InFlight:             s.inFlight.Load(),
		AsyncCanceled:        s.asyncCanceled.Load(),
		AsyncPanics:          s.asyncPanics.Load(),
		AsyncCallbackPanics:  s.callbackPanics.Load(),
		InlineSlots:          s.inlineSlots,
		AsyncWorkers:         s.asyncWorkers,
		InlineRequeued:       s.inlineRequeued.Load(),
	}
}

// asyncOutcome is what continueAsync did with a window.
type asyncOutcome int

const (
	// asyncQueued: the job was accepted onto the async queue.
	asyncQueued asyncOutcome = iota
	// asyncNotOffered: async disabled (no async workers), past
	// MaxAsyncWindows, or a duplicate of a claimed job.
	asyncNotOffered
	// asyncRefusedByQueue: the queue refused it (full or shut down).
	asyncRefusedByQueue
)

// continueAsync offers a window that was denied the inline lane for a
// capacity reason (budget, deadline or worker) to the bounded async queue,
// and records its admission. It reports what happened to the window.
//
// It never blocks. A window offered while async is disabled (no async
// workers, as at MaxConcurrency 1) or past MaxAsyncWindows, or a duplicate
// of a job already claimed, keeps its capacity denial reason; a window the queue
// refuses is recorded as DenyQueueFull. Either way it is a coverage gap.
//
// tmpl holds this assessment's private copies of the caller's slices, made
// once on first use, so a caller reusing its slices after AssessCandidates
// returns cannot race a queued job.
//
// record is false when the window already has its admission record (an
// inline attempt that missed the deadline): the outcome is then reflected
// in Coverage.QueuedAsync and the metrics only, never as a second record
// or an InlineDenied count for a window that was in fact admitted.
func (s *Inline) continueAsync(a *decision.Assessment, tmpl *asyncTemplate, req Request, in decision.Input, w WindowedText, sigs []decision.Signal, denied decision.AdmissionReason, queuedSoFar int, record bool) asyncOutcome {
	deny := func(reason decision.AdmissionReason) {
		if record {
			s.deny(a, w, reason)
		}
	}
	if s.asyncWorkers == 0 || queuedSoFar >= s.cfg.MaxAsyncWindows {
		deny(denied)
		return asyncNotOffered
	}
	id := jobIDFor(req, in, w)
	if id != "" && !s.claim(id) {
		s.duplicates.Add(1)
		deny(denied)
		return asyncNotOffered
	}
	if !tmpl.ready {
		tmpl.req = req
		tmpl.req.PreSignals = append([]string(nil), req.PreSignals...)
		// The request's inline budget belongs to the request goroutine; an
		// async job must never share it.
		tmpl.req.Spent = nil
		tmpl.sigs = append([]decision.Signal(nil), sigs...)
		tmpl.ready = true
	}
	job := asyncJob{id: id, req: tmpl.req, in: in, win: w, sigs: tmpl.sigs, denied: denied, low: denied == decision.DenyNotEligible}
	if !s.enqueue(job) {
		// Release the claim: the job never ran, so a retry must be free to
		// queue it rather than be suppressed as a duplicate of nothing.
		if id != "" {
			s.unclaim(id)
		}
		deny(decision.DenyQueueFull)
		return asyncRefusedByQueue
	}
	a.Coverage.QueuedAsync++
	deny(denied)
	return asyncQueued
}

// asyncTemplate is one assessment's copy of the request-scoped job fields.
type asyncTemplate struct {
	ready bool
	req   Request
	sigs  []decision.Signal
}

// jobIDFor derives the stable dedup key for one window of one request. It
// returns "" for a request with no session or request identity (Assess):
// without identity, equal content from unrelated callers would collide, and
// suppressing those as duplicates would silently skip analysis.
func jobIDFor(req Request, in decision.Input, w WindowedText) string {
	if req.SessionID == "" && req.RequestID == "" {
		return ""
	}
	return decision.JobID(decision.JobIdentity{
		SessionID:      req.SessionID,
		RequestID:      req.RequestID,
		MessageIndex:   in.MessageIndex,
		SourceRole:     in.SourceRole,
		StartByte:      w.Window.StartByte,
		EndByte:        w.Window.EndByte,
		LocalStartByte: w.Window.LocalStartByte,
		LocalEndByte:   w.Window.LocalEndByte,
		TransformChain: w.Window.Transform,
	})
}

// claim records a job identity and reports whether it is new.
//
// The ring makes the history bounded: the oldest identity is evicted when
// the ring wraps. An evicted identity could in principle be re-scored, which
// is acceptable — DedupHistory is far larger than one session's window
// count, and the alternative is an unbounded map keyed by session.
func (s *Inline) claim(id string) bool {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	if _, dup := s.seen[id]; dup {
		return false
	}
	slot := s.seenNext
	if old := s.seenRing[slot]; old != "" {
		// Only evict the map entry if it still points at this slot; an ID
		// that was unclaimed and re-claimed lives in a newer slot.
		if at, ok := s.seen[old]; ok && at == slot {
			delete(s.seen, old)
		}
	}
	s.seenRing[slot] = id
	s.seenNext = (slot + 1) % len(s.seenRing)
	s.seen[id] = slot
	return true
}

// unclaim forgets a job identity whose job never ran.
func (s *Inline) unclaim(id string) {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	if slot, ok := s.seen[id]; ok {
		delete(s.seen, id)
		s.seenRing[slot] = ""
	}
}

// enqueue offers a job to the async queue and reports whether it was
// accepted.
//
// It never blocks: a full queue is a dropped window, counted and logged
// without content, not back-pressure on the proxied request. After Shutdown
// it refuses everything. The read lock is held across the non-blocking send
// so Shutdown cannot close the queue underneath it.
//
// A not-eligible job goes to the LOW queue and its refusals are counted in
// AsyncLowDropped; every other job goes to the HIGH queue (AsyncDropped).
func (s *Inline) enqueue(job asyncJob) bool {
	q, dropped := s.queue, &s.asyncDropped
	if job.low {
		q, dropped = s.lowQueue, &s.asyncLowDropped
	}
	s.lifeMu.RLock()
	defer s.lifeMu.RUnlock()
	if s.closed || s.asyncWorkers == 0 {
		// Shut down, or async disabled (logged once at New).
		dropped.Add(1)
		return false
	}
	// Count before the send so a fast worker can never make AsyncCompleted
	// exceed AsyncQueued in a snapshot.
	s.asyncQueued.Add(1)
	if job.low {
		s.asyncLowQueued.Add(1)
	}
	select {
	case q <- job:
		return true
	default:
		s.asyncQueued.Add(-1)
		if job.low {
			s.asyncLowQueued.Add(-1)
		}
		dropped.Add(1)
		s.logQueueFull(job)
		return false
	}
}

// logQueueFull logs a queue-full drop at most once per queueFullLogInterval,
// with the number of drops since the previous line. AsyncDropped carries the
// exact count; the log only has to say that it is happening.
func (s *Inline) logQueueFull(job asyncJob) {
	s.dropLogMu.Lock()
	s.droppedSinceLog++
	now := time.Now()
	if !s.lastDropLog.IsZero() && now.Sub(s.lastDropLog) < queueFullLogInterval {
		s.dropLogMu.Unlock()
		return
	}
	dropped := s.droppedSinceLog
	s.droppedSinceLog = 0
	s.lastDropLog = now
	s.dropLogMu.Unlock()

	queue := "high"
	if job.low {
		queue = "low"
	}
	slog.Warn("semantic async queue is full; windows dropped",
		"dropped", dropped,
		"queue", queue,
		"session_id", job.req.SessionID,
		"request_id", job.req.RequestID,
		"queue_size", cap(s.queue),
		"consequence", "dropped windows are coverage gaps and contribute no risk",
	)
}

// asyncWorker runs queued jobs until Shutdown has closed both queues and
// they are empty. HIGH always comes first: a LOW job is taken only when HIGH
// had nothing ready, and HIGH is checked again before every job, so during
// a Shutdown drain HIGH empties before LOW.
func (s *Inline) asyncWorker() {
	defer s.asyncWG.Done()
	high, low := s.queue, s.lowQueue
	for high != nil || low != nil {
		if high != nil {
			select {
			case job, ok := <-high:
				if !ok {
					high = nil
					continue
				}
				s.runAsync(job)
				continue
			default:
			}
		}
		// HIGH is empty (or closed and drained): wait on both, so a HIGH
		// job arriving now is still taken. A nil channel never fires.
		select {
		case job, ok := <-high:
			if !ok {
				high = nil
				continue
			}
			s.runAsync(job)
		case job, ok := <-low:
			if !ok {
				low = nil
				continue
			}
			s.runAsync(job)
		}
	}
}

// runAsync runs one queued job.
//
// The job gets its own context bounded by AsyncTimeout and by Shutdown,
// waits for a physical worker token (unlike inline, async work may wait),
// and reports through OnAsync with ScopeFutureActivity: by the time it
// finishes the request has been forwarded, so the result can raise session
// risk and affect later activity but can never claim to have protected the
// current request.
//
// Every queued job is delivered to OnAsync exactly once, with a terminal
// Assessment.Outcome, so a sink tracking outstanding work never waits on a
// job that silently vanished:
//   - answered or unanswered: the provider ran (AsyncCompleted).
//   - failed: a provider error or panic, delivered all-unanswered with its
//     ErrorClass (AsyncCompleted).
//   - canceled: the job's context ended — AsyncTimeout or Shutdown — while
//     it waited for a slot or during inference (AsyncCanceled, not
//     AsyncCompleted). It is delivered all-unanswered, so it carries no
//     probability, only the fact that the window was never scored.
//
// Every job that produced no answer releases its dedup claim, so a retry of
// the same request is free to queue the window again.
func (s *Inline) runAsync(job asyncJob) {
	start := s.cfg.Clock()
	if err := s.baseCtx.Err(); err != nil {
		s.cancelJob(job, err, start)
		return
	}
	ctx, cancel := context.WithTimeout(s.baseCtx, s.cfg.AsyncTimeout)
	defer cancel()

	select {
	case <-s.asyncSlots:
	case <-ctx.Done():
		s.cancelJob(job, ctx.Err(), start)
		return
	}
	// select picks randomly when both cases are ready; do not start
	// inference on a context that has already ended.
	if err := ctx.Err(); err != nil {
		s.asyncSlots <- struct{}{}
		s.cancelJob(job, err, start)
		return
	}

	// runOnWorker takes ownership of the async slot acquired above.
	ds, ok, class := s.runOnWorker(ctx, job.in, job.win, job.sigs, &s.asyncPanics, s.asyncSlots)
	if err := ctx.Err(); !ok && err != nil {
		s.cancelJob(job, err, start)
		return
	}
	if !ok && job.id != "" {
		// A provider error, panic or all-unanswered result: delivered as an
		// unknown below, but nothing was learned, so the work is not "done"
		// for dedup.
		s.unclaim(job.id)
	}

	a := s.asyncAssessment(job, ds, start)
	switch {
	case ok:
		a.Outcome = decision.AsyncAnswered
		a.Coverage.ScoredBytes = len(job.win.Text)
		a.Coverage.Complete = a.Coverage.IsComplete()
	case class != "":
		a.Outcome = decision.AsyncFailed
		a.ErrorClass = class
	default:
		a.Outcome = decision.AsyncUnanswered
	}

	// Count before delivery so a callback that signals completion observes
	// an up-to-date AsyncCompleted.
	s.asyncCompleted.Add(1)
	s.deliver(job, a)
}

// asyncAssessment builds the delivered Assessment for one job.
//
// Coverage.ScoredInline stays 0, so IsComplete is false: an async result
// never reports a clean scan of the request it arrived too late for.
// Whether this window answered is read from the decisions and ScoredBytes.
func (s *Inline) asyncAssessment(job asyncJob, ds []decision.Decision, start time.Time) decision.Assessment {
	return decision.Assessment{
		Decisions: ds,
		Scope:     decision.ScopeFutureActivity,
		Coverage: decision.Coverage{
			EligibleWindows: 1,
			EligibleBytes:   len(job.win.Text),
		},
		// The admission record repeats why the window missed the inline
		// lane; an async result never claims inline admission.
		Admissions: []decision.Admission{{
			Window:   job.win.Window,
			Admitted: false,
			Reason:   job.denied,
		}},
		TotalLatency: s.cfg.Clock().Sub(start),
	}
}

// cancelJob records a job that ended without an answer because its context
// ended, releases its dedup claim, and delivers it all-unanswered with
// Outcome AsyncCanceled and the context's error class.
func (s *Inline) cancelJob(job asyncJob, cause error, start time.Time) {
	s.asyncCanceled.Add(1)
	if job.id != "" {
		s.unclaim(job.id)
	}
	a := s.asyncAssessment(job, unanswered(job.sigs, job.win.Window), start)
	a.Outcome = decision.AsyncCanceled
	a.ErrorClass = errorClass(cause)
	s.deliver(job, a)
}

// deliver hands an async result to OnAsync, recovering a callback panic so
// one bad sink cannot kill a worker or the process. The panic value is never
// logged: it could quote the content the callback was handed.
func (s *Inline) deliver(job asyncJob, a decision.Assessment) {
	if s.cfg.OnAsync == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			s.callbackPanics.Add(1)
			slog.Error("semantic async callback panicked; result was not recorded",
				"panic_type", fmt.Sprintf("%T", p),
				"panic_hash", panicHash(p),
				"transform", job.win.Window.Transform,
			)
		}
	}()
	s.cfg.OnAsync(job.req, job.in, a)
}

// Shutdown stops accepting new async work, drains the queue within the
// caller's deadline, and then cancels any job still waiting or running.
//
// It returns nil when every async worker has exited, and ctx.Err() when the
// deadline passed first, so the caller can log that some semantic analysis
// was abandoned rather than silently losing it. After the deadline the
// remaining queued jobs are counted in AsyncCanceled, each is delivered to
// OnAsync as canceled (possibly after Shutdown returns), and the workers exit
// promptly; a provider call that ignores its context may still finish in
// the background, exactly as on the inline path.
//
// Inline assessment keeps working after Shutdown; only async continuation
// stops. Calling Shutdown more than once is safe: a later call waits, under
// its own context, for any workers an earlier call left behind.
func (s *Inline) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.lifeMu.Lock()
		s.closed = true
		close(s.queue)
		close(s.lowQueue)
		s.lifeMu.Unlock()

		go func() {
			s.asyncWG.Wait()
			close(s.drained)
		}()
	})

	// Prefer a finished drain over an expired context when both are ready.
	select {
	case <-s.drained:
		s.cancelBase()
		return nil
	default:
	}
	select {
	case <-s.drained:
		s.cancelBase()
		return nil
	case <-ctx.Done():
		s.cancelBase()
		slog.Warn("semantic scheduler shutdown deadline passed with async work outstanding",
			"queue_depth", len(s.queue),
			"low_queue_depth", len(s.lowQueue),
			"error_class", errorClass(ctx.Err()),
		)
		return ctx.Err()
	}
}

// Compile-time proof that Inline satisfies the spec's Scheduler contract.
var _ decision.Scheduler = (*Inline)(nil)
