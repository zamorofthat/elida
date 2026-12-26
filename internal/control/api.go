package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"elida/internal/approval"
	"elida/internal/config"
	"elida/internal/correlation"
	"elida/internal/dashboard"
	"elida/internal/fingerprint"
	"elida/internal/framework"
	"elida/internal/instruction"
	"elida/internal/panel"
	"elida/internal/policy"
	"elida/internal/redaction"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/websocket"
)

// FingerprintProvider exposes baseline warm-up status for the control API,
// decoupling it from the concrete *fingerprint.M3LiteScorer type.
type FingerprintProvider interface {
	BaselineInfos() []fingerprint.BaselineInfo
	IsShadow() bool
}

// PanelProvider exposes the seated behavioral panel members for the control API.
type PanelProvider interface {
	Members() []panel.MemberInfo
}

// DecisionProvider exposes semantic decision status for the control API.
type DecisionProvider interface {
	DecisionStatus() DecisionStatus
}

// DecisionStatus is the read-only operational view of semantic detection.
//
// This is deliberately on an authenticated route and not on
// /control/health: model identity, checksums and threshold-set versions are
// deployment detail, and /control/health is reachable without credentials so
// liveness probes can use it.
type DecisionStatus struct {
	Enabled       bool   `json:"enabled"`
	Mode          string `json:"mode"`
	EffectiveMode string `json:"effective_mode"`
	// Capability is inline, async_only, degraded or disabled.
	Capability string `json:"capability"`
	// RequireInline echoes decision.require_inline, so a dashboard can
	// distinguish "async_only and that is fine" from a deployment that
	// demanded inline protection (which would not have started without it).
	RequireInline bool   `json:"require_inline"`
	Reason        string `json:"reason,omitempty"`
	Arch          string `json:"arch"`
	SIMD          bool   `json:"simd"`

	// InlineQueueWaitMs is reported read-only. Phase 1 requires it to be
	// zero, so it is not in the editable settings surface; an operator sees
	// the value in force here instead.
	InlineQueueWaitMs int `json:"inline_queue_wait_ms"`

	Model         string   `json:"model,omitempty"`
	ModelVersion  string   `json:"model_version,omitempty"`
	ModelChecksum string   `json:"model_checksum,omitempty"`
	Signals       []string `json:"signals,omitempty"`

	ThresholdSet        string `json:"threshold_set,omitempty"`
	ThresholdSetMatches bool   `json:"threshold_set_matches"`

	BreakerOpen bool `json:"breaker_open"`
	// BreakerOpens counts how many times the circuit breaker opened since
	// start, so a rate can be charted or alerted on. A run of failed inferences
	// makes one open, however many errors it holds.
	BreakerOpens int64 `json:"breaker_opens"`

	// Capacity signals. These, not a fixed requests-per-second figure, are
	// what tell an operator to add replicas or lower concurrency.
	InlineCompletionRatio float64 `json:"inline_completion_ratio"`
	InlineAdmissionRatio  float64 `json:"inline_admission_ratio"`
	AsyncFallbackRatio    float64 `json:"async_fallback_ratio"`
	AsyncQueueDepth       int     `json:"async_queue_depth"`
	AsyncDropped          int64   `json:"async_dropped"`
	// AsyncLowDepth and AsyncLowDropped are the LOW async queue's depth and
	// refusals: not-eligible windows, served only while the HIGH queue
	// (async_queue_depth, async_dropped) is empty.
	AsyncLowDepth    int              `json:"async_low_depth"`
	AsyncLowDropped  int64            `json:"async_low_dropped"`
	MaxInFlight      int64            `json:"max_in_flight"`
	AdmissionReasons map[string]int64 `json:"admission_reasons,omitempty"`

	// InlineSlots and AsyncWorkers are the two lanes of max_concurrency;
	// AsyncWorkers 0 means async continuation is disabled.
	InlineSlots  int `json:"inline_slots"`
	AsyncWorkers int `json:"async_workers"`
	// InlinePanics counts provider panics recovered on the inline lane.
	InlinePanics int64 `json:"inline_panics"`
	// AsyncCanceled counts queued jobs whose async timeout or shutdown ended
	// them before an answer: budget outcomes, not provider failures.
	AsyncCanceled int64 `json:"async_canceled"`
	// InputRejected counts windows the model had nothing to score in.
	InputRejected int64 `json:"input_rejected"`

	// CoverageGaps counts preprocessing budget exhaustions and messages not
	// assessed, by reason. A gap is never a finding and adds no risk; it is
	// reported so partial analysis is visible instead of being mistaken for a
	// clean full scan. The key is always present; messages_not_assessed is
	// present whenever semantic assessment is running.
	CoverageGaps map[string]int64 `json:"coverage_gaps"`
	// AlreadyAssessed counts messages skipped because their session already
	// had them scored. It is not a gap: the content was analyzed earlier.
	AlreadyAssessed int64 `json:"already_assessed"`
	// AsyncDroppedNoSession counts async results that arrived for a session
	// the runner no longer (or never) had bound: ended sessions, and
	// sessions refused because the live-binding safety limit was reached.
	AsyncDroppedNoSession int64 `json:"async_dropped_no_session"`
	// AsyncDroppedDisabled counts async results delivered while decision.mode
	// was disabled at runtime: dropped unrecorded and settled as unanswered
	// (also in coverage_gaps as async_dropped_disabled).
	AsyncDroppedDisabled int64 `json:"async_dropped_disabled"`
	// ShadowMatchesDropped counts shadow correlation matches discarded
	// because their session instance ended (or its ID was reused) while
	// the match was being computed. A content-free integer; 0 when no
	// shadow correlator runs.
	ShadowMatchesDropped int64 `json:"shadow_matches_dropped"`
	// ShadowCorrelation is the semantic runner's shadow correlator's
	// counters (content-free sizes and counts). Nil when no shadow
	// correlator runs (correlation disabled, or semantic detection off).
	// Policy correlation's counters are on /control/flagged/stats.
	ShadowCorrelation *correlation.Stats `json:"shadow_correlation,omitempty"`

	// Limits are the restart-only values in force; the Settings page shows
	// them read-only. Changing one needs elida.yaml and a restart.
	Limits DecisionLimits `json:"limits"`
}

// DecisionLimits are the restart-only decision settings in force (plan D5,
// D6, D11).
type DecisionLimits struct {
	ThresholdSet      string  `json:"threshold_set"`
	ElevatedThreshold float64 `json:"elevated_threshold"`
	InlineTimeoutMs   int     `json:"inline_timeout_ms"`
	MaxConcurrency    int     `json:"max_concurrency"`
	MaxInlineTokens   int     `json:"max_inline_tokens"`
	MaxInlineWindows  int     `json:"max_inline_windows"`
	MaxAsyncWindows   int     `json:"max_async_windows"`
	AsyncQueueSize    int     `json:"async_queue_size"`
}

// DecisionConfigurer applies runtime decision settings (decision.mode and
// decision.preprocessing.*) to the running semantic detection.
//
// ValidateDecisionSettings returns why next cannot be applied (empty when
// it can) without changing anything: runtime facts such as whether
// semantic detection is running and whether enforce has a matching
// threshold set. ApplyDecisionSettings applies next and re-derives the
// effective mode from policyMode; it is called after every settings save or
// reset, so a policy.mode change re-caps the runner (plan D8).
type DecisionConfigurer interface {
	ValidateDecisionSettings(next config.DecisionSettings, policyMode string) []string
	ApplyDecisionSettings(next config.DecisionSettings, policyMode string) error
}

// Handler handles control API requests
type Handler struct {
	access
	live          *session.LiveFeed
	streamCtx     context.Context
	stopStreams   context.CancelFunc
	store         session.Store
	manager       *session.Manager
	historyStore  *storage.SQLiteStore
	policyEngine  *policy.Engine
	redactor      redaction.Redactor
	wsHandler     *websocket.Handler
	dashboard     *dashboard.Handler
	settingsStore *config.SettingsStore
	// baseRules are the policy rules the engine held when it was attached.
	baseRules     []policy.Rule
	fingerprinter FingerprintProvider
	panelProvider PanelProvider
	// decisionProvider reports semantic detection status; nil means the
	// feature is off.
	decisionProvider DecisionProvider
	kvEvents         func() map[string]map[string]uint64
	// decisionConfigurer applies runtime decision settings; nil means
	// decision changes are validated only by config rules and never applied.
	decisionConfigurer DecisionConfigurer
	// settingsMu serializes settings writes (validate, save, apply) so two
	// concurrent PUTs cannot each validate against the same previous state,
	// and so applies reach the policy engine and the runner in save order.
	// No SettingsStore lock is held while it is, and the configurer never
	// calls back into the handler.
	settingsMu sync.Mutex
	mux        *http.ServeMux

	// Authentication
	outcomeReporters []config.OutcomeReporter
	authEnabled      bool
	apiKey           string

	// instructionRegistry, when set, adds instruction_integrity to /control/stats
	instructionRegistry *instruction.Registry

	// Capture mode for display in health endpoint
	captureMode string

	// legacyHealthDecision restores the deprecated posture block on the
	// unauthenticated health route. See WithLegacyHealthDecision.
	legacyHealthDecision bool
}

// Option configures a Handler.
type Option func(*Handler)

// WithOutcomeReporters enables client-scoped outcomes and experiment history.
func WithOutcomeReporters(reporters []config.OutcomeReporter) Option {
	return func(h *Handler) { h.outcomeReporters = reporters }
}

// WithHistory enables session history storage.
func WithHistory(store *storage.SQLiteStore) Option {
	return func(h *Handler) { h.historyStore = store }
}

// WithRedactor sets the redactor applied to flagged-session content served
// live (/control/flagged and /control/flagged/{id}). Stored records are
// redacted when they are saved; this covers the window before that, while the
// session is still held in memory. A nil redactor serves content as captured.
func WithRedactor(r redaction.Redactor) Option {
	return func(h *Handler) { h.redactor = r }
}

// WithPolicy enables the policy engine.
func WithPolicy(engine *policy.Engine) Option {
	return func(h *Handler) {
		h.policyEngine = engine
		// The rules in force at startup (the preset and elida.yaml's rules)
		// are not part of the settings. Keep them: every settings save
		// reloads the engine, and the reload layers the saved settings over
		// this base instead of replacing it.
		if engine != nil {
			h.baseRules = append([]policy.Rule(nil), engine.GetConfig().Rules...)
		}
	}
}

// WithInstructionRegistry attaches the instruction registry so /control/stats
// can report instruction provenance state.
func WithInstructionRegistry(reg *instruction.Registry) Option {
	return func(h *Handler) { h.instructionRegistry = reg }
}

// WithAuth enables API key authentication on /control/* endpoints.
func WithAuth(apiKey string) Option {
	return func(h *Handler) {
		h.authEnabled = true
		h.apiKey = apiKey
	}
}

// WithLegacyHealthDecision puts the detector posture block back on the
// unauthenticated /control/health, in exactly the shape v0.30.0 and v0.31.0
// served: capability, a fixed content-free reason, the effective mode, the
// threshold-set match and the breaker state.
//
// Deprecated: those five facts together tell any caller who can reach the
// control port whether anything is enforcing and whether it is working right
// now, which is reconnaissance an attacker would otherwise have to pay for.
// This exists so a deployment that already scrapes them can upgrade without
// losing them, and it will be removed. Read them from the authenticated
// /control/decision instead.
func WithLegacyHealthDecision() Option {
	return func(h *Handler) { h.legacyHealthDecision = true }
}

// New creates a new control API handler with the given options.
func New(store session.Store, manager *session.Manager, opts ...Option) *Handler {
	h := &Handler{
		store:       store,
		manager:     manager,
		dashboard:   dashboard.New(),
		mux:         http.NewServeMux(),
		captureMode: "disabled",
	}

	h.streamCtx, h.stopStreams = context.WithCancel(context.Background())
	for _, opt := range opts {
		opt(h)
	}

	if h.historyStore != nil && len(h.outcomeReporters) != 0 {
		h.historyStore = h.historyStore.WithLiveSessions(store)
	}

	// Dashboard UI (catch-all pattern for Go 1.22+)
	h.mux.Handle("/{path...}", h.dashboard)

	// Control API endpoints
	h.mux.HandleFunc("/control/health", h.handleHealth)
	h.mux.HandleFunc("/control/ready", h.handleReady)
	h.mux.HandleFunc("/control/stats", h.handleStats)
	if h.authEnabled && (h.apiKey != "" || h.oidc != nil) && manager != nil {
		h.live = manager.EnableLive()
		if h.policyEngine != nil {
			h.policyEngine.SetRiskObserver(h.live.RiskChanged)
		}
	}
	h.mux.HandleFunc("/control/sessions/events", h.liveEvents)
	h.mux.HandleFunc("/control/sessions", h.handleSessions)
	h.mux.HandleFunc("/control/sessions/{id}", h.handleSession)
	h.mux.HandleFunc("/control/sessions/{id}/{action}", h.handleSession)

	// History endpoints (only if history store is available)
	h.mux.HandleFunc("/control/history", h.handleHistory)
	h.mux.HandleFunc("/control/history/stats", h.handleHistoryStats)
	h.mux.HandleFunc("/control/history/timeseries", h.handleTimeSeries)
	h.mux.HandleFunc("/control/history/{id}/integrity", h.handleHistoryIntegrity)
	h.mux.HandleFunc("/control/history/{id}", h.handleHistorySession)

	// Policy/flagged sessions endpoints
	h.mux.HandleFunc("/control/policy", h.handlePolicy)
	h.mux.HandleFunc("/control/flagged", h.handleFlagged)
	h.mux.HandleFunc("/control/flagged/stats", h.handleFlaggedStats)
	h.mux.HandleFunc("/control/flagged/{id}", h.handleFlaggedSession)

	// Voice sessions endpoints (live)
	h.mux.HandleFunc("/control/voice", h.handleVoiceSessions)
	h.mux.HandleFunc("/control/voice/{sessionID}", h.handleVoiceSession)
	h.mux.HandleFunc("/control/voice/{sessionID}/{rest...}", h.handleVoiceSession)

	// Voice session history endpoints (persisted CDRs)
	h.mux.HandleFunc("/control/voice-history", h.handleVoiceHistory)
	h.mux.HandleFunc("/control/voice-history/stats", h.handleVoiceHistoryStats)
	h.mux.HandleFunc("/control/voice-history/{id}", h.handleVoiceHistorySession)

	// TTS (Text-to-Speech) tracking endpoints
	h.mux.HandleFunc("/control/tts", h.handleTTSRequests)
	h.mux.HandleFunc("/control/tts/stats", h.handleTTSStats)

	// Events audit log endpoints
	h.mux.HandleFunc("/control/events", h.handleEvents)
	h.mux.HandleFunc("/control/events/stats", h.handleEventStats)
	h.mux.HandleFunc("/control/events/{sessionID}/{eventID}/proof", h.handleEventProof)
	h.mux.HandleFunc("/control/events/{id}", h.handleSessionEvents)

	// Settings endpoints (layered config)
	h.mux.HandleFunc("/control/settings", h.guardWrites("settings.write", h.handleSettings))
	if h.approvals != nil {
		h.mux.HandleFunc("/control/approvals", h.handleApprovals)
		h.mux.HandleFunc("/control/approvals/{id}/{decision}", h.handleApprovals)
	}
	if h.fleet != nil {
		h.mux.HandleFunc("/control/fleet", h.guardWrites("fleet.write", h.fleet.ServeAdmin))
	}
	h.mux.HandleFunc("/control/settings/defaults", h.handleSettingsDefaults)
	h.mux.HandleFunc("/control/settings/local", h.guardWrites("settings.write", h.handleSettingsLocal))
	h.mux.HandleFunc("/control/settings/diff", h.handleSettingsDiff)

	// Instruction file integrity
	h.mux.HandleFunc("/control/instructions", h.handleInstructionFiles)
	h.mux.HandleFunc("/control/instructions/paths", h.handleInstructionPaths)
	h.mux.HandleFunc("/control/instructions/{hash}", h.handleInstructionFile)

	// Fingerprint baseline visibility
	h.mux.HandleFunc("/control/fingerprint/baselines", h.handleFingerprintBaselines)

	// Behavioral panel roster (read-only)
	h.mux.HandleFunc("/control/panel", h.handlePanel)

	// Semantic decision status (read-only, authenticated like every
	// /control/* route except /control/health)
	h.mux.HandleFunc("/control/decision", h.handleDecision)

	return h
}

// SetWebSocketHandler sets the WebSocket handler for voice session access
func (h *Handler) SetWebSocketHandler(wsHandler *websocket.Handler) {
	h.wsHandler = wsHandler
}

// SetCaptureMode sets the capture mode for display in the health endpoint
func (h *Handler) SetCaptureMode(mode string) {
	h.captureMode = mode
}

// SetSettingsStore sets the settings store for the handler
func (h *Handler) SetSettingsStore(store *config.SettingsStore) {
	h.settingsStore = store
}

// SetFingerprinter sets the fingerprint provider used to report baseline warm-up status.
func (h *Handler) SetFingerprinter(fp FingerprintProvider) {
	h.fingerprinter = fp
}

// SetPanel sets the panel provider used to report the seated behavioral panel roster.
func (h *Handler) SetPanel(p PanelProvider) {
	h.panelProvider = p
}

// SetKVEventCounts supplies per-backend counts for /control/stats.
func (h *Handler) SetKVEventCounts(f func() map[string]map[string]uint64) { h.kvEvents = f }

// SetDecisionProvider sets the provider used to report semantic decision
// status. Call it before serving starts.
func (h *Handler) SetDecisionProvider(p DecisionProvider) {
	h.decisionProvider = p
}

// SetDecisionConfigurer sets the configurer that applies runtime decision
// settings on every settings save. Call it before serving starts.
func (h *Handler) SetDecisionConfigurer(c DecisionConfigurer) {
	h.decisionConfigurer = c
}

// layeredRules returns the policy rules the engine should run for the given
// settings: the rules loaded at startup, minus the ones settings disable and the
// ones a saved custom rule of the same name replaces, plus the saved custom rules.
func (h *Handler) layeredRules(merged config.Settings) []policy.Rule {
	var rules []policy.Rule
	// Local overrides default, as config loading applies to presets.
	disabled := make(map[string]bool, len(merged.Policy.DisabledRules))
	for _, name := range merged.Policy.DisabledRules {
		disabled[name] = true
	}
	overridden := make(map[string]bool, len(merged.Policy.CustomRules))
	for _, cr := range merged.Policy.CustomRules {
		overridden[cr.Name] = true
	}
	for _, r := range h.baseRules {
		if disabled[r.Name] || overridden[r.Name] {
			continue
		}
		rules = append(rules, r)
	}

	// Convert custom rules from Settings to policy Rules
	for _, cr := range merged.Policy.CustomRules {
		if config.ReservedRuleName(cr.Name) {
			// saveSettings refuses new ones; one saved earlier (an older
			// release, or a hand edit) is kept in settings.yaml. Skipped so
			// a regex rule never records under the semantic runner's name
			// or a correlation match's "correlation." name.
			slog.Warn("custom rule skipped: the name is reserved for semantic detection or temporal correlation", "rule", cr.Name)
			continue
		}
		rule := policy.Rule{
			Name:           cr.Name,
			Type:           policy.RuleType(cr.Type),
			Target:         policy.RuleTarget(cr.Target),
			Patterns:       cr.Patterns,
			Threshold:      cr.Threshold,
			ThresholdFloat: cr.ThresholdFloat,
			MinSamples:     cr.MinSamples,
			Severity:       policy.Severity(cr.Severity),
			Description:    cr.Description,
			Action:         cr.Action,
			Frameworks:     cr.Frameworks,
		}
		rules = append(rules, rule)
	}
	return rules
}

// ApplySavedPolicyRules puts the rule settings saved before this start
// (disabled_rules and custom rules) in force. Nothing else applied them at
// startup, so a rule saved as disabled came back after a restart until the next
// save. Only the rules are applied: the policy mode and the risk ladder keep
// the values elida.yaml gave them. With no saved rule settings it does nothing.
func (h *Handler) ApplySavedPolicyRules() {
	if h.settingsStore == nil || h.policyEngine == nil {
		return
	}
	merged := h.settingsStore.GetMerged()
	if len(merged.Policy.DisabledRules) == 0 && len(merged.Policy.CustomRules) == 0 {
		return
	}
	cfg := h.policyEngine.GetConfig()
	cfg.Rules = h.layeredRules(merged)
	h.policyEngine.ReloadConfig(cfg)
}

// reloadPolicyEngine applies current settings to the policy engine and the
// decision configurer without restart.
func (h *Handler) reloadPolicyEngine() {
	if h.settingsStore == nil {
		return
	}

	merged := h.settingsStore.GetMerged()

	// Convert Settings to policy.Config
	mode := "enforce"
	if merged.Policy.Mode != nil {
		mode = *merged.Policy.Mode
	}

	if h.decisionConfigurer != nil {
		// The runner re-derives its effective mode from policy.mode here
		// (plan D8), so there is no stale cap to warn about. Applied even
		// without a policy engine: the runner then caps to shadow itself.
		if err := h.decisionConfigurer.ApplyDecisionSettings(merged.Decision, mode); err != nil {
			slog.Error("decision settings not applied", "error", err)
		}
	}
	if h.policyEngine == nil {
		return
	}

	cfg := policy.Config{
		Enabled:        merged.Policy.Enabled != nil && *merged.Policy.Enabled,
		Mode:           mode,
		CaptureContent: true,
		// Temporal correlation is restart-only and not a Settings field
		// (Plan B D4): carry the block in force, which is elida.yaml's,
		// unchanged. The engine then keeps its correlator and every
		// session's correlation state across the reload.
		Correlation: h.policyEngine.GetConfig().Correlation,
	}

	if merged.Capture.MaxCaptureSize != nil {
		cfg.MaxCaptureSize = *merged.Capture.MaxCaptureSize
	}

	// Build risk ladder config
	if merged.Policy.RiskLadder != nil {
		cfg.RiskLadder.Enabled = merged.Policy.RiskLadder.Enabled != nil && *merged.Policy.RiskLadder.Enabled
		// Convert Settings thresholds to policy thresholds
		if merged.Policy.RiskLadder.WarnScore != nil {
			cfg.RiskLadder.Thresholds = append(cfg.RiskLadder.Thresholds, policy.RiskThreshold{
				Score:  float64(*merged.Policy.RiskLadder.WarnScore),
				Action: policy.ActionWarn,
			})
		}
		if merged.Policy.RiskLadder.ThrottleScore != nil {
			cfg.RiskLadder.Thresholds = append(cfg.RiskLadder.Thresholds, policy.RiskThreshold{
				Score:        float64(*merged.Policy.RiskLadder.ThrottleScore),
				Action:       policy.ActionThrottle,
				ThrottleRate: 10,
			})
		}
		if merged.Policy.RiskLadder.BlockScore != nil {
			cfg.RiskLadder.Thresholds = append(cfg.RiskLadder.Thresholds, policy.RiskThreshold{
				Score:  float64(*merged.Policy.RiskLadder.BlockScore),
				Action: policy.ActionBlock,
			})
		}
		if merged.Policy.RiskLadder.TerminateScore != nil {
			cfg.RiskLadder.Thresholds = append(cfg.RiskLadder.Thresholds, policy.RiskThreshold{
				Score:  float64(*merged.Policy.RiskLadder.TerminateScore),
				Action: policy.ActionTerminate,
			})
		}
	}

	cfg.Rules = h.layeredRules(merged)

	h.policyEngine.ReloadConfig(cfg)
	if h.decisionConfigurer == nil {
		h.warnStaleDecisionCap(mode)
	}
}

// warnStaleDecisionCap logs a WARN when a runtime policy.mode change no
// longer matches semantic detection's effective mode. It runs only when no
// DecisionConfigurer is wired (tests and embedders): main wires one, which
// re-caps the runner on every save instead. Without a configurer the cap
// computed at startup stays in force, so the effective mode reported at
// /control/decision is stale until restart. The policy engine's own mode
// still governs whether its ladder acts.
func (h *Handler) warnStaleDecisionCap(policyMode string) {
	if h.decisionProvider == nil {
		return
	}
	st := h.decisionProvider.DecisionStatus()
	if st.Mode != "enforce" || (st.EffectiveMode != "enforce" && st.EffectiveMode != "audit") {
		return
	}
	want := "enforce"
	if policyMode == "audit" {
		want = "audit"
	}
	if want != st.EffectiveMode {
		slog.Warn("policy.mode changed at runtime; semantic detection keeps the effective mode computed at startup until restart",
			"policy_mode", policyMode,
			"decision_mode", st.Mode,
			"decision_effective_mode", st.EffectiveMode,
			"effective_mode_after_restart", want,
		)
	}
}

// ServeHTTP implements http.Handler
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Add CORS headers for dashboard access (same-origin only)
	origin := r.Header.Get("Origin")
	if origin != "" {
		// Parse the Origin URL and compare hostname directly to prevent
		// subdomain tricks (e.g., evil-api.example.com.attacker.net)
		parsedOrigin, err := url.Parse(origin)
		if err == nil && parsedOrigin.Host == r.Host {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
	} else {
		// No Origin header — non-browser request (curl, etc.), allow
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, "+approval.Header)

	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Agent credentials work only on this sync endpoint.
	if h.fleet != nil && r.URL.Path == "/control/fleet/sync" {
		h.fleet.ServeSync(w, r)
		return
	}
	// Reporter credentials authorize only these exact paths. All other
	// control routes keep the existing administrator check below.
	switch r.URL.Path {
	case "/control/outcomes", "/control/experiments", "/control/comparisons", recommendationPath, reviewPath:
		h.handleReporter(w, r)
		return
	}

	// Check authentication for /control/* endpoints.
	//
	// Two probe routes are exempt, because a liveness or readiness probe
	// cannot carry credentials (Feedback #5). Both are deliberately
	// information-free: /control/health answers 200 and a timestamp,
	// /control/ready answers a status code with no body. Nothing else may
	// join them — an exempt route that reports state is an oracle for
	// anyone who can reach the port.
	if h.authEnabled && strings.HasPrefix(r.URL.Path, "/control/") && !probeRoute(r.URL.Path) {
		h.serveAuthorized(w, r)
		return
	}

	h.mux.ServeHTTP(w, r)
}

// checkAuth verifies the request has a valid API key using constant-time comparison
func (h *Handler) checkAuth(r *http.Request) bool {
	if h.apiKey == "" {
		return false
	}
	// Check Authorization header (Bearer token)
	authHeader := r.Header.Get("Authorization")
	if authHeader != "" {
		// Support "Bearer <key>" format
		if strings.HasPrefix(authHeader, "Bearer ") {
			token := strings.TrimPrefix(authHeader, "Bearer ")
			if secureCompare(token, h.apiKey) {
				return true
			}
		}
		// Also support just the key directly
		if secureCompare(authHeader, h.apiKey) {
			return true
		}
	}

	if apiKey := r.Header.Get("X-API-Key"); secureCompare(apiKey, h.apiKey) {
		return true
	}

	return false
}

// secureCompare performs a constant-time string comparison to prevent timing attacks
func secureCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// handleHealth handles GET /control/health
// Returns minimal payload (status + timestamp) for liveness probes.
// Version/CaptureMode available only via authenticated endpoints (/control/stats, /control/settings).
//
// When semantic detection is wired, it adds "decision": the capability enum
// and a fixed, content-free reason for it, so an orchestrator can see a
// degraded or async-only deployment. Model identity, checksums, the
// architecture detail and every counter stay on the authenticated
// /control/decision.
func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Liveness only. Detector state is deliberately absent: capability, the
	// effective mode, the threshold-set match and the breaker state together
	// answer "is anything enforcing, and is it working right now" to any
	// caller who can reach this port, which is reconnaissance an attacker
	// would otherwise have to pay for. All of it is on /control/decision,
	// behind the credential. /control/ready carries the one bit an operator
	// needs without a credential, as a status code.
	response := map[string]any{
		"status":    "ok",
		"timestamp": time.Now(),
	}
	// Opt-in and deprecated: see WithLegacyHealthDecision. Off by default, so
	// the route above is what an unconfigured deployment serves.
	if h.legacyHealthDecision && h.decisionProvider != nil {
		st := h.decisionProvider.DecisionStatus()
		response["decision"] = map[string]any{
			"capability":            st.Capability,
			"reason":                healthCapabilityReason(st.Capability),
			"effective_mode":        st.EffectiveMode,
			"threshold_set_matches": st.ThresholdSetMatches,
			"breaker_open":          st.BreakerOpen,
		}
	}
	writeJSON(w, http.StatusOK, response)
}

// healthCapabilityReason maps a capability to a fixed, content-free sentence.
// It never reports a path, a model identity or a provider error string, which
// is why the deprecated health block could carry a reason at all.
func healthCapabilityReason(capability string) string {
	switch capability {
	case "inline":
		return "accelerated inference is available; inline results can protect the current request"
	case "async_only":
		return "this build cannot meet an inline budget; results protect later activity only"
	case "degraded":
		return "semantic detection was enabled but the model could not be loaded or verified; no detection is active"
	case "disabled":
		return "semantic detection is off"
	default:
		return "unknown capability"
	}
}

// handleReady handles GET /control/ready: the readiness probe.
//
// It is a status code with no body, and no body is the design — a body is
// where facts accumulate, and this route is unauthenticated for the same
// reason health is: probes cannot carry credentials.
//
// Stop routing new traffic here while required detection is degraded or
// session history writes are failing. Details belong on authenticated stats.
//
// Liveness stays on /control/health, which always answers 200 while the
// process serves. Returning 503 there would fail the liveness probe too and
// restart the container on a loop.
func (h *Handler) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.historyStore != nil && h.historyStore.HistoryStats().Degraded {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if h.decisionProvider != nil {
		st := h.decisionProvider.DecisionStatus()
		if st.Enabled && st.Capability == "degraded" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// probeRoute reports whether a path is one of the two unauthenticated probe
// routes. It is the only exemption from control-API authentication.
func probeRoute(path string) bool {
	return path == "/control/health" || path == "/control/ready"
}

// handleStats handles GET /control/stats
func (h *Handler) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	resp := statsResponse{
		Stats:        h.manager.Stats(),
		Capabilities: h.capabilities(),
	}
	if h.historyStore != nil {
		stats := h.historyStore.HistoryStats()
		resp.History = &stats
	}
	if r.URL.Query().Get("runtime") == "1" {
		// Read the last completed GC without forcing a collection during a run.
		samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/sched/goroutines:goroutines"}}
		metrics.Read(samples)
		heap := samples[0].Value.Uint64()
		resp.HeapLiveBytes = &heap
		resp.Goroutines = samples[1].Value.Uint64()
	}
	if h.kvEvents != nil {
		resp.KVEvents = h.kvEvents()
	}
	if h.instructionRegistry != nil {
		ii := h.instructionRegistry.Stats()
		resp.InstructionIntegrity = &ii
	}
	writeJSON(w, http.StatusOK, resp)
}

// statsResponse carries the session statistics plus what this ELIDA can do.
// Stats is embedded, so every field it has always had stays at the top level
// of the response and existing consumers are unaffected.
type statsResponse struct {
	History *storage.HistoryStats `json:"history,omitempty"`
	session.Stats
	HeapLiveBytes        *uint64                      `json:"heap_live_bytes,omitempty"`
	Goroutines           uint64                       `json:"goroutines,omitempty"`
	KVEvents             map[string]map[string]uint64 `json:"kv_events,omitempty"`
	Capabilities         capabilities                 `json:"capabilities"`
	InstructionIntegrity *instruction.Stats           `json:"instruction_integrity,omitempty"`
}

// capabilities describes optional subsystems so a client can tell a feature
// that is switched off from one that is on and simply has no data. Without
// it the dashboard has to infer that from an error status, which it cannot
// do for a subsystem that answers 200 with an empty list.
type capabilities struct {
	Voice voiceCapability `json:"voice"`
}

// voiceCapability reports whether voice sessions can be recorded at all.
//
// It is deliberately computed rather than read from config: voice needs the
// WebSocket transport AND voice_sessions.enabled, and each is off by default,
// so either one being false means the Voice view can never show anything.
// Protocols lists what will actually be parsed, which is not necessarily what
// the config names.
type voiceCapability struct {
	Enabled   bool     `json:"enabled"`
	Protocols []string `json:"protocols"`
}

// capabilities reports the optional subsystems that are live in this process.
func (h *Handler) capabilities() capabilities {
	caps := capabilities{Voice: voiceCapability{Protocols: []string{}}}
	if h.wsHandler == nil {
		// No WebSocket transport: no handler was ever constructed, so no
		// frame can arrive to start a voice session.
		return caps
	}
	caps.Voice.Enabled = h.wsHandler.VoiceTrackingEnabled()
	if protos := h.wsHandler.EnabledVoiceProtocols(); len(protos) > 0 {
		caps.Voice.Protocols = protos
	}
	return caps
}

// handleSessions handles GET /control/sessions
func (h *Handler) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Query params for filtering
	query := r.URL.Query()
	stateFilter := query.Get("state")
	activeOnly := query.Get("active") == "true"

	var sessions []*session.Session
	if activeOnly || stateFilter == "active" {
		sessions = h.manager.ListActive()
	} else {
		sessions = h.manager.ListAll()
	}

	// Convert to response format
	response := SessionsResponse{
		Sessions: make([]SessionInfo, 0, len(sessions)),
	}

	for _, s := range sessions {
		snap := s.Snapshot()
		info := h.buildSessionInfo(&snap, s)
		response.Sessions = append(response.Sessions, info)
	}

	response.Total = len(response.Sessions)

	writeJSON(w, http.StatusOK, response)
}

// handleSession handles requests to /control/sessions/{id}/{action...}
func (h *Handler) handleSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	action := r.PathValue("action")

	switch r.Method {
	case http.MethodGet:
		switch action {
		case "turns":
			h.getSessionTurns(w, r, sessionID)
		case "risk-curve":
			h.getSessionRiskCurve(w, sessionID)
		case "behavior":
			h.getSessionBehavior(w, sessionID)
		default:
			h.getSession(w, sessionID)
		}
	case http.MethodPost:
		switch action {
		case "kill":
			h.killSession(w, r, sessionID)
		case "terminate":
			h.terminateSession(w, sessionID)
		case "resume":
			h.resumeSession(w, r, sessionID)
		case "unpin":
			h.unpinSession(w, sessionID)
		default:
			http.Error(w, "Unknown action", http.StatusBadRequest)
		}
	case http.MethodDelete:
		h.killSession(w, r, sessionID)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// A failed write can have an unknown outcome. Only a notification error
// means we positively confirmed the block before the failure.
func writeSessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, session.ErrKillNotification):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "kill_notification_failed", "persisted": true})
	case errors.Is(err, session.ErrSessionChanged):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "session_changed"})
	case errors.Is(err, session.ErrSessionNotFound):
		http.Error(w, "Session not found", http.StatusNotFound)
	default:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session_store_unavailable"})
	}
}

// getSession handles GET /control/sessions/{id}
func (h *Handler) getSession(w http.ResponseWriter, id string) {
	sess, err := h.manager.Lookup(id)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	if sess == nil {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	snap := sess.Snapshot()
	info := h.buildSessionInfo(&snap, sess)
	// Detail path only: the snapshot already holds a deep copy taken under
	// the session lock.
	info.SemanticShadow = snap.SemanticShadow
	info.CorrelationShadow = snap.CorrelationShadow
	info.SemanticShadowDropped = snap.SemanticShadowDropped
	info.CorrelationShadowDropped = snap.CorrelationShadowDropped
	// GetFlaggedSession returns a deep copy, so the list is the caller's.
	if h.policyEngine != nil {
		if fs := h.policyEngine.GetFlaggedSession(id); fs != nil {
			info.SemanticDecisions = fs.SemanticDecisions
		}
	}

	writeJSON(w, http.StatusOK, info)
}

// killRequest is the optional body of a kill: how long requests for the
// session are refused. Omitted, "" or "default": the configured kill_block.
// "permanent", "until_hour_change" or a duration such as "30m": that, for
// this session only.
type killRequest struct {
	Block string `json:"block"`
}

// killSession handles POST /control/sessions/{id}/kill
func (h *Handler) killSession(w http.ResponseWriter, r *http.Request, id string) {
	var req killRequest
	if r.Body != nil && r.Method == http.MethodPost {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
		if err != nil {
			http.Error(w, "Cannot read request body", http.StatusBadRequest)
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, `Invalid body: want {"block": "permanent" | "until_hour_change" | "30m"}`, http.StatusBadRequest)
				return
			}
		}
	}
	kb, set, err := session.ParseKillBlock(req.Block)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	slog.Info("kill request received", "session_id", id, "block", req.Block)

	var override *session.KillBlockConfig
	if set {
		override = &kb
	}
	killed, err := h.manager.KillWithBlockChecked(id, override)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	if killed {
		block := req.Block
		if !set {
			block = "default"
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "killed",
			"session_id": id,
			"block":      block,
		})
	} else {
		http.Error(w, "Session not found or already terminated", http.StatusNotFound)
	}
}

// unpinSession handles POST /control/sessions/{id}/unpin: a session that
// failed over stays on its fallback; this sends its next request back
// through normal routing.
func (h *Handler) unpinSession(w http.ResponseWriter, id string) {
	unpinned, err := h.manager.UnpinChecked(id)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	status := "not_pinned"
	if unpinned {
		status = "unpinned"
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status, "session_id": id})
}

// resumeSession handles POST /control/sessions/{id}/resume
func (h *Handler) resumeSession(w http.ResponseWriter, r *http.Request, id string) {
	slog.Info("resume request received", "session_id", id)

	pending := errors.New("approval required")
	resumed, err := h.manager.ResumeWithCheck(id, func(start time.Time, resumes uint64) error {
		if h.rules.Requires("session.resume") {
			req := approval.Request{Action: "session.resume", Subject: principal(r).Subject, SessionID: id}
			kill := start.UTC().Format(time.RFC3339Nano) + "/" + strconv.FormatUint(resumes, 10)
			if !h.approvals.Require(w, r, req, nil, kill) {
				return pending
			}
		}
		client, _, named := strings.Cut(id, ":")
		if named && h.historyStore != nil {
			for _, reporter := range h.outcomeReporters {
				if reporter.Client == client {
					return h.historyStore.MarkResumed(r.Context(), id, start)
				}
			}
		}
		return nil
	})
	if errors.Is(err, pending) {
		return
	}
	if err != nil {
		if errors.Is(err, session.ErrSessionStore) || errors.Is(err, session.ErrSessionChanged) {
			writeSessionError(w, err)
			return
		}
		http.Error(w, "Cannot invalidate prior session outcome", http.StatusServiceUnavailable)
		return
	}
	if resumed {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "resumed",
			"session_id": id,
		})
	} else {
		// Check if it's terminated
		sess, err := h.manager.Lookup(id)
		if err != nil {
			writeSessionError(w, err)
			return
		}
		if sess != nil && sess.IsTerminated() {
			http.Error(w, "Session is terminated and cannot be resumed", http.StatusForbidden)
			return
		}
		http.Error(w, "Session not found or not in killed state", http.StatusNotFound)
	}
}

// terminateSession handles POST /control/sessions/{id}/terminate
func (h *Handler) terminateSession(w http.ResponseWriter, id string) {
	slog.Warn("terminate request received", "session_id", id)

	terminated, err := h.manager.TerminateChecked(id)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	if terminated {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "terminated",
			"session_id": id,
			"message":    "Session permanently terminated, cannot be resumed",
		})
	} else {
		http.Error(w, "Session not found or already terminated", http.StatusNotFound)
	}
}

// writeJSON writes a JSON response
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}

// SessionsResponse represents a list of sessions
type SessionsResponse struct {
	Total    int           `json:"total"`
	Sessions []SessionInfo `json:"sessions"`
}

// SessionInfo represents session information for API responses
type SessionInfo struct {
	ID           string            `json:"id"`
	State        string            `json:"state"`
	StartTime    time.Time         `json:"start_time"`
	LastActivity time.Time         `json:"last_activity"`
	EndTime      *time.Time        `json:"end_time,omitempty"`
	Duration     string            `json:"duration"`
	IdleTime     string            `json:"idle_time"`
	RequestCount int               `json:"request_count"`
	BytesIn      int64             `json:"bytes_in"`
	BytesOut     int64             `json:"bytes_out"`
	Backend      string            `json:"backend"`
	BackendsUsed map[string]int    `json:"backends_used,omitempty"`
	ClientAddr   string            `json:"client_addr"`
	Metadata     map[string]string `json:"metadata,omitempty"`

	// Extended fields for dashboard
	ToolCalls      int            `json:"tool_calls"`
	ToolCallCounts map[string]int `json:"tool_call_counts,omitempty"`
	TokensIn       int64          `json:"tokens_in"`
	TokensOut      int64          `json:"tokens_out"`
	TokensCached   int64          `json:"tokens_cached"`

	CacheByBackend map[string]session.CacheStats `json:"cache_by_backend,omitempty"`

	RiskScore      float64  `json:"risk_score,omitempty"`
	CurrentAction  string   `json:"current_action,omitempty"`
	FailedBackends []string `json:"failed_backends,omitempty"`
	PinnedBackend  string   `json:"pinned_backend,omitempty"`

	LastTermsFinding *session.TermsFinding `json:"last_terms_finding,omitempty"`

	Agreement          *session.Agreement      `json:"agreement,omitempty"`
	FailoverEvents     []session.FailoverEvent `json:"failover_events,omitempty"`
	TranslationDropped map[string]int          `json:"translation_dropped,omitempty"`

	Terminated   bool `json:"terminated,omitempty"`
	MessageCount int  `json:"message_count"`

	// KillBlock is how a killed session blocks requests: "duration",
	// "until_hour_change" or "permanent". BlockedUntil is when the block
	// ends, absent for permanent. Both are absent for a session that is not
	// killed.
	KillBlock    string     `json:"kill_block,omitempty"`
	BlockedUntil *time.Time `json:"blocked_until,omitempty"`

	// SemanticShadow is populated only on the single-session detail path.
	// Fifty entries per session would bloat every list response, and
	// calibration review happens one session at a time.
	SemanticShadow []session.SemanticShadow `json:"semantic_shadow,omitempty"`
	// CorrelationShadow is populated only on the single-session detail
	// path, for the same reason as SemanticShadow: shadow-mode correlation
	// matches, calibration data that is never a violation.
	CorrelationShadow []session.CorrelationShadow `json:"correlation_shadow,omitempty"`
	// SemanticShadowDropped and CorrelationShadowDropped count the entries each
	// shadow list discarded at its cap. Detail path only, with the lists.
	SemanticShadowDropped    int `json:"semantic_shadow_dropped,omitempty"`
	CorrelationShadowDropped int `json:"correlation_shadow_dropped,omitempty"`

	// SemanticDecisions is the policy engine's per-decision record list
	// (detail path only, like SemanticShadow): what explains each semantic
	// violation and enforcement action on this session.
	SemanticDecisions []policy.SemanticDecision `json:"semantic_decisions,omitempty"`

	// SystemPromptChanges counts how many times the session's primary system
	// prompt changed to one it had not scanned before.
	SystemPromptChanges int `json:"system_prompt_changes,omitempty"`
}

// buildSessionInfo creates a SessionInfo from a snapshot, enriching with policy data.
func (h *Handler) buildSessionInfo(snap *session.Session, sess *session.Session) SessionInfo {
	info := SessionInfo{
		ID:             snap.ID,
		State:          snap.State.String(),
		StartTime:      snap.StartTime,
		LastActivity:   snap.LastActivity,
		Duration:       sess.Duration().String(),
		IdleTime:       sess.IdleTime().String(),
		RequestCount:   snap.RequestCount,
		BytesIn:        snap.BytesIn,
		BytesOut:       snap.BytesOut,
		Backend:        snap.Backend,
		BackendsUsed:   snap.BackendsUsed,
		ClientAddr:     snap.ClientAddr,
		Metadata:       snap.Metadata,
		ToolCalls:      snap.ToolCalls,
		ToolCallCounts: snap.ToolCallCounts,
		TokensIn:       snap.TokensIn,
		TokensOut:      snap.TokensOut,
		TokensCached:   snap.TokensCached,
		CacheByBackend: snap.CacheByBackend,
		FailedBackends: snap.FailedBackends,
		PinnedBackend:  snap.PinnedBackend,

		LastTermsFinding: snap.LastTermsFinding,

		Agreement:          snap.Agreement,
		FailoverEvents:     snap.FailoverEvents,
		TranslationDropped: snap.TranslationDropped,
		Terminated:         snap.Terminated,
		MessageCount:       len(snap.Messages),
	}
	if snap.EndTime != nil {
		info.EndTime = snap.EndTime
	}
	if mode, until := h.manager.KillBlockStatus(sess); mode != "" {
		info.KillBlock, info.BlockedUntil = string(mode), until
	}

	// Enrich with policy engine data. Only two fields are needed, so read
	// them directly rather than deep-copying the flagged session per row.
	if h.policyEngine != nil {
		if score, action, ok := h.policyEngine.GetFlaggedSessionRisk(snap.ID); ok {
			info.RiskScore = score
			info.CurrentAction = action
		}
	}

	info.SystemPromptChanges = snap.SystemPromptChanges
	return info
}

// TurnEntry represents a single event in the session timeline.
type TurnEntry struct {
	Timestamp time.Time      `json:"timestamp"`
	Type      string         `json:"type"` // "message", "tool_call", "violation"
	Role      string         `json:"role,omitempty"`
	Content   string         `json:"content,omitempty"`
	ToolName  string         `json:"tool_name,omitempty"`
	ToolType  string         `json:"tool_type,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Result    string         `json:"result,omitempty"`
	RuleName  string         `json:"rule_name,omitempty"`
	Severity  string         `json:"severity,omitempty"`
	Action    string         `json:"action,omitempty"`
	Backend   string         `json:"backend,omitempty"`
	// Violation turns only: the occurrence's identity, so the dashboard can
	// join a turn to the per-decision records and correlation evidence it
	// fetches from the flagged and session detail endpoints.
	EventID       string           `json:"event_id,omitempty"`
	EventCategory string           `json:"event_category,omitempty"`
	SourceRole    string           `json:"source_role,omitempty"`
	EvidenceOnly  bool             `json:"evidence_only,omitempty"`
	Correlation   *TurnCorrelation `json:"correlation,omitempty"`
}

// TurnCorrelation summarizes a correlation match on a violation turn: the
// full evidence is on GET /control/flagged/{id} and the history record.
type TurnCorrelation struct {
	MatchID    string `json:"match_id"`
	EventCount int    `json:"event_count"`
}

// TurnsResponse is the response for GET /control/sessions/{id}/turns.
type TurnsResponse struct {
	SessionID  string      `json:"session_id"`
	Turns      []TurnEntry `json:"turns"`
	Total      int         `json:"total"`
	Truncated  bool        `json:"truncated"`
	OmittedMid int         `json:"omitted_mid,omitempty"` // Number of turns omitted in the middle
}

// getSessionTurns handles GET /control/sessions/{id}/turns
func (h *Handler) getSessionTurns(w http.ResponseWriter, r *http.Request, id string) {
	sess, ok := h.manager.Get(id)
	if !ok {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	snap := sess.Snapshot()
	full := r.URL.Query().Get("full") == "true"

	// Build turns from the display transcript (redacted here, like captured
	// content) and any recorded failover history.
	turns := make([]TurnEntry, 0, len(snap.Transcript)+len(snap.Messages)+len(snap.ToolCallHistory))
	for _, msgs := range [][]session.Message{snap.Transcript, snap.Messages} {
		for _, msg := range msgs {
			content := msg.Content
			if h.redactor != nil {
				content = h.redactor.Redact(content)
			}
			turns = append(turns, TurnEntry{
				Timestamp: msg.Timestamp,
				Type:      "message",
				Role:      msg.Role,
				Content:   content,
				Backend:   msg.Backend,
			})
		}
	}

	// Add tool calls. Their arguments and results are content the model or a
	// tool produced, so they are redacted here like the messages above.
	for _, tc := range snap.ToolCallHistory {
		turns = append(turns, TurnEntry{
			Timestamp: tc.Timestamp,
			Type:      "tool_call",
			ToolName:  tc.ToolName,
			ToolType:  tc.ToolType,
			Arguments: h.redactArguments(tc.Arguments),
			Result:    h.redactText(tc.Result),
		})
	}

	// Add policy violations
	if h.policyEngine != nil {
		if flagged := h.policyEngine.GetFlaggedSession(id); flagged != nil {
			for _, v := range flagged.Violations {
				turn := TurnEntry{
					Timestamp: v.Timestamp, Type: "violation", RuleName: v.RuleName, Content: v.Description,
					Severity: string(v.Severity), Action: v.Action,
					EventID: v.EventID, EventCategory: v.EventCategory, SourceRole: v.SourceRole, EvidenceOnly: v.EvidenceOnly,
				}
				if v.Correlation != nil {
					turn.Correlation = &TurnCorrelation{MatchID: v.Correlation.MatchID, EventCount: len(v.Correlation.EventIDs)}
				}
				turns = append(turns, turn)
			}
		}
	}

	// Sort by timestamp
	sortTurns(turns)

	total := len(turns)
	resp := TurnsResponse{
		SessionID: id,
		Total:     total,
	}

	// Truncate if 100+ turns and not requesting full
	if !full && total > 100 {
		first := turns[:3]
		last := turns[total-3:]
		resp.Turns = make([]TurnEntry, 0, 6)
		resp.Turns = append(resp.Turns, first...)
		resp.Turns = append(resp.Turns, last...)
		resp.Truncated = true
		resp.OmittedMid = total - 6
	} else {
		resp.Turns = turns
	}

	writeJSON(w, http.StatusOK, resp)
}

// redactText applies the handler's redactor to served text, if there is one.
func (h *Handler) redactText(text string) string {
	if h.redactor == nil || text == "" {
		return text
	}
	return h.redactor.RedactBody(text)
}

// redactArguments returns a tool call's arguments with every string value
// redacted. The recorded arguments are not changed. If they cannot be
// rebuilt after redaction they are withheld rather than served raw.
func (h *Handler) redactArguments(args map[string]any) map[string]any {
	if h.redactor == nil || len(args) == 0 {
		return args
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return map[string]any{"redaction_error": "arguments withheld"}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(h.redactor.RedactBody(string(raw))), &out); err != nil {
		return map[string]any{"redaction_error": "arguments withheld"}
	}
	return out
}

// sortTurns sorts turn entries by timestamp (ascending).
func sortTurns(turns []TurnEntry) {
	sort.Slice(turns, func(i, j int) bool {
		return turns[i].Timestamp.Before(turns[j].Timestamp)
	})
}

// getSessionBehavior handles GET /control/sessions/{id}/behavior
// Returns the 7 behavioral fingerprint features computed from live session data.
func (h *Handler) getSessionBehavior(w http.ResponseWriter, id string) {
	sess, ok := h.manager.Get(id)
	if !ok {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	snap := sess.Snapshot()
	fv := fingerprint.Extract(&snap)

	features := make([]map[string]interface{}, fingerprint.NumFeatures)
	for i := 0; i < fingerprint.NumFeatures; i++ {
		features[i] = map[string]interface{}{
			"name":  fingerprint.FeatureNames[i],
			"value": fv[i],
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"session_id": id,
		"class":      fingerprint.SessionClass(&snap),
		"features":   features,
	})
}

// handleFingerprintBaselines handles GET /control/fingerprint/baselines
// Returns warm-up status for each fingerprint baseline class.
func (h *Handler) handleFingerprintBaselines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.fingerprinter == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "fingerprinting disabled",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"shadow":    h.fingerprinter.IsShadow(),
		"baselines": h.fingerprinter.BaselineInfos(),
	})
}

// panelMemberOut is the JSON shape for one panel member in the
// GET /control/panel response.
type panelMemberOut struct {
	Name    string  `json:"name"`
	Version string  `json:"version"`
	Shadow  bool    `json:"shadow"`
	Weight  float64 `json:"weight"`

	// Rolling stats since boot (content-free). Zeros are emitted, not omitted.
	SessionsScored int     `json:"sessions_scored"`
	MeanAnomaly    float64 `json:"mean_anomaly"`
	P95Anomaly     float64 `json:"p95_anomaly"`
	VetoCount      int     `json:"veto_count"`
}

// handleDecision handles GET /control/decision
func (h *Handler) handleDecision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.decisionProvider == nil {
		// Not wired means the feature is off. Report that, rather than 404:
		// a dashboard needs to distinguish "disabled" from "missing route".
		// The configured mode is unknown here; main always wires a provider
		// that reports it.
		writeJSON(w, http.StatusOK, DecisionStatus{
			Capability:    "disabled",
			EffectiveMode: "disabled",
			CoverageGaps:  map[string]int64{},
		})
		return
	}
	writeJSON(w, http.StatusOK, h.decisionProvider.DecisionStatus())
}

// handlePanel handles GET /control/panel
// Returns the read-only roster of seated behavioral panel members.
func (h *Handler) handlePanel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.panelProvider == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"members": []panelMemberOut{}})
		return
	}

	members := h.panelProvider.Members()
	out := make([]panelMemberOut, 0, len(members))
	for _, m := range members {
		out = append(out, panelMemberOut{
			Name: m.Name, Version: m.Version, Shadow: m.Shadow, Weight: m.Weight,
			SessionsScored: m.Stats.SessionsScored,
			MeanAnomaly:    m.Stats.MeanAnomaly,
			P95Anomaly:     m.Stats.P95Anomaly,
			VetoCount:      m.Stats.VetoCount,
		})
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"members": out})
}

// getSessionRiskCurve handles GET /control/sessions/{id}/risk-curve
func (h *Handler) getSessionRiskCurve(w http.ResponseWriter, id string) {
	if h.policyEngine == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"points": []struct{}{}})
		return
	}

	points := h.policyEngine.ComputeRiskCurve(id)
	if points == nil {
		points = []policy.RiskScorePoint{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"session_id": id,
		"points":     points,
	})
}

// handleHistory handles GET /control/history
func (h *Handler) handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "History storage not enabled", http.StatusServiceUnavailable)
		return
	}

	query := r.URL.Query()

	opts := storage.ListSessionsOptions{
		Limit:   50,
		State:   query.Get("state"),
		Backend: query.Get("backend"),
		// flagged=true keeps only sessions that recorded a violation.
		Flagged: query.Get("flagged") == "true",
	}

	if limitStr := query.Get("limit"); limitStr != "" {
		if limit, err := strconv.Atoi(limitStr); err == nil && limit > 0 {
			opts.Limit = limit
		}
	}

	if offsetStr := query.Get("offset"); offsetStr != "" {
		if offset, err := strconv.Atoi(offsetStr); err == nil && offset >= 0 {
			opts.Offset = offset
		}
	}

	if sinceStr := query.Get("since"); sinceStr != "" {
		if since, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			opts.Since = &since
		}
	}

	if untilStr := query.Get("until"); untilStr != "" {
		if until, err := time.Parse(time.RFC3339, untilStr); err == nil {
			opts.Until = &until
		}
	}

	sessions, err := h.historyStore.ListSessions(opts)
	if err != nil {
		slog.Error("failed to list history", "error", err)
		http.Error(w, "Failed to retrieve history", http.StatusInternalServerError)
		return
	}

	// The flagged listing is polled by the Flagged page and needs only the
	// violations: captured bodies stay behind /control/history/{id}.
	if opts.Flagged {
		for i := range sessions {
			sessions[i].CapturedContent = nil
		}
	}

	totalCount, err := h.historyStore.CountSessions(opts)
	if err != nil {
		slog.Error("failed to count history", "error", err)
		totalCount = len(sessions)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sessions":    sessions,
		"count":       len(sessions),
		"total_count": totalCount,
		"offset":      opts.Offset,
		"limit":       opts.Limit,
	})
}

// handleHistoryStats handles GET /control/history/stats
func (h *Handler) handleHistoryStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "History storage not enabled", http.StatusServiceUnavailable)
		return
	}

	query := r.URL.Query()
	var since *time.Time

	if sinceStr := query.Get("since"); sinceStr != "" {
		if s, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = &s
		}
	}

	stats, err := h.historyStore.GetStats(since)
	if err != nil {
		slog.Error("failed to get history stats", "error", err)
		http.Error(w, "Failed to retrieve stats", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, stats)
}

// handleTimeSeries handles GET /control/history/timeseries
func (h *Handler) handleTimeSeries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "History storage not enabled", http.StatusServiceUnavailable)
		return
	}

	query := r.URL.Query()

	// Default to last 24 hours
	since := time.Now().Add(-24 * time.Hour)
	if sinceStr := query.Get("since"); sinceStr != "" {
		if s, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = s
		}
	}

	interval := query.Get("interval")
	if interval == "" {
		interval = "hour"
	}

	points, err := h.historyStore.GetTimeSeries(since, interval)
	if err != nil {
		slog.Error("failed to get time series", "error", err)
		http.Error(w, "Failed to retrieve time series", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"interval": interval,
		"since":    since,
		"points":   points,
	})
}

// handleHistorySession handles GET /control/history/{id}
func (h *Handler) handleHistorySession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "History storage not enabled", http.StatusServiceUnavailable)
		return
	}

	sessionID := r.PathValue("id")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	record, err := h.historyStore.GetSessionCtx(r.Context(), sessionID)
	if err != nil {
		slog.Error("failed to get session from history", "session_id", sessionID, "error", err)
		http.Error(w, "Failed to retrieve session", http.StatusInternalServerError)
		return
	}

	if record == nil {
		http.Error(w, "Session not found in history", http.StatusNotFound)
		return
	}

	writeJSON(w, http.StatusOK, record)
}

// handleHistoryIntegrity handles GET /control/history/{id}/integrity
func (h *Handler) handleHistoryIntegrity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "History storage not enabled", http.StatusServiceUnavailable)
		return
	}

	sessionID := r.PathValue("id")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	integrity, err := h.historyStore.GetSDRIntegrity(r.Context(), sessionID)
	if err != nil {
		slog.Error("failed to get SDR integrity metadata", "session_id", sessionID, "error", err)
		http.Error(w, "Failed to retrieve SDR integrity metadata", http.StatusInternalServerError)
		return
	}
	if integrity == nil {
		http.Error(w, "SDR integrity metadata not found", http.StatusNotFound)
		return
	}

	writeJSON(w, http.StatusOK, integrity)
}

// handlePolicy handles GET /control/policy — returns policy config including rules
func (h *Handler) handlePolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.policyEngine == nil {
		http.Error(w, "Policy engine not enabled", http.StatusServiceUnavailable)
		return
	}

	cfg := h.policyEngine.GetConfig()
	writeJSON(w, http.StatusOK, cfg)
}

// handleFlagged handles GET /control/flagged
//
// It lists the policy engine's flagged sessions: live sessions, plus ended
// sessions retained because their ladder action was block or terminate
// (policy.Engine.ReleaseFlaggedSession, bounded by
// policy.MaxRetainedFlaggedSessions). Other ended sessions are released at
// session end; their history is in SQLite when storage is enabled.
// redactFlagged scrubs the content a flagged session holds before it is
// served: captured bodies, and each violation's match and source text. It
// mirrors what is applied when the record is stored, so the live view and the
// history view agree. fs must be a copy the caller owns; the engine's
// GetFlagged* accessors return deep copies.
func (h *Handler) redactFlagged(fs *policy.FlaggedSession) {
	if h.redactor == nil || fs == nil {
		return
	}
	for i := range fs.CapturedContent {
		fs.CapturedContent[i].RequestBody = h.redactor.RedactBody(fs.CapturedContent[i].RequestBody)
		fs.CapturedContent[i].ResponseBody = h.redactor.RedactBody(fs.CapturedContent[i].ResponseBody)
	}
	for i := range fs.Violations {
		fs.Violations[i].MatchedText = h.redactor.Redact(fs.Violations[i].MatchedText)
		fs.Violations[i].SourceContent = h.redactor.Redact(fs.Violations[i].SourceContent)
	}
}

func (h *Handler) handleFlagged(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.policyEngine == nil {
		http.Error(w, "Policy engine not enabled", http.StatusServiceUnavailable)
		return
	}

	query := r.URL.Query()
	minSeverity := query.Get("severity")

	var flagged []*policy.FlaggedSession
	if minSeverity != "" {
		flagged = h.policyEngine.GetFlaggedSessionsBySeverity(policy.Severity(minSeverity))
	} else {
		flagged = h.policyEngine.GetFlaggedSessions()
	}

	// The list stays small: per-decision records are served by
	// /control/flagged/{id} and the session detail path only. The dropped
	// count is kept (it is one small number). Each entry is a deep copy, so
	// this changes nothing in the engine.
	for _, fs := range flagged {
		fs.SemanticDecisions = nil
		h.redactFlagged(fs)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"flagged": flagged,
		"count":   len(flagged),
	})
}

// handleFlaggedStats handles GET /control/flagged/stats
func (h *Handler) handleFlaggedStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.policyEngine == nil {
		http.Error(w, "Policy engine not enabled", http.StatusServiceUnavailable)
		return
	}

	stats := h.policyEngine.Stats()
	writeJSON(w, http.StatusOK, stats)
}

// handleFlaggedSession handles GET /control/flagged/{id}
func (h *Handler) handleFlaggedSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.policyEngine == nil {
		http.Error(w, "Policy engine not enabled", http.StatusServiceUnavailable)
		return
	}

	sessionID := r.PathValue("id")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	flagged := h.policyEngine.GetFlaggedSession(sessionID)
	if flagged == nil {
		http.Error(w, "Session not flagged or not found", http.StatusNotFound)
		return
	}

	h.redactFlagged(flagged)
	writeJSON(w, http.StatusOK, flagged)
}

// handleVoiceSessions handles GET /control/voice - list all voice sessions
func (h *Handler) handleVoiceSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.wsHandler == nil {
		http.Error(w, "WebSocket handler not enabled", http.StatusServiceUnavailable)
		return
	}

	// Collect all voice sessions across all WebSocket connections
	parents := h.wsHandler.VoiceParentIDs()
	allSessions := make([]websocket.VoiceSessionInfo, 0)
	stats := make(map[string]int)

	for _, sessionID := range parents {
		sessions := h.wsHandler.ListVoiceSessions(sessionID)
		allSessions = append(allSessions, sessions...)

		for _, vs := range sessions {
			stats[vs.State]++
		}
	}
	// Preserve the API's live/completed totals across all connections.
	if len(parents) > 0 {
		stats["completed"] = stats[websocket.VoiceSessionTerminated.String()]
		stats["active"] = len(allSessions) - stats["completed"]
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"voice_sessions":     allSessions,
		"total":              len(allSessions),
		"websocket_sessions": len(parents),
		"stats":              stats,
	})
}

// handleVoiceSession handles requests to /control/voice/{sessionID}
// Path patterns:
//
//	GET /control/voice/{sessionID} - List voice sessions for a WebSocket session
//	GET /control/voice/{sessionID}/{voiceID} - Get a specific voice session
//	POST /control/voice/{sessionID}/{voiceID}/bye - End a voice session
//	POST /control/voice/{sessionID}/{voiceID}/hold - Put on hold
//	POST /control/voice/{sessionID}/{voiceID}/resume - Resume from hold
func (h *Handler) handleVoiceSession(w http.ResponseWriter, r *http.Request) {
	if h.wsHandler == nil {
		http.Error(w, "WebSocket handler not enabled", http.StatusServiceUnavailable)
		return
	}

	sessionID := r.PathValue("sessionID")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	// rest captures "voiceID/action" from the {rest...} wildcard
	rest := r.PathValue("rest")
	parts := strings.SplitN(rest, "/", 2)
	voiceID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch r.Method {
	case http.MethodGet:
		if voiceID == "" {
			// List voice sessions for this WebSocket session
			h.listVoiceSessions(w, sessionID)
		} else {
			h.getVoiceSession(w, sessionID, voiceID)
		}
	case http.MethodPost:
		if voiceID == "" {
			http.Error(w, "Voice session ID required", http.StatusBadRequest)
			return
		}
		switch action {
		case "bye":
			h.endVoiceSession(w, r, sessionID, voiceID)
		case "hold":
			h.holdVoiceSession(w, sessionID, voiceID)
		case "resume":
			h.resumeVoiceSession(w, sessionID, voiceID)
		default:
			http.Error(w, "Unknown action. Use: bye, hold, or resume", http.StatusBadRequest)
		}
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// Count calls from the same snapshot returned by the API.
func voiceStats(sessions []websocket.VoiceSessionInfo) websocket.VoiceSessionStats {
	var stats websocket.VoiceSessionStats
	for _, vs := range sessions {
		if vs.State == websocket.VoiceSessionTerminated.String() {
			stats.CompletedSessions++
		} else {
			stats.ActiveSessions++
		}
		stats.TotalAudioBytesIn += vs.AudioBytesIn
		stats.TotalAudioBytesOut += vs.AudioBytesOut
		stats.TotalAudioDurationMs += vs.AudioDurationMs
		stats.TotalTurns += vs.TurnCount
	}
	return stats
}

// listVoiceSessions handles GET /control/voice/{sessionID}
func (h *Handler) listVoiceSessions(w http.ResponseWriter, sessionID string) {
	sessions := h.wsHandler.ListVoiceSessions(sessionID)
	if sessions == nil {
		http.Error(w, "WebSocket session not found or has no voice sessions", http.StatusNotFound)
		return
	}

	stats := voiceStats(sessions)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"session_id":     sessionID,
		"voice_sessions": sessions,
		"total":          len(sessions),
		"stats":          stats,
	})
}

// getVoiceSession handles GET /control/voice/{sessionID}/{voiceID}
func (h *Handler) getVoiceSession(w http.ResponseWriter, sessionID, voiceID string) {
	vs := h.wsHandler.GetVoiceSession(sessionID, voiceID)
	if vs == nil {
		http.Error(w, "Voice session not found", http.StatusNotFound)
		return
	}

	snap := vs.Snapshot()
	info := websocket.VoiceSessionInfo{
		ID:              snap.ID,
		ParentSessionID: snap.ParentSessionID,
		State:           snap.State.String(),
		AudioFramesIn:   snap.AudioFramesIn,
		AudioFramesOut:  snap.AudioFramesOut,
		AudioBytesIn:    snap.AudioBytesIn,
		AudioBytesOut:   snap.AudioBytesOut,
		AudioDurationMs: snap.AudioDurationMs,
		TurnCount:       snap.TurnCount,
		Model:           snap.Model,
		Voice:           snap.Voice,
		Language:        snap.Language,
		Metadata:        snap.Metadata,
	}

	writeJSON(w, http.StatusOK, info)
}

// endVoiceSession handles POST /control/voice/{sessionID}/{voiceID}/bye
func (h *Handler) endVoiceSession(w http.ResponseWriter, r *http.Request, sessionID, voiceID string) {
	reason := r.URL.Query().Get("reason")
	if reason == "" {
		reason = "api_request"
	}

	slog.Info("voice session end request", "session_id", sessionID, "voice_id", voiceID, "reason", reason)

	if h.wsHandler.EndVoiceSession(sessionID, voiceID, reason) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "ended",
			"session_id": sessionID,
			"voice_id":   voiceID,
			"reason":     reason,
		})
	} else {
		http.Error(w, "Voice session not found or already ended", http.StatusNotFound)
	}
}

// holdVoiceSession handles POST /control/voice/{sessionID}/{voiceID}/hold
func (h *Handler) holdVoiceSession(w http.ResponseWriter, sessionID, voiceID string) {
	slog.Info("voice session hold request", "session_id", sessionID, "voice_id", voiceID)

	if h.wsHandler.HoldVoiceSession(sessionID, voiceID) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "held",
			"session_id": sessionID,
			"voice_id":   voiceID,
		})
	} else {
		http.Error(w, "Voice session not found or not in active state", http.StatusNotFound)
	}
}

// resumeVoiceSession handles POST /control/voice/{sessionID}/{voiceID}/resume
func (h *Handler) resumeVoiceSession(w http.ResponseWriter, sessionID, voiceID string) {
	slog.Info("voice session resume request", "session_id", sessionID, "voice_id", voiceID)

	if h.wsHandler.ResumeVoiceSession(sessionID, voiceID) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "resumed",
			"session_id": sessionID,
			"voice_id":   voiceID,
		})
	} else {
		http.Error(w, "Voice session not found or not in held state", http.StatusNotFound)
	}
}

// handleVoiceHistory handles GET /control/voice-history
func (h *Handler) handleVoiceHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"count":          0,
			"voice_sessions": nil,
			"error":          "storage not enabled",
		})
		return
	}

	// Parse query parameters
	opts := storage.ListVoiceSessionsOptions{
		Limit:  100,
		Offset: 0,
	}

	if limit := r.URL.Query().Get("limit"); limit != "" {
		if l, err := strconv.Atoi(limit); err == nil && l > 0 {
			opts.Limit = l
		}
	}
	if offset := r.URL.Query().Get("offset"); offset != "" {
		if o, err := strconv.Atoi(offset); err == nil && o >= 0 {
			opts.Offset = o
		}
	}
	if state := r.URL.Query().Get("state"); state != "" {
		opts.State = state
	}
	if parentID := r.URL.Query().Get("parent_session_id"); parentID != "" {
		opts.ParentSessionID = parentID
	}
	if since := r.URL.Query().Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			opts.Since = &t
		}
	}

	sessions, err := h.historyStore.ListVoiceSessions(opts)
	if err != nil {
		slog.Error("failed to list voice session history", "error", err)
		http.Error(w, "Failed to retrieve voice session history", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"count":          len(sessions),
		"voice_sessions": sessions,
	})
}

// handleVoiceHistoryStats handles GET /control/voice-history/stats
func (h *Handler) handleVoiceHistoryStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"error": "storage not enabled",
		})
		return
	}

	var since *time.Time
	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		if t, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = &t
		}
	}

	stats, err := h.historyStore.GetVoiceStats(since)
	if err != nil {
		slog.Error("failed to get voice stats", "error", err)
		http.Error(w, "Failed to retrieve voice stats", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, stats)
}

// handleVoiceHistorySession handles GET /control/voice-history/{voiceID}
func (h *Handler) handleVoiceHistorySession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "Storage not enabled", http.StatusServiceUnavailable)
		return
	}

	voiceID := r.PathValue("id")
	if voiceID == "" {
		http.Error(w, "Voice session ID required", http.StatusBadRequest)
		return
	}

	session, err := h.historyStore.GetVoiceSession(voiceID)
	if err != nil {
		slog.Error("failed to get voice session", "voice_id", voiceID, "error", err)
		http.Error(w, "Failed to retrieve voice session", http.StatusInternalServerError)
		return
	}

	if session == nil {
		http.Error(w, "Voice session not found", http.StatusNotFound)
		return
	}

	writeJSON(w, http.StatusOK, session)
}

// handleTTSRequests handles GET /control/tts
func (h *Handler) handleTTSRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"count":        0,
			"tts_requests": nil,
			"error":        "storage not enabled",
		})
		return
	}

	// Parse query parameters
	opts := storage.ListTTSRequestsOptions{
		Limit:  100,
		Offset: 0,
	}

	if limit := r.URL.Query().Get("limit"); limit != "" {
		if l, err := strconv.Atoi(limit); err == nil && l > 0 {
			opts.Limit = l
		}
	}
	if offset := r.URL.Query().Get("offset"); offset != "" {
		if o, err := strconv.Atoi(offset); err == nil && o >= 0 {
			opts.Offset = o
		}
	}
	if sessionID := r.URL.Query().Get("session_id"); sessionID != "" {
		opts.SessionID = sessionID
	}
	if provider := r.URL.Query().Get("provider"); provider != "" {
		opts.Provider = provider
	}
	if since := r.URL.Query().Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			opts.Since = &t
		}
	}

	requests, err := h.historyStore.ListTTSRequests(opts)
	if err != nil {
		slog.Error("failed to list TTS requests", "error", err)
		http.Error(w, "Failed to retrieve TTS requests", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"count":        len(requests),
		"tts_requests": requests,
	})
}

// handleTTSStats handles GET /control/tts/stats
func (h *Handler) handleTTSStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"error": "storage not enabled",
		})
		return
	}

	var since *time.Time
	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		if t, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = &t
		}
	}

	stats, err := h.historyStore.GetTTSStats(since)
	if err != nil {
		slog.Error("failed to get TTS stats", "error", err)
		http.Error(w, "Failed to retrieve TTS stats", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, stats)
}

// handleEvents handles GET /control/events
func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"count":  0,
			"events": nil,
			"error":  "storage not enabled",
		})
		return
	}

	// Parse query parameters
	opts := storage.ListEventsOptions{
		Limit:  100,
		Offset: 0,
	}

	if limit := r.URL.Query().Get("limit"); limit != "" {
		if l, err := strconv.Atoi(limit); err == nil && l > 0 {
			opts.Limit = l
		}
	}
	if offset := r.URL.Query().Get("offset"); offset != "" {
		if o, err := strconv.Atoi(offset); err == nil && o >= 0 {
			opts.Offset = o
		}
	}
	if sessionID := r.URL.Query().Get("session_id"); sessionID != "" {
		opts.SessionID = sessionID
	}
	if eventType := r.URL.Query().Get("type"); eventType != "" {
		opts.Type = storage.EventType(eventType)
	}
	if severity := r.URL.Query().Get("severity"); severity != "" {
		opts.Severity = severity
	}
	if since := r.URL.Query().Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			opts.Since = &t
		}
	}
	if until := r.URL.Query().Get("until"); until != "" {
		if t, err := time.Parse(time.RFC3339, until); err == nil {
			opts.Until = &t
		}
	}

	events, err := h.historyStore.ListEvents(opts)
	if err != nil {
		slog.Error("failed to list events", "error", err)
		http.Error(w, "Failed to retrieve events", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"count":  len(events),
		"events": events,
	})
}

// handleEventStats handles GET /control/events/stats
func (h *Handler) handleEventStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"error": "storage not enabled",
		})
		return
	}

	var since *time.Time
	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		if t, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = &t
		}
	}

	stats, err := h.historyStore.GetEventStats(since)
	if err != nil {
		slog.Error("failed to get event stats", "error", err)
		http.Error(w, "Failed to retrieve event stats", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, stats)
}

// handleSessionEvents handles GET /control/events/{sessionID}
func (h *Handler) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "Storage not enabled", http.StatusServiceUnavailable)
		return
	}

	sessionID := r.PathValue("id")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	events, err := h.historyStore.GetSessionEvents(sessionID)
	if err != nil {
		slog.Error("failed to get session events", "session_id", sessionID, "error", err)
		http.Error(w, "Failed to retrieve session events", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"session_id": sessionID,
		"count":      len(events),
		"events":     events,
	})
}

// handleEventProof handles GET /control/events/{sessionID}/{eventID}/proof
func (h *Handler) handleEventProof(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "Storage not enabled", http.StatusServiceUnavailable)
		return
	}

	sessionID := r.PathValue("sessionID")
	if sessionID == "" {
		http.Error(w, "Session ID required", http.StatusBadRequest)
		return
	}

	eventIDStr := r.PathValue("eventID")
	eventID, err := strconv.ParseInt(eventIDStr, 10, 64)
	if err != nil || eventID <= 0 {
		http.Error(w, "Valid event ID required", http.StatusBadRequest)
		return
	}

	proof, err := h.historyStore.GetSDRProof(r.Context(), sessionID, eventID)
	if err != nil {
		slog.Error("failed to get SDR event proof", "session_id", sessionID, "event_id", eventID, "error", err)
		http.Error(w, "Failed to retrieve SDR event proof", http.StatusInternalServerError)
		return
	}
	if proof == nil {
		http.Error(w, "SDR event proof not found", http.StatusNotFound)
		return
	}

	writeJSON(w, http.StatusOK, proof)
}

// =============================================================================
// Settings Handlers (Layered Configuration)
// =============================================================================

// handleSettings manages settings (GET=merged, PUT=save, DELETE=reset)
func (h *Handler) handleSettings(w http.ResponseWriter, r *http.Request) {
	if h.settingsStore == nil {
		http.Error(w, "Settings not configured", http.StatusServiceUnavailable)
		return
	}

	switch r.Method {
	case http.MethodGet:
		settings := h.settingsStore.GetMerged()
		writeJSON(w, http.StatusOK, settings)

	case http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB limit
		if err != nil {
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		defer func() { _ = r.Body.Close() }()

		var settings config.Settings
		if err := json.Unmarshal(body, &settings); err != nil {
			http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}

		h.saveSettings(w, r, settings, "settings saved and applied", "Settings applied instantly (no restart required)")

	case http.MethodDelete:
		h.settingsMu.Lock()
		defer h.settingsMu.Unlock()
		prevDecision := h.settingsStore.GetMerged().Decision
		if err := h.settingsStore.ResetToDefault(); err != nil {
			slog.Error("failed to reset settings", "error", err)
			http.Error(w, "Failed to reset settings", http.StatusInternalServerError)
			return
		}

		h.reloadPolicyEngine()
		h.logDecisionChanges(r, config.DecisionSettingsChanges(prevDecision, h.settingsStore.GetMerged().Decision))
		slog.Info("settings reset to defaults")
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":  "reset",
			"message": "Settings reset to defaults (no restart required)",
		})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// saveSettings validates a settings PUT, saves it and applies it; both PUT
// routes use it. A custom rule new in this save may not take a name
// reserved for semantic detection or temporal correlation (one already
// saved is kept, with a WARN).
// A change to decision.* is checked first against config rules
// (restart-only keys, plan D11; enforce under policy.mode audit, D8), then
// the ?confirm=enforce confirmation (D7), then the configurer's runtime
// checks. Any problem refuses the whole save with 400 and saves nothing.
// On success every changed decision key is logged once (D10). Decision keys
// equal to their elida.yaml value are not stored (DecisionOverridesOnly).
func (h *Handler) saveSettings(w http.ResponseWriter, r *http.Request, settings config.Settings, logMessage, okMessage string) {
	h.settingsMu.Lock()
	defer h.settingsMu.Unlock()

	prev := h.settingsStore.GetMerged()
	next := h.settingsStore.PreviewMerged(settings)
	nextMode := "enforce"
	if next.Policy.Mode != nil {
		nextMode = *next.Policy.Mode
	}

	var problems []string
	if nextMode != "enforce" && nextMode != "audit" && (prev.Policy.Mode == nil || *prev.Policy.Mode != nextMode) {
		// The policy mode also caps the semantic runner, which refuses
		// anything else; refuse it here rather than half-apply the save.
		problems = append(problems, "policy.mode: "+strconv.Quote(nextMode)+" must be enforce or audit")
	}
	// A reserved name new in this save is refused. One already saved (by an
	// earlier release, or by hand) is kept as written, with a WARN: the
	// reload path skips it, and refusing it would block every unrelated
	// save, emergency toggles included, until it is renamed.
	saved := make(map[string]bool, len(prev.Policy.CustomRules))
	for _, cr := range prev.Policy.CustomRules {
		saved[cr.Name] = true
	}
	var keptReserved []string
	for _, cr := range next.Policy.CustomRules {
		if !config.ReservedRuleName(cr.Name) {
			continue
		}
		if saved[cr.Name] {
			keptReserved = append(keptReserved, cr.Name)
			continue
		}
		problems = append(problems, "policy.custom_rules: the rule name "+strconv.Quote(cr.Name)+" is reserved for semantic detection or temporal correlation; choose another name")
	}
	for _, cr := range next.Policy.CustomRules {
		for _, tag := range cr.Frameworks {
			if _, err := framework.Parse(tag); err != nil {
				problems = append(problems, "policy.custom_rules: rule "+strconv.Quote(cr.Name)+": "+err.Error())
			}
		}
	}
	changes := config.DecisionSettingsChanges(prev.Decision, next.Decision)
	if len(changes) > 0 {
		problems = append(problems, config.ValidateDecisionEdit(prev.Decision, next.Decision, h.settingsStore.GetDefaults().Decision, nextMode)...)
		for _, c := range changes {
			if c.Key == "decision.mode" && c.New == config.DecisionModeEnforce && r.URL.Query().Get("confirm") != "enforce" {
				problems = append(problems, "decision.mode: changing to enforce lets semantic findings drive the risk ladder; resend with ?confirm=enforce to confirm")
			}
		}
		// Runtime checks only for an edit that passed the config rules:
		// their messages would otherwise repeat or contradict them.
		if len(problems) == 0 && h.decisionConfigurer != nil {
			problems = h.decisionConfigurer.ValidateDecisionSettings(next.Decision, nextMode)
		}
	}
	if len(problems) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "settings refused", "problems": problems})
		return
	}

	// settings.yaml keeps only real decision overrides: a key equal to its
	// elida.yaml value is dropped (the merged value is the same), so a
	// dashboard round trip cannot pin elida.yaml's values and override a
	// later elida.yaml edit at startup.
	settings.Decision = config.DecisionOverridesOnly(settings.Decision, h.settingsStore.GetDefaults().Decision)
	if err := h.settingsStore.SaveLocal(settings); err != nil {
		slog.Error("failed to save settings", "error", err)
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
		return
	}
	for _, name := range keptReserved {
		slog.Warn("saved custom rule uses a name reserved for semantic detection or temporal correlation; it is kept but skipped at runtime, rename it", "rule", name)
	}
	h.reloadPolicyEngine()
	h.logDecisionChanges(r, changes)
	slog.Info(logMessage)
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "saved", "message": okMessage})
}

// logDecisionChanges writes one audit line per changed decision key (plan
// D10): key, previous and new values (configuration only, never content),
// the caller's address, and whether the request passed API-key
// authentication (with auth enabled, a request reaches a handler only after
// passing it). No credential is ever logged.
func (h *Handler) logDecisionChanges(r *http.Request, changes []config.DecisionSettingChange) {
	for _, c := range changes {
		slog.Info("decision setting changed",
			"key", c.Key,
			"previous", c.Previous,
			"new", c.New,
			"remote_addr", r.RemoteAddr,
			"authenticated", h.authEnabled,
		)
	}
}

// handleSettingsDefaults returns ELIDA's built-in defaults (read-only)
func (h *Handler) handleSettingsDefaults(w http.ResponseWriter, r *http.Request) {
	if h.settingsStore == nil {
		http.Error(w, "Settings not configured", http.StatusServiceUnavailable)
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	defaults := h.settingsStore.GetDefaults()
	writeJSON(w, http.StatusOK, defaults)
}

// handleSettingsLocal manages user customizations
func (h *Handler) handleSettingsLocal(w http.ResponseWriter, r *http.Request) {
	if h.settingsStore == nil {
		http.Error(w, "Settings not configured", http.StatusServiceUnavailable)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Get local customizations only
		local := h.settingsStore.GetLocal()
		writeJSON(w, http.StatusOK, local)

	case http.MethodPut:
		// Save local customizations
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB limit
		if err != nil {
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		defer func() { _ = r.Body.Close() }()

		var settings config.Settings
		if err := json.Unmarshal(body, &settings); err != nil {
			http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}

		h.saveSettings(w, r, settings, "local settings saved and applied", "Settings saved and applied (no restart required)")

	case http.MethodDelete:
		// Reset to defaults (remove local customizations)
		h.settingsMu.Lock()
		defer h.settingsMu.Unlock()
		prevDecision := h.settingsStore.GetMerged().Decision
		if err := h.settingsStore.ResetToDefault(); err != nil {
			slog.Error("failed to reset settings", "error", err)
			http.Error(w, "Failed to reset settings", http.StatusInternalServerError)
			return
		}

		// Dynamically reload policy engine with default settings
		h.reloadPolicyEngine()
		h.logDecisionChanges(r, config.DecisionSettingsChanges(prevDecision, h.settingsStore.GetMerged().Decision))

		slog.Info("settings reset to defaults and applied")
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":  "reset",
			"message": "Settings reset to defaults and applied (no restart required)",
		})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleSettingsDiff shows which settings differ from defaults
func (h *Handler) handleSettingsDiff(w http.ResponseWriter, r *http.Request) {
	if h.settingsStore == nil {
		http.Error(w, "Settings not configured", http.StatusServiceUnavailable)
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	diff := h.settingsStore.GetDiff()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"modified_count": len(diff),
		"modifications":  diff,
	})
}

// handleInstructionFiles handles GET /control/instructions
func (h *Handler) handleInstructionFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"files": []interface{}{}, "total": 0})
		return
	}

	fileType := r.URL.Query().Get("file_type")
	scanStatus := r.URL.Query().Get("scan_status")

	files, err := h.historyStore.ListInstructionFiles(fileType, scanStatus)
	if err != nil {
		slog.Error("failed to list instruction files", "error", err)
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"files": files,
		"total": len(files),
	})
}

// handleInstructionFile handles GET /control/instructions/{hash}
func (h *Handler) handleInstructionFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	hash := r.PathValue("hash")
	if hash == "" {
		http.Error(w, "Missing hash", http.StatusBadRequest)
		return
	}

	if h.historyStore == nil {
		http.Error(w, "Storage not enabled", http.StatusServiceUnavailable)
		return
	}

	file, err := h.historyStore.GetInstructionFile(hash)
	if err != nil {
		slog.Error("failed to get instruction file", "error", err)
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if file == nil {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}

	writeJSON(w, http.StatusOK, file)
}

// Bounds for GET /control/instructions/paths.
const (
	defaultInstructionPaths = 500
	maxInstructionPaths     = 5000
)

type instructionPathVersion struct {
	Hash          string    `json:"hash"`
	PrevHash      string    `json:"prev_hash"`
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
	ChangeType    string    `json:"change_type"`
	Caused        bool      `json:"caused"`
	CauseTool     string    `json:"cause_tool"`
	DiffKnown     bool      `json:"diff_known"`
	LinesAdded    int       `json:"lines_added"`
	LinesRemoved  int       `json:"lines_removed"`
	AddedRuleHits []string  `json:"added_rule_hits"`
}

type instructionPathHistory struct {
	SourcePath string                   `json:"source_path"`
	Versions   []instructionPathVersion `json:"versions"`
}

// handleInstructionPaths handles GET /control/instructions/paths: the version
// history of each named instruction file. It carries hashes, counts, rule and
// tool names, timestamps and the path; never file text.
func (h *Handler) handleInstructionPaths(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.historyStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"paths": []interface{}{}, "total": 0})
		return
	}

	limit := defaultInstructionPaths
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			http.Error(w, "Invalid limit", http.StatusBadRequest)
			return
		}
		limit = min(n, maxInstructionPaths)
	}

	rows, err := h.historyStore.ListInstructionPathVersions(limit)
	if err != nil {
		slog.Error("failed to list instruction path versions", "error", err)
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}

	paths := []instructionPathHistory{}
	index := map[string]int{}
	for _, v := range rows {
		i, ok := index[v.SourcePath]
		if !ok {
			i = len(paths)
			index[v.SourcePath] = i
			paths = append(paths, instructionPathHistory{SourcePath: v.SourcePath, Versions: []instructionPathVersion{}})
		}
		hits := v.AddedRuleHits
		if hits == nil {
			hits = []string{}
		}
		paths[i].Versions = append(paths[i].Versions, instructionPathVersion{
			Hash: v.Hash, PrevHash: v.PrevHash, FirstSeen: v.FirstSeen, LastSeen: v.LastSeen,
			ChangeType: v.ChangeType, Caused: v.Caused, CauseTool: v.CauseTool,
			DiffKnown: v.DiffKnown, LinesAdded: v.LinesAdded, LinesRemoved: v.LinesRemoved,
			AddedRuleHits: hits,
		})
	}
	for i := range paths {
		vs := paths[i].Versions
		sort.SliceStable(vs, func(a, b int) bool { return vs[a].FirstSeen.Before(vs[b].FirstSeen) })
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"paths": paths, "total": len(paths)})
}
