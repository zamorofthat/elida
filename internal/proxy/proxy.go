package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"

	"github.com/google/uuid"

	"elida/internal/approval"
	"elida/internal/config"
	"elida/internal/instruction"
	"elida/internal/policy"
	"elida/internal/redaction"
	"elida/internal/router"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/telemetry"
	"elida/internal/translate"
)

const (
	// maxRequestBodySize is the maximum request body size (10MB).
	// Prevents OOM from malicious payloads.
	maxRequestBodySize = 10 * 1024 * 1024

	// streamReadBufSize is the buffer size for reading streaming response chunks.
	streamReadBufSize = 4096

	// logTruncateLen is the max length for truncated log output of response bodies.
	logTruncateLen = 1000

	// logPreviewLen is the max length for streaming response content previews.
	logPreviewLen = 500

	// maxFailoverRetries is the maximum number of failover attempts before giving up.
	maxFailoverRetries = 3
)

// WebSocketHandler is an interface for the WebSocket handler to avoid import cycle
type WebSocketHandler interface {
	ServeHTTP(w http.ResponseWriter, r *http.Request)
}

// Proxy handles proxying requests to the backend
type Proxy struct {
	governance
	cacheSecret []byte
	kv          *kvRouter

	config                  *config.Config
	store                   session.Store
	manager                 *session.Manager
	router                  *router.Router
	telemetry               *telemetry.Provider
	policy                  *policy.Engine
	storage                 *storage.SQLiteStore  // For persisting flagged sessions immediately
	wsHandler               WebSocketHandler      // WebSocket proxy handler
	captureBuffer           *CaptureBuffer        // For capture-all mode (policy-independent)
	captureAll              bool                  // True when capture_mode == "all"
	failover                *FailoverController   // Session-aware failover controller
	trustedTagRegexs        []*regexp.Regexp      // Pre-compiled regexes for trusted tag stripping
	instructionRegistry     *instruction.Registry // Instruction file integrity registry
	trustedTagExtractRegexs []*regexp.Regexp      // Pre-compiled regexes for trusted tag content extraction
	redactor                redaction.Redactor    // Redaction provider for sensitive data
	semantic                SemanticAssessor      // Semantic injection assessment (nil when disabled)
	trustedNets             []*net.IPNet          // proxy.auth.trusted_networks parsed at startup
}

// ProxyOption configures a Proxy.
type ProxyOption func(*Proxy)

// WithTelemetry sets the telemetry provider.
func WithTelemetry(tp *telemetry.Provider) ProxyOption {
	return func(p *Proxy) { p.telemetry = tp }
}

// WithPolicyEngine sets the policy engine.
func WithPolicyEngine(pe *policy.Engine) ProxyOption {
	return func(p *Proxy) { p.policy = pe }
}

// WithRouter sets a custom router (overrides config-derived routing).
func WithRouter(r *router.Router) ProxyOption {
	return func(p *Proxy) { p.router = r }
}

// WithInstructionRegistry sets the instruction file integrity registry.
func WithInstructionRegistry(reg *instruction.Registry) ProxyOption {
	return func(p *Proxy) { p.instructionRegistry = reg }
}

// WithRedactor sets the redaction provider.
func WithRedactor(r redaction.Redactor) ProxyOption {
	return func(p *Proxy) { p.redactor = r }
}

// SemanticAssessor runs semantic injection assessment on the eligible
// messages of a request.
//
// Implementations must not modify the messages, must not block past their
// own configured inline deadline, and must treat a failure to analyze as a
// coverage fact rather than a request failure. A nil assessor means the
// feature is disabled and the request path does nothing.
//
// AssessRequest reports protect: true when it recorded a risk-contributing
// finding for THIS request (an inline result in effective enforce mode). The
// proxy then re-checks the risk ladder before forwarding, through the same
// path as the pre-request ladder check. Shadow, audit and async results
// never report it.
type SemanticAssessor interface {
	AssessRequest(ctx context.Context, sess *session.Session, requestID string, msgs []policy.MessageToScan) (protect bool)
}

// WithSemanticAssessor sets the semantic injection assessor.
func WithSemanticAssessor(a SemanticAssessor) ProxyOption {
	return func(p *Proxy) { p.semantic = a }
}

// New creates a new proxy handler with the given options.
func New(cfg *config.Config, store session.Store, manager *session.Manager, opts ...ProxyOption) (*Proxy, error) {
	p := &Proxy{
		config:  cfg,
		store:   store,
		manager: manager,
	}

	if err := cfg.ValidateKV(); err != nil {
		return nil, err
	}
	if cfg.Isolation.Enabled {
		p.cacheSecret = []byte(os.Getenv(strings.TrimPrefix(cfg.Isolation.SaltSecretRef, "env:")))
		if len(p.cacheSecret) < 32 {
			return nil, fmt.Errorf("cache secret unavailable")
		}
	}
	if cfg.KV.Enabled {
		p.kv = newKV(cfg.KV)
	}
	nets, err := parseTrustedNetworks(cfg.Proxy.Auth.TrustedNetworks)
	if err != nil {
		return nil, fmt.Errorf("parsing proxy.auth.trusted_networks: %w", err)
	}
	p.trustedNets = nets

	for _, opt := range opts {
		opt(p)
	}

	if err := p.initGovernance(); err != nil {
		return nil, err
	}
	if cfg.AgentControls.Mode == "enforce" {
		if p.policy != nil {
			p.policy.SetMetadataOnlySessions(governedAgentID)
		}
		if p.instructionRegistry != nil {
			p.instructionRegistry.SetMetadataOnlySessions(governedAgentID)
		}
	}
	// Default telemetry to noop if not provided
	if p.telemetry == nil {
		p.telemetry = telemetry.NoopProvider()
	}

	// Build router from config if not explicitly provided
	if p.router == nil {
		var r *router.Router
		var err error

		if cfg.HasMultiBackend() {
			r, err = router.NewRouter(cfg.Backends, cfg.Routing)
			if err != nil {
				return nil, err
			}
		} else {
			r, err = router.NewSingleBackendRouter(cfg.Backend, cfg.Routing.BlockedModels...)
			if err != nil {
				return nil, err
			}
		}
		p.router = r
	}

	if cfg.Session.Agreement.EffectiveMode() != "disabled" {
		manager.EnableTermsObservation()
	}
	// Pre-compile trusted tag regex patterns (avoids re-compilation per request)
	for _, tag := range cfg.Policy.Trust.TrustedTags {
		// For stripping (no capture group) — used by policy engine
		pattern := fmt.Sprintf(`(?s)<%s>.*?</%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))
		p.trustedTagRegexs = append(p.trustedTagRegexs, regexp.MustCompile(pattern))

		// For extraction (with capture group) — used by instruction integrity check
		extractPattern := fmt.Sprintf(`(?s)<%s>(.*?)</%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))
		p.trustedTagExtractRegexs = append(p.trustedTagExtractRegexs, regexp.MustCompile(extractPattern))
	}

	// Initialize capture-all buffer when storage is enabled with capture_mode="all"
	if cfg.Storage.Enabled && cfg.Storage.CaptureMode == "all" {
		p.captureAll = true
		p.captureBuffer = NewCaptureBuffer(cfg.Storage.MaxCaptureSize, cfg.Storage.MaxCapturedPerSession)
		slog.Info("capture-all mode enabled",
			"max_capture_size", cfg.Storage.MaxCaptureSize,
			"max_per_session", cfg.Storage.MaxCapturedPerSession,
		)
	}

	if p.kv != nil && slices.Contains(cfg.KV.Levels, "events") {
		if err := p.kv.startEvents(); err != nil {
			return nil, err
		}
	}
	if p.kv != nil {
		p.kv.startMetrics(cfg.Backends)
	}
	return p, nil
}

// SetStorage sets the SQLite storage for persisting flagged sessions immediately
func (p *Proxy) SetStorage(s *storage.SQLiteStore) {
	p.storage = s
}

// SetWebSocketHandler sets the WebSocket handler for proxying WebSocket connections
func (p *Proxy) SetWebSocketHandler(h WebSocketHandler) {
	p.wsHandler = h
}

// GetRouter returns the router for use by the WebSocket handler
func (p *Proxy) GetRouter() *router.Router {
	return p.router
}

// GetCaptureBuffer returns the capture buffer (nil if capture-all is not enabled)
func (p *Proxy) GetCaptureBuffer() *CaptureBuffer {
	return p.captureBuffer
}

// maxCapturedChunks returns the configured max streaming chunks to capture,
// defaulting to 100 if unset or <= 0. Defends against programmatically-built
// configs (non-Load paths) that bypass Load()'s normalization.
func (p *Proxy) maxCapturedChunks() int {
	if v := p.config.Storage.MaxCapturedChunks; v > 0 {
		return v
	}
	return 100
}

// SetFailoverController sets the failover controller for session-aware failover
func (p *Proxy) SetFailoverController(fc *FailoverController) {
	p.failover = fc
}

// IsCaptureAll returns true if capture-all mode is enabled
func (p *Proxy) IsCaptureAll() bool {
	return p.captureAll
}

// isWebSocketRequest checks if the request is a WebSocket upgrade request
func isWebSocketRequest(r *http.Request) bool {
	connection := r.Header.Get("Connection")
	upgrade := r.Header.Get("Upgrade")

	hasUpgrade := strings.Contains(strings.ToLower(connection), "upgrade")
	isWebSocket := strings.EqualFold(upgrade, "websocket")

	return hasUpgrade && isWebSocket
}

// Chat upgrades and their /ws alias share the implicit session of a chat
// POST. Other endpoints keep the selected backend's HTTP session ID.
func usesChatSessionScope(r *http.Request, upgrade bool) bool {
	if upgrade && r.URL.Path == "/ws" {
		return true
	}
	return r.URL.Path == "/v1/chat/completions" && (upgrade || r.Method == http.MethodPost)
}

// TTSRequestInfo contains parsed TTS request details
type TTSRequestInfo struct {
	Provider string
	Model    string
	Voice    string
	Text     string
}

// isTTSRequest checks if the request is a TTS API call and returns provider info
func isTTSRequest(r *http.Request, body []byte) *TTSRequestInfo {
	path := r.URL.Path

	// OpenAI TTS: POST /v1/audio/speech
	if strings.HasSuffix(path, "/v1/audio/speech") || strings.HasSuffix(path, "/audio/speech") {
		return parseTTSRequest("openai", body)
	}

	// Deepgram Aura: POST /v1/speak
	if strings.HasSuffix(path, "/v1/speak") || strings.HasSuffix(path, "/speak") {
		return parseTTSRequest("deepgram", body)
	}

	// ElevenLabs REST: POST /v1/text-to-speech/{voice_id}
	if strings.Contains(path, "/text-to-speech/") && !strings.Contains(path, "/stream") {
		info := parseTTSRequest("elevenlabs", body)
		// Extract voice ID from path
		parts := strings.Split(path, "/text-to-speech/")
		if len(parts) > 1 {
			voiceID := strings.Split(parts[1], "/")[0]
			info.Voice = voiceID
		}
		return info
	}

	return nil
}

// parseTTSRequest extracts TTS details from the request body
func parseTTSRequest(provider string, body []byte) *TTSRequestInfo {
	info := &TTSRequestInfo{Provider: provider}

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return info
	}

	// Extract model
	if model, ok := data["model"].(string); ok {
		info.Model = model
	}

	// Extract voice
	if voice, ok := data["voice"].(string); ok {
		info.Voice = voice
	}

	// Extract text/input
	if text, ok := data["text"].(string); ok {
		info.Text = text
	} else if input, ok := data["input"].(string); ok {
		info.Text = input
	}

	return info
}

// ServeHTTP handles incoming requests
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// An existing deployment may use a reserved header for local identity.
	// Strip that one only from outbound copies.
	turnRefs := r.Header.Values(turnHeader)
	for name := range r.Header {
		if isAgentHeader(name) && !strings.EqualFold(name, p.config.Session.Header) {
			delete(r.Header, name)
		}
	}
	enforceTools := p.config.AgentControls.Mode == "enforce"
	agentControlsEnabled := p.config.AgentControls.Mode == "observe" || enforceTools
	if agentControlsEnabled && (r.URL.Path == "/v1/tool-turns" || strings.HasPrefix(r.URL.Path, "/v1/tool-operations/")) {
		http.NotFound(w, r)
		return
	}
	if agentControlsEnabled && (r.URL.Path == "/v1/nodes" || strings.HasPrefix(r.URL.Path, "/v1/jobs/") && strings.HasSuffix(r.URL.Path, "/root")) {
		http.NotFound(w, r)
		return
	}
	// Proxy authentication check (skip health endpoints). A request that
	// authenticates with a per-client key is that client (authClient); the
	// shared key and a trusted network carry no client name.
	authClient := ""
	if p.config.Proxy.Auth.Enabled && !isHealthEndpoint(r.URL.Path) {
		if p.isTrustedClient(r) && !(p.config.Isolation.Enabled && (p.config.Isolation.Mode != "shared" || p.config.Isolation.SessionRisk > 0)) {
			slog.Debug("proxy auth bypassed for trusted network client", "remote_addr", r.RemoteAddr)
		} else {
			client, ok := p.authenticateClient(r)
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				if _, err := w.Write([]byte(`{"error":"unauthorized","message":"Valid API key required"}`)); err != nil {
					slog.Warn("write failed", "error", err)
				}
				return
			}
			authClient = client
		}
	}

	// Authenticated requests rejected before ClaimToolTurn (for example
	// ambiguous headers) also revoke the proposal they interrupted.
	var rejectTurn func()
	if enforceTools && authClient != "" {
		if raw := p.resolveSessionID(r, nil); strings.HasPrefix(raw, session.AgentJobPrefix) {
			rejectTurn = p.manager.OnRejectedToolTurn(authClient, raw)
			defer func() {
				if rejectTurn != nil {
					rejectTurn()
				}
			}()
		}
	}
	dlp := p.catalogDLP(r, authClient)
	if dlp != nil && (!enforceTools || r.Method != http.MethodPost ||
		(r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/chat/completions") ||
		r.URL.RawPath != "" || r.URL.RawQuery != "" || len(r.Header.Values("Upgrade")) != 0 || len(r.Header.Values("Content-Encoding")) != 0) {
		termsError(w, "unsupported_agreement")
		return
	}
	governed := p.config.GovernsInference()
	if governed && !p.governedEndpoint(w, r, authClient) {
		return
	}

	if p.config.Isolation.Enabled {
		i := p.config.Isolation
		if (i.Mode != "shared" || i.SessionRisk > 0) && authClient == "" {
			http.Error(w, "Named client required", http.StatusForbidden)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/v1/models" {
			writeModelList(w, p.router.AggregatedModels())
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.URL.RawQuery != "" || r.URL.RawPath != "" || r.Header.Get("Content-Encoding") != "" || r.Header.Get("Upgrade") != "" {
			http.Error(w, "Unsupported isolated endpoint", http.StatusForbidden)
			return
		}
	}
	// Reject before either transport can persist an ID that JSON cannot
	// round-trip. Never silently fall back to a different identity.
	if !utf8.ValidString(r.Header.Get(p.config.Session.Header)) {
		http.Error(w, "Invalid session ID", http.StatusBadRequest)
		return
	}
	// Check for WebSocket upgrade BEFORE reading body
	// Body cannot be read during WebSocket handshake. After the auth check
	// above: an upgrade is a request like any other, and proxy.auth guards it.
	upgrade := p.wsHandler != nil && isWebSocketRequest(r)
	useKVGroup := p.kv != nil && usesChatSessionScope(r, upgrade)
	if upgrade {
		if authClient != "" {
			id := p.resolveSessionID(r, nil)
			if id == "" && !p.config.Session.GenerateIfMissing {
				http.Error(w, "Session identity required", http.StatusForbidden)
				return
			}
			r = r.WithContext(session.WithClientIdentity(r.Context(), authClient, id, useKVGroup))
		} else if isAgentHeader(p.config.Session.Header) {
			r = r.WithContext(session.WithClientIdentity(r.Context(), "", r.Header.Get(p.config.Session.Header), false))
		}
		if p.reservedOutcomeID(r.Header.Get(p.config.Session.Header)) ||
			(agentControlsEnabled && authClient == "" && agentSessionID(p.resolveSessionID(r, nil))) {
			http.Error(w, "Reserved session ID", http.StatusForbidden)
			return
		}
		upgrade := r.Clone(r.Context())
		p.stripProxyCredentials(upgrade.Header)
		p.wsHandler.ServeHTTP(w, upgrade)
		return
	}

	// Multi-backend model discovery: answer /v1/models from configuration so
	// clients can see every routable model, not just the default backend's
	// (integration feedback: model-picker UIs broke). Single-backend mode
	// passes through untouched.
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" && p.router.MultiBackend() {
		writeModelList(w, p.router.AggregatedModels())
		return
	}

	startTime := time.Now()
	ctx := r.Context()

	// Capture request body first (needed for routing and forwarding)
	// Limit to 10MB to prevent OOM from malicious payloads
	var requestBody []byte
	if r.Body != nil {
		var err error
		requestBody, err = io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize))
		if err != nil {
			slog.Error("failed to read request body", "error", err)
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(requestBody))
	}

	originalBody := requestBody
	if governed && !validGovernedBody(requestBody) {
		http.Error(w, "invalid governed inference body", http.StatusBadRequest)
		return
	}
	if p.config.Isolation.Enabled {
		var cleanErr error
		if len(requestBody) >= maxRequestBodySize {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
			return
		}
		requestBody, cleanErr = cacheBody(requestBody, "")
		if cleanErr != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(requestBody))
	}
	backend, clientModel, err := p.router.SelectWithModel(r, requestBody)
	if err != nil {
		slog.Error("failed to select backend", "error", err)
		http.Error(w, "Failed to select backend", http.StatusInternalServerError)
		return
	}

	if p.agent != nil && !p.agent.Allow(clientModel) {
		http.Error(w, "fleet policy unavailable or denied", http.StatusForbidden)
		return
	}
	// Probes carry no conversation: a HEAD request (Claude Code's HEAD
	// /api/hello before every run) or a model listing (OpenCode's GET
	// /api/v1/models). There is nothing to scan or record, so they are
	// forwarded without a session; one per probe crowded the dashboard with
	// empty sessions. Proxy authentication above still applies.
	if r.Method == http.MethodHead || isModelListRequest(r) {
		p.forwardWithoutSession(w, r, backend)
		return
	}

	// Get or create session.
	// Identity precedence: configured session header -> Claude Code's
	// X-Claude-Code-Session-Id (when safe) -> body-derived (OpenAI user
	// field / configured path; backend-independent so failover doesn't split
	// a conversation) -> per-(client,backend) IP-hash fallback.
	sessionID := p.resolveSessionID(r, requestBody)
	if authClient == "" && (p.reservedOutcomeID(sessionID) || agentControlsEnabled && agentSessionID(sessionID)) {
		http.Error(w, "Named client required", http.StatusForbidden)
		return
	}
	identityBackend := backend.SessionScope(useKVGroup)
	if p.config.Isolation.Enabled && sessionID == "" && (p.config.Isolation.Mode == "session" || p.config.Isolation.SessionRisk > 0) {
		http.Error(w, "Session identity required", http.StatusForbidden)
		return
	}
	agentSession := agentControlsEnabled && strings.HasPrefix(sessionID, session.AgentJobPrefix)
	agentChat := agentSession &&
		r.Method == http.MethodPost && r.Header.Get("Upgrade") == "" &&
		(r.URL.Path == "/v1/messages" && apiFormat(backend.Type) == formatAnthropic ||
			r.URL.Path == "/v1/chat/completions" && apiFormat(backend.Type) == formatOpenAI) &&
		p.clearIdentity(r, authClient, sessionID)
	termsMode := p.agreementMode()
	if dlp != nil && (!agentChat || termsMode != "enforce") {
		termsError(w, "ambiguous_identity")
		return
	}
	if termsMode == "enforce" && (isChatRequest(r, formatAnthropic) || isChatRequest(r, "openai")) {
		if !isChatRequest(r, apiFormat(backend.Type)) {
			termsError(w, "invalid_offer")
			return
		}
		if !p.clearIdentity(r, authClient, sessionID) {
			termsError(w, "ambiguous_identity")
			return
		}
	}
	// A keyed client's sessions live in its own namespace, whatever ID the
	// caller chose. Its default is scoped to the selected backend or chat
	// replica group, independent of the client's address.
	if authClient != "" && (sessionID != "" || p.config.Session.GenerateIfMissing) {
		sessionID = session.NamedSessionID(authClient, sessionID, identityBackend)
	}

	var sess *session.Session
	var admissionErr error
	if sessionID != "" {
		sess, admissionErr = p.manager.AcquireWithClient(sessionID, backend.URL.String(), r.RemoteAddr, authClient)
	} else if p.config.Session.GenerateIfMissing {
		// No derivable identity - use client IP + backend based session tracking
		sess, admissionErr = p.manager.AcquireByClient(session.RealClientAddr(r), identityBackend, backend.URL.String())
	}

	if admissionErr != nil {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if errors.Is(admissionErr, session.ErrHistoryUnavailable) {
			_, _ = w.Write([]byte(`{"error":"history_unavailable"}`))
		} else {
			_, _ = w.Write([]byte(`{"error":"session_store_unavailable"}`))
		}
		return
	}
	if sess == nil {
		// Session was killed - reject request
		writeKilledSession(w)
		return
	}
	// Write the request's accumulated state back when the request ends, on
	// every return path. Under Redis a later Get returns the last written
	// state, not this live struct; see Manager.Persist. TrackRequest also lets
	// the manager write it periodically while the request runs.
	defer p.manager.TrackRequest(sess)()
	var turn *session.ToolTurn
	var deliveredOffer session.Terms
	var serving string
	var toolCall translate.ToolCall
	if enforceTools && (agentSession || len(turnRefs) > 0) {
		var ok bool
		turn, ok = p.claimTurn(r, sess, turnRefs, originalBody, agentChat)
		rejectTurn = nil
		if !ok {
			http.Error(w, "invalid tool turn", http.StatusForbidden)
			return
		}
		if turn != nil {
			defer func() { turn.Finish(deliveredOffer, serving, toolCall.ID, toolCall.Name) }()
		}
	}

	// A session that failed over stays on its fallback: its requests go
	// straight there, not to the routed backend first. forwardBody is what
	// the backend receives (the pinned backend's own model name); policy,
	// capture and the transcript keep reading the client's requestBody.
	// The client speaks the format of the backend its request was routed
	// to, whichever backend ends up serving it.
	routedBackend := backend
	clientFormat := apiFormat(backend.Type)
	r = withClientFormat(r, clientFormat)
	forwardBody := requestBody
	// A request that is not the chat call cannot be translated for a
	// backend of another API; once the session's gates below have passed,
	// ELIDA answers it itself.
	answeredFor := "" // the pinned backend, when ELIDA answers instead of it
	if pinned, body, ok := p.pinnedBackend(sess, backend, r, requestBody, clientModel); ok {
		backend, forwardBody = pinned, body
	} else if !isChatRequest(r, clientFormat) {
		answeredFor = p.pinnedToAnotherFormat(sess, backend, requestBody)
	}
	// Failover retries start from the client's own body, whichever backend
	// the first attempt went to.
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(requestBody)), nil }

	// A request ELIDA answers itself is sent to no backend; it belongs
	// with the backend the session is on.
	activityBackend := backend.Name
	if answeredFor != "" {
		activityBackend = answeredFor
	}
	// A governed bootstrap may first return a human review challenge.
	// Count it only once admission succeeds, before committing the offer.
	governedBootstrap := governed && enforceTools && agentChat && turn == nil
	if !governedBootstrap {
		sess.TouchAndRecord(int64(len(requestBody)), activityBackend)
	}
	sess.ObserveUserAgent(r.Header.Get("User-Agent"))

	// Check if session was killed
	select {
	case <-sess.KillChan():
		slog.Warn("request rejected: session killed",
			"session_id", sess.ID,
			"path", r.URL.Path,
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if _, err := w.Write([]byte(`{"error":"session_terminated","message":"Session has been killed"}`)); err != nil {
			slog.Warn("write failed", "session_id", sess.ID, "error", err)
		}
		return
	default:
	}

	// Add session ID to response headers
	w.Header().Set(p.config.Session.Header, sess.ID)

	// Risk ladder enforcement — check cumulative risk score before processing
	var throttled bool
	if p.policy != nil {
		var blocked bool
		if blocked, throttled = p.applyRiskLadder(w, sess, false); blocked {
			return
		}
	}
	if answeredFor != "" {
		p.answerWithoutBackend(w, r, sess, clientFormat, requestBody)
		return
	}

	// The request's tool calls, parsed once: possible causes of an
	// instruction file change below, and recorded on the session further on.
	var toolCalls []ToolCallInfo
	if len(requestBody) > 0 {
		toolCalls = ExtractToolCalls(requestBody)
	}

	// Instruction file integrity check — runs BEFORE policy scanning
	// Extracts instruction files from trusted tag content (which policy skips)
	if p.instructionRegistry != nil && len(requestBody) > 0 {
		// Tool calls in the history are possible causes of a file change.
		p.instructionRegistry.MarkCauses(sess.ID, instructionToolUses(toolCalls))
		if files := p.extractInstructionFiles(requestBody); len(files) > 0 {
			auditMode := p.policy != nil && p.policy.IsAuditMode()
			results := make([]instruction.ScanResult, len(files))
			for i, file := range files {
				result := p.instructionRegistry.Check(sess.ID, file)
				results[i] = result
				if result.ShouldBlock && auditMode {
					slog.Warn("instruction integrity would block (audit mode)",
						"session_id", sess.ID,
						"hash", file.Hash,
						"type", file.Type.String(),
						"violations", len(result.Violations),
					)
				}
				if instructionBlocks(result, auditMode) {
					slog.Warn("request blocked by instruction integrity check",
						"session_id", sess.ID,
						"hash", file.Hash,
						"type", file.Type.String(),
						"violations", len(result.Violations),
					)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					if _, err := w.Write([]byte(`{"error":"instruction_integrity_violation","message":"Instruction file contains prohibited content"}`)); err != nil {
						slog.Warn("write failed", "session_id", sess.ID, "error", err)
					}
					return
				}
			}

			// Not refused: track each file and score what comes back. This
			// runs only once no file refused the request, so a refused
			// request scores nothing and leaves no chain behind. A file past
			// the per-request tracking cap is observed as an unnamed block
			// (a copy with no path): its rule hits are still scored, once
			// per content hash, but it gets no chain and no change tracking.
			identified := sessionID != ""
			recorded := false
			for i, file := range files {
				observed := file
				if i >= instruction.MaxInstructionFilesPerRequest {
					unnamed := *file
					unnamed.SourcePath = ""
					observed = &unnamed
				}
				obs := p.instructionRegistry.Observe(sess.ID, identified, observed, results[i])
				if p.policy != nil && p.recordInstructionFindings(sess.ID, file, obs) {
					recorded = true
				}
			}
			if recorded {
				// The ladder check above ran before these findings existed.
				// Passing throttled keeps a request from being delayed twice.
				var blocked bool
				if blocked, throttled = p.applyRiskLadder(w, sess, throttled); blocked {
					return
				}
			}
		}
	}

	// Content inspection - check request body against policy rules BEFORE forwarding
	// Per-message scanning: each message scanned individually with source attribution
	// System prompts: hash-cached, only scanned on first request or if changed
	// Trusted tags (e.g., <system-reminder>) are stripped before scanning
	if p.policy != nil && len(requestBody) > 0 {
		allowlistedTools := p.config.Policy.Trust.AllowlistedTools
		messages := extractScannableMessages(requestBody, sess, p.trustedTagRegexs, allowlistedTools)
		var result *policy.ContentCheckResult
		if len(messages) > 0 {
			result = p.policy.EvaluateMessages(sess.ID, messages)
		} else {
			// Fallback for non-chat requests — scan raw body without attribution
			result = p.policy.EvaluateContent(sess.ID, string(requestBody))
		}
		if result != nil {
			// Capture the request content for forensics (before potential early return)
			p.policy.CaptureRequest(sess.ID, policy.CapturedRequest{
				Timestamp:   time.Now(),
				Method:      r.Method,
				Path:        r.URL.Path,
				RequestBody: string(requestBody),
				StatusCode:  http.StatusForbidden,
			})

			if result.ShouldTerminate && p.terminateSession(sess) {
				slog.Warn("request blocked and session terminated by policy",
					"session_id", sess.ID,
					"violations", len(result.Violations),
				)
				// Real-time OTEL block log
				if p.telemetry != nil {
					for _, v := range result.Violations {
						p.telemetry.EmitBlockLog(ctx, sess.ID, v.RuleName, v.MatchedText, backend.Name, "", p.violationFrameworks(v))
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				if _, err := w.Write([]byte(`{"error":"policy_violation","message":"Request violates security policy - session terminated"}`)); err != nil {
					slog.Warn("write failed", "session_id", sess.ID, "error", err)
				}
				return
			}
			if result.ShouldBlock || result.ShouldTerminate {
				slog.Warn("request blocked by policy",
					"session_id", sess.ID,
					"violations", len(result.Violations),
				)
				// Real-time OTEL block log
				if p.telemetry != nil {
					for _, v := range result.Violations {
						p.telemetry.EmitBlockLog(ctx, sess.ID, v.RuleName, v.MatchedText, backend.Name, "", p.violationFrameworks(v))
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				if _, err := w.Write([]byte(`{"error":"policy_violation","message":"Request violates security policy"}`)); err != nil {
					slog.Warn("write failed", "session_id", sess.ID, "error", err)
				}
				return
			}
			// Just flagged - continue but log
			slog.Warn("request flagged by policy",
				"session_id", sess.ID,
				"violations", len(result.Violations),
			)
		}
	}

	// Semantic assessment runs after regex policy and before forwarding, so
	// an inline result can still protect this request, and it runs whether
	// or not the policy engine is enabled. It has its own view of the
	// request (extractSemanticMessages: tool_result content included, the
	// regex allowlist ignored), so the policy engine's input is exactly what
	// it was before semantic detection existed. It never changes the body
	// and never fails the request: a panic or a timeout is a coverage gap,
	// not an error.
	if p.semantic != nil && len(requestBody) > 0 {
		if msgs := extractSemanticMessages(requestBody, p.trustedTagRegexs); len(msgs) > 0 {
			// An inline enforce finding was recorded as an ordinary
			// violation: re-read the ladder so it protects THIS request,
			// through the same path as the check above. Shadow, audit and
			// async results never ask for it.
			if p.runSemanticAssessment(ctx, sess, msgs) && p.policy != nil {
				if blocked, _ := p.applyRiskLadder(w, sess, throttled); blocked {
					return
				}
			}
		}
	}

	domainKey := authClient
	var domain cacheDomain
	if p.config.Isolation.Enabled {
		if p.config.Isolation.SessionRisk > 0 && p.policy == nil {
			http.Error(w, "Cache policy unavailable", http.StatusServiceUnavailable)
			return
		}
		var domainErr error
		domain, domainErr = p.domain(authClient, sess)
		if domainErr != nil {
			http.Error(w, "Cache policy unavailable", http.StatusServiceUnavailable)
			return
		}
		domainKey = domain.fingerprint
		ctx = context.WithValue(ctx, cacheDomainKey{}, domain)
	}
	isStreaming := p.isStreamingRequest(r, requestBody)
	var guard *termsGuard
	if termsMode != "disabled" && isChatRequest(r, clientFormat) {
		var ok bool
		guard, ok = p.prepareTerms(w, r, sess, routedBackend, requestBody, authClient, termsMode, isStreaming)
		if !ok {
			return
		}
		if guard != nil {
			// KV needs the offer to filter replicas. Governed requests can
			// only establish terms after policy and approval both succeed.
			if !p.applyTerms(w, r, sess, guard, !governed) {
				return
			}
			ctx = context.WithValue(ctx, termsKey{}, guard)
		}
	}
	if dlp != nil {
		if guard == nil || !guard.enforce {
			termsError(w, "unsupported_agreement")
			return
		}
		guard.dlp = dlp
	}
	var review bool
	if governed {
		var ok bool
		review, ok = p.inferencePolicy(w, r, sess, authClient, clientModel)
		if !ok {
			return
		}
	}
	var route *kvRoute
	var lab kvLabTrace
	if p.kv != nil && backend == routedBackend {
		lab.begin()
		route = p.chooseKV(r.WithContext(ctx), sess, backend, requestBody, clientModel, domainKey)
		lab.decided(&p.kv.lab, route, sess.ID)
		if route != nil {
			if route.backend == nil {
				if route.denial != "" {
					p.termsFinding(ctx, sess, route.denial, "deny")
					termsError(w, route.denial)
					return
				}
				http.Error(w, "No eligible replica", http.StatusServiceUnavailable)
				return
			}
			backend = route.backend
			defer route.release()
		}
	}
	if governed {
		if !p.admitInference(w, r, sess, authClient, clientModel, backend.Name, originalBody, review) {
			return
		}
		if governedBootstrap && !sess.RecordAgentBootstrap(int64(len(requestBody)), activityBackend) {
			http.Error(w, "bootstrap already admitted", http.StatusForbidden)
			return
		}
		if guard != nil && !p.applyTerms(w, r, sess, guard, true) {
			return
		}
	}
	if route != nil && backend != routedBackend {
		sess.MoveRequest(routedBackend.Name, backend.Name)
	}

	// Record the calls the request carries, parsed once above. Tools the
	// request only offers the model are not calls; calls re-sent in the
	// conversation are counted once by ID in RecordToolCallOnce.
	for _, tc := range toolCalls {
		if tc.Definition {
			continue
		}
		p.recordToolCall(sess, tc)
	}

	// Capture request body for capture-all mode (policy-independent)
	if p.captureAll && p.captureBuffer != nil && !p.privateAgent(sess.ID) && len(requestBody) > 0 {
		p.captureBuffer.Capture(sess.ID, CapturedRequest{
			Timestamp:   time.Now(),
			Method:      r.Method,
			Path:        r.URL.Path,
			RequestBody: string(requestBody),
		})
		p.recordUserTurn(sess, requestBody, backend.Name)
	}

	ctx, span := p.telemetry.StartRequestSpan(ctx, sess.ID, r.Method, r.URL.Path, isStreaming)
	defer span.End()
	if domain.mode != "" {
		span.SetAttributes(attribute.String("elida.isolation_mode", domain.mode), attribute.String("elida.isolation_domain", domain.fingerprint))
	}

	var obs *kvObservation
	if route != nil || domain.mode != "" || (p.kv != nil && p.config.Backends[backend.Name].KVGroup != "" && r.URL.Path == "/v1/chat/completions") {
		obs = &kvObservation{lab: lab, start: startTime, turn: session.CacheRoute{Mode: domain.mode, Domain: domain.fingerprint}}
		if backend != routedBackend && route == nil {
			obs.turn.Reason = "failover"
		}
		ctx = context.WithValue(ctx, kvObservationKey{}, obs)
	}
	if agentChat {
		ctx = context.WithValue(ctx, agentChatKey{}, agentChatOptions{
			format: clientFormat, maxEventBytes: p.config.AgentControls.MaxEventBytes, toolTurn: turn != nil,
		})
	}
	// Create the backend request with context
	var backendReq *http.Request
	if apiFormat(backend.Type) == clientFormat {
		backendReq = p.createBackendRequest(r, forwardBody, backend).WithContext(ctx)
	} else {
		// The session is pinned to a backend of another API.
		translated, err := translateRequest(forwardBody, backend, clientFormat)
		if err == nil {
			backendReq, err = newCrossFormatRequest(ctx, translated, backend, clientFormat, sess, len(forwardBody))
		}
		if err != nil {
			slog.Warn("request could not be translated for the session's backend", "session_id", sess.ID, "backend", backend.Name, "error", err)
			writeClientError(w, clientFormat, http.StatusBadRequest, "The request could not be read.")
			return
		}
	}

	if backend != routedBackend && termsMode == "enforce" && isChatRequest(r, clientFormat) && apiFormat(backend.Type) == clientFormat {
		backendReq.Header.Del("Authorization")
		backendReq.Header.Del("X-Api-Key")
		p.prepareBackendHeaders(backendReq.Header, backend)
	}
	if reason := p.termsDestination(ctx, sess, backend, backendReq); reason != "" {
		// A governed request must never change destinations after approval.
		if governed || backend == routedBackend {
			termsError(w, reason)
			return
		}
		// A disallowed pin must not send data to its former destination.
		backend = routedBackend
		backendReq = p.createBackendRequest(r, requestBody, backend).WithContext(ctx)
		if reason = p.termsDestination(ctx, sess, backend, backendReq); reason != "" {
			termsError(w, reason)
			return
		}
	}
	// A skipped pin does not explain a later transport failure.
	if guard != nil {
		guard.skipped = ""
	}
	// Log the request
	slog.Info("proxying request",
		"session_id", sess.ID,
		"method", r.Method,
		"path", r.URL.Path,
		"backend", backend.Name,
		"streaming", isStreaming,
	)

	// Snapshot token counts before request for per-request delta
	tokInBefore, tokOutBefore := sess.GetTokens()

	if route != nil {
		routedBackend = backend
	} else if p.kv != nil && r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" &&
		r.Header.Get("X-Backend") != "" && p.config.Backends[backend.Name].KVGroup != "" {
		defer p.kv.trackExplicit(backend.Name)()
	}
	target := requestTarget{backend: backend, routed: routedBackend, model: clientModel, route: route}
	statusCode, bytesOut := p.handleBackend(w, backendReq, r, sess, &target, isStreaming)
	backend = target.backend

	target.finishKV(statusCode)
	if obs != nil {
		if backend != routedBackend {
			obs.turn.Reason = "failover"
		}
		obs.record(sess, span, route, backend.Name, statusCode)
	}
	p.telemetry.EndRequestSpan(span, statusCode, int64(len(requestBody)), bytesOut, nil)

	// Record per-request GenAI metrics (token usage + operation duration)
	if p.telemetry != nil {
		durationSec := time.Since(startTime).Seconds()
		tokInAfter, tokOutAfter := sess.GetTokens()
		reqModel := target.servingModel()
		errorType := ""
		if statusCode >= 400 {
			errorType = fmt.Sprint(statusCode)
			if statusCode == http.StatusForbidden && w.Header().Get("X-Elida-Blocked") == "true" {
				errorType = "policy_violation"
			}
		}

		in, out := tokInAfter-tokInBefore, tokOutAfter-tokOutBefore
		if obs != nil {
			in, out = obs.turn.PromptTokens, obs.output
		}
		p.telemetry.RecordTokenUsage(ctx, in, out, reqModel, backend.Name)
		p.telemetry.RecordOperationDurationWithError(ctx, durationSec, reqModel, backend.Name, errorType)
	}

	// Evaluate policy rules
	if p.policy != nil {
		p.evaluatePolicy(sess, r.Method, r.URL.Path, requestBody, statusCode)
	}
	if turn != nil && guard != nil && guard.enforce && target.delivered && statusCode == 200 && r.Context().Err() == nil {
		deliveredOffer, serving, toolCall = guard.offer, backend.Name, target.toolCall
	}

	// Track TTS requests
	if p.storage != nil && r.Method == http.MethodPost {
		if ttsInfo := isTTSRequest(r, requestBody); ttsInfo != nil {
			ttsRecord := storage.TTSRequest{
				ID:            uuid.New().String()[:8],
				SessionID:     sess.ID,
				Timestamp:     startTime,
				Provider:      ttsInfo.Provider,
				Model:         ttsInfo.Model,
				Voice:         ttsInfo.Voice,
				Text:          ttsInfo.Text,
				TextLength:    len(ttsInfo.Text),
				ResponseBytes: bytesOut,
				DurationMs:    time.Since(startTime).Milliseconds(),
				StatusCode:    statusCode,
			}

			if p.redactor != nil {
				ttsRecord.Text = p.redactor.Redact(ttsRecord.Text)
			}

			if err := p.storage.SaveTTSRequest(ttsRecord); err != nil {
				slog.Error("failed to save TTS request", "error", err)
			} else {
				slog.Info("TTS request tracked",
					"session_id", sess.ID,
					"provider", ttsInfo.Provider,
					"voice", ttsInfo.Voice,
					"text_length", len(ttsInfo.Text),
				)
			}
		}
	}

	slog.Info("request completed",
		"session_id", sess.ID,
		"duration", time.Since(startTime),
		"path", r.URL.Path,
		"backend", backend.Name,
	)
}

// terminateSession terminates a session from inside a request. The request's
// state is written first because Manager.Terminate re-reads the stored
// session to build the end-of-session record, and the stored copy predates
// this request.
func (p *Proxy) terminateSession(sess *session.Session) bool {
	p.manager.Persist(sess)
	if !p.manager.Terminate(sess.ID) {
		slog.Error("policy termination unconfirmed", "session_id", sess.ID)
		return false
	}
	return true
}

// evaluatePolicy checks the session against policy rules
func (p *Proxy) evaluatePolicy(sess *session.Session, method, path string, requestBody []byte, statusCode int) {
	snap := sess.Snapshot()
	resumes := snap.ResumeCount()

	metrics := policy.SessionMetrics{
		SessionID:    snap.ID,
		BytesIn:      snap.BytesIn,
		BytesOut:     snap.BytesOut,
		RequestCount: snap.RequestCount,
		Duration:     sess.Duration(),
		IdleTime:     sess.IdleTime(),
		StartTime:    snap.StartTime,
		ResumeCount:  resumes,
		IsActive: func() bool {
			// A Redis-backed request can hold a still-active copy after a kill.
			select {
			case <-sess.KillChan():
				return false
			default:
				return sess.IsActive() && sess.ResumeCount() == resumes
			}
		},
		RequestTimes: sess.GetRequestTimes(),
		// Token ceilings limit what the provider processes anew. Prompt
		// tokens served from its cache are re-sent on every request of an
		// agent session and do not count toward them.
		TokensIn:   max(snap.TokensIn-snap.TokensCached, 0),
		TokensOut:  snap.TokensOut,
		ToolCalls:  snap.ToolCalls,
		ToolFanout: sess.GetToolFanout(),
	}

	violations := p.policy.Evaluate(metrics)

	if len(violations) > 0 {
		for _, v := range violations {
			if a := v.Anomaly; a != nil {
				slog.Warn("policy violation detected", "session_id", sess.ID, "rule", v.RuleName, "severity", v.Severity,
					"event_id", v.EventID, "metric", a.Metric, "threshold", a.Threshold, "actual", a.Score)
				continue
			}
			slog.Warn("policy violation detected",
				"session_id", sess.ID,
				"rule", v.RuleName,
				"severity", v.Severity,
				"threshold", v.Threshold,
				"actual", v.ActualValue,
			)
		}

		// Capture the request for flagged sessions
		p.policy.CaptureRequest(sess.ID, policy.CapturedRequest{
			Timestamp:   time.Now(),
			Method:      method,
			Path:        path,
			RequestBody: string(requestBody),
			StatusCode:  statusCode,
		})
	}
}

// resolveSessionID returns the session ID for a request: the configured
// session header if present, else Claude Code's session header when its value
// is a safe ID (an unsafe one is ignored), else an ID derived from the request
// body (session.derive_from.body_path / body_paths, then the OpenAI `user`
// field). Returns "" only when none applies, which selects the
// per-(client,backend) fallback in the caller.
func (p *Proxy) resolveSessionID(r *http.Request, body []byte) string {
	if id := r.Header.Get(p.config.Session.Header); id != "" {
		return id
	}
	if id := r.Header.Get(session.ClaudeCodeSessionHeader); session.SafeID(id) {
		return id
	}
	df := p.config.Session.DeriveFrom
	return session.DeriveIDFromBody(body, df.OpenAIUser, df.Paths()...)
}

// isStreamingRequest determines if the request expects a streaming response
func (p *Proxy) isStreamingRequest(r *http.Request, body []byte) bool {
	// Parse the stream field from the JSON body (handles any valid JSON whitespace)
	if len(body) > 0 {
		var req struct {
			Stream bool `json:"stream"`
		}
		if json.Unmarshal(body, &req) == nil && req.Stream {
			return true
		}
	}

	// Check Accept header for SSE
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/event-stream")
}

// createBackendRequest creates a new request to the backend
func (p *Proxy) createBackendRequest(r *http.Request, body []byte, backend *router.Backend) *http.Request {
	targetURL := router.ForwardURL(backend.URL, r.URL)

	req, _ := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), bytes.NewReader(body))

	// Copy headers (excluding ELIDA internal headers and compression)
	for key, values := range r.Header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	p.prepareBackendHeaders(req.Header, backend)

	// Set host header
	req.Host = backend.URL.Host

	return req
}

// A caller can present either the explicit ID or the client-scoped
// response ID. Public probes must never acquire a runner session.
func agentSessionID(id string) bool {
	_, raw, _ := strings.Cut(id, ":")
	return strings.HasPrefix(id, session.AgentJobPrefix) || strings.HasPrefix(raw, session.AgentJobPrefix)
}

func isAgentHeader(name string) bool {
	const prefix = "X-Elida-Agent-"
	return len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}

// Only remove ELIDA bearers. A client using the dedicated proxy header can
// still supply a separate provider token. Failover can copy the original
// headers again, so filter every outbound copy before injecting provider keys.
func (p *Proxy) stripProxyCredentials(h http.Header) {
	if p.config != nil && isAgentHeader(p.config.Session.Header) {
		h.Del(p.config.Session.Header)
	}
	// A runner session header contains the job reference. Keep it inside
	// ELIDA, including on failover and WebSocket copies.
	if p.config != nil && (p.config.AgentControls.Mode == "observe" || p.config.AgentControls.Mode == "enforce") {
		for _, key := range []string{p.config.Session.Header, session.ClaudeCodeSessionHeader} {
			for _, id := range h.Values(key) {
				if agentSessionID(id) {
					h.Del(key)
					break
				}
			}
		}
	}
	h.Del("X-Elida-API-Key")
	h.Del(approval.Header)
	values := h.Values("Authorization")
	if len(values) == 0 || p.config == nil || !p.config.Proxy.Auth.Enabled {
		return
	}
	auth := p.config.Proxy.Auth
	h.Del("Authorization")
	for _, value := range values {
		scheme, token, _ := strings.Cut(value, " ")
		matched := false
		if strings.EqualFold(scheme, "Bearer") {
			matched = auth.APIKey != "" && secureCompare(token, auth.APIKey)
			for _, k := range auth.Keys {
				matched = secureCompare(token, k.Key) || matched
			}
		}
		if !matched {
			h.Add("Authorization", value)
		}
	}
}

// prepareBackendHeaders makes a header set copied from the client fit to send
// to backend: it strips headers that belong to ELIDA or that it cannot
// handle, and injects the backend's own API key when one is configured.
func (p *Proxy) prepareBackendHeaders(h http.Header, backend *router.Backend) {
	p.stripProxyCredentials(h)
	// Strip Accept-Encoding to get uncompressed responses
	// (we don't decompress, so compressed data would be garbled)
	h.Del("Accept-Encoding")

	// Inject backend API key if configured (enables keyless clients)
	if backend.APIKey != "" {
		switch backend.Type {
		case "anthropic":
			h.Set("x-api-key", backend.APIKey)
		case "openai", "groq":
			h.Set("Authorization", "Bearer "+backend.APIKey)
		default:
			// For unknown types, try both common patterns
			if h.Get("x-api-key") == "" && h.Get("Authorization") == "" {
				h.Set("Authorization", "Bearer "+backend.APIKey)
			}
		}
		slog.Debug("injected backend API key", "backend", backend.Name, "type", backend.Type)
	}
}

// isModelListRequest reports whether r is a GET for a model listing or one
// model's details: a path ending in /models or /models/<id>.
func isModelListRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	n := len(segs)
	return segs[n-1] == "models" || (n >= 2 && segs[n-2] == "models")
}

// forwardWithoutSession forwards a probe to the backend and relays its
// status, headers and body, outside any session.
func (p *Proxy) forwardWithoutSession(w http.ResponseWriter, r *http.Request, backend *router.Backend) {
	resp, err := backend.Transport.RoundTrip(p.createBackendRequest(r, nil, backend).WithContext(r.Context()))
	if err != nil {
		slog.Warn("probe request to backend failed", "backend", backend.Name, "method", r.Method, "path", r.URL.Path, "error", err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, resp.Body); err != nil {
			slog.Warn("probe response copy failed", "path", r.URL.Path, "error", err)
		}
	}
}

type agentChatKey struct{}

// Each attempt applies the same limit to the provider and client streams.
type agentChatOptions struct {
	toolTurn      bool
	format        string
	maxEventBytes int
}

// Keep the serving backend local to this request. Concurrent requests in
// the same session can change its pin before metrics are emitted.
type requestTarget struct {
	backend, routed *router.Backend
	model           string
	route           *kvRoute
	// A stream can be blocked or interrupted after a 200 has been sent.
	delivered bool
	toolCall  translate.ToolCall
}

func (t *requestTarget) finishKV(status int) {
	if t.route != nil {
		t.route.finish(t.backend, status)
	}
}

func (t requestTarget) servingModel() string {
	if t.backend != t.routed {
		if model, ok := ResolveFailoverModel(t.model, t.backend); ok {
			return model
		}
	}
	return t.model
}

func writeKilledSession(w http.ResponseWriter) (int, int64) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	if _, err := w.Write([]byte(`{"error":"session_terminated","message":"Session has been killed and cannot be reused"}`)); err != nil {
		slog.Warn("write failed", "error", err)
	}
	return http.StatusForbidden, 0
}

func (p *Proxy) handleBackend(w http.ResponseWriter, req, clientReq *http.Request, sess *session.Session, target *requestTarget, streaming bool) (int, int64) {
	// A kill must interrupt a transport waiting for headers or a stalled
	// body read. Capture this request's signal before a resume replaces it.
	kill := sess.KillChan()
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	go func() {
		select {
		case <-kill:
			cancel()
		case <-ctx.Done():
		}
	}()
	req = req.WithContext(ctx)
	backend := target.backend
	// A stream's headers arrive as soon as the backend starts answering, so
	// a backend that has sent none within first_byte_timeout is hung. The
	// limit travels with the request to every fallback tried for it.
	if streaming && p.failover != nil && p.failover.IsEnabled() {
		req = withFirstByteLimit(req, p.failover.FirstByteTimeout())
	}
	resp, err := p.sendAttempt(backend, req)
	select {
	case <-kill:
		closeResponse(resp)
		return writeKilledSession(w)
	default:
	}

	// Nothing has reached the client yet, so a failed backend can still be
	// swapped for a fallback before policy evaluation.
	failureType := p.detectFailure(resp, err)
	if failureType == FailureNone && unusableCrossFormatReply(resp) {
		failureType = FailureServerError
	}
	if failureType != FailureNone && p.failover != nil && p.failover.IsEnabled() {
		clientFormat := clientFormatOf(clientReq, backend)
		fallbackResp, fallbackBackend, ok := p.nextFailoverResponse(failoverRequest(req, clientReq), sess, backend, clientFormat, failureType, nil)
		select {
		case <-kill:
			closeResponse(resp)
			closeResponse(fallbackResp)
			return writeKilledSession(w)
		default:
		}
		switch {
		case ok:
			closeResponse(resp)
			resp, err, backend = fallbackResp, nil, fallbackBackend
			target.backend = backend
		case termsSkip(req.Context()) != "":
			closeResponse(resp)
			return termsError(w, termsSkip(req.Context()))
		case rateLimitedWithRetryAfter(resp):
			// Nothing else could take it: relay the provider's own 429,
			// Retry-After included, so the client waits as long as asked.
		default:
			closeResponse(resp)
			slog.Warn("failover exhausted: no backend could serve the request",
				"session_id", sess.ID,
				"original_backend", backend.Name,
				"failed_backends", sess.GetFailedBackends(),
			)
			return p.writeFailoverExhaustedResponse(w, clientFormat)
		}
	}
	translateReply(resp)

	if err != nil {
		slog.Error("backend request failed",
			"session_id", sess.ID,
			"error", err,
		)
		http.Error(w, "Backend unavailable", http.StatusBadGateway)
		return http.StatusBadGateway, 0
	}
	defer func() { _ = resp.Body.Close() }()

	// Observe the client protocol after translation, across every response
	// path. A clean transport EOF alone cannot complete an SSE bootstrap.
	if opts, ok := req.Context().Value(agentChatKey{}).(agentChatOptions); ok && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if opts.toolTurn && resp.StatusCode == 200 {
			defer target.observeTool(resp, opts)()
		} else if finish := sess.BeginAgentChat(); finish != nil {
			translated, cross := resp.Body.(*translatedStream)
			var events *translate.ChatStream
			// A streaming request can also receive a single JSON reply.
			// Missing content type must not bypass the terminal event check.
			mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
			mediaType = strings.ToLower(strings.TrimSpace(mediaType))
			if mediaType == "text/event-stream" || streaming && mediaType != "application/json" {
				events = &translate.ChatStream{ReadCloser: resp.Body, Anthropic: opts.format == formatAnthropic, MaxEventBytes: opts.maxEventBytes}
				resp.Body = events
			}
			defer func() {
				nativeOK := !cross || translated.nativeChat != nil && translated.nativeChat.Complete()
				finish(target.delivered && clientReq.Context().Err() == nil && nativeOK && (events == nil || events.Complete()))
			}()
		}
	}

	// Only confirm an explicitly requested, isolated replica. Never trust
	// an upstream header or attest to the primary after a fallback.
	const confirmation = "X-Elida-Serving-Backend"
	resp.Header.Del(confirmation)
	if p.config.Isolation.Enabled && clientReq.Header.Get("X-Backend") == backend.Name {
		resp.Header.Set(confirmation, backend.Name)
	}
	if streaming {
		if obs, _ := req.Context().Value(kvObservationKey{}).(*kvObservation); obs != nil && resp.StatusCode == 200 {
			resp.Body = &timedStream{resp.Body, obs}
		}
		return p.writeStream(w, resp, sess, target, kill)
	}
	return p.writeStandard(w, resp, sess, target, kill)
}

func (p *Proxy) writeStandard(w http.ResponseWriter, resp *http.Response, sess *session.Session, target *requestTarget, kill <-chan struct{}) (int, int64) {
	backend := target.backend
	// Read response body for logging/metrics
	responseBody, err := io.ReadAll(resp.Body)
	select {
	case <-kill:
		return writeKilledSession(w)
	default:
	}
	if err != nil {
		slog.Error("failed to read response",
			"session_id", sess.ID,
			"error", err,
		)
		http.Error(w, "Failed to read backend response", http.StatusBadGateway)
		return http.StatusBadGateway, 0
	}

	// Scan response body against policy rules BEFORE sending to client
	if p.policy != nil && len(responseBody) > 0 {
		if result := p.policy.EvaluateResponseContent(sess.ID, string(responseBody)); result != nil {
			if result.ShouldTerminate {
				terminated := p.terminateSession(sess)
				slog.Warn("policy blocked response", "termination_confirmed", terminated,
					"session_id", sess.ID,
					"violations", len(result.Violations),
				)
				return p.writeBlockedResponse(w, "Response content violates security policy", terminated)
			}
			if result.ShouldBlock {
				slog.Warn("response blocked by policy",
					"session_id", sess.ID,
					"violations", len(result.Violations),
				)
				return p.writeBlockedResponse(w, "Response content violates security policy", false)
			}
		}
		// Capture response for any flagged session (even if response itself has no violations)
		if p.policy.IsFlagged(sess.ID) {
			p.policy.UpdateLastCaptureWithResponseAndStatus(sess.ID, string(responseBody), resp.StatusCode)
			// Persist flagged session immediately to survive crashes
			p.persistFlaggedSession(sess, backend.Name)
		}
	}

	sess.AddBytes(0, int64(len(responseBody)))

	addTokenUsage(sess, ExtractTokenUsage(responseBody), resp, backend.Name)

	// Extract tool calls from response (when model decides to call tools)
	if toolCalls := ExtractToolCallsFromResponse(responseBody); len(toolCalls) > 0 {
		for _, tc := range toolCalls {
			p.recordToolCall(sess, tc)
		}
		// Evaluate tool calls against tool call policy rules
		if p.policy != nil {
			policyToolCalls := proxyToolCallsToPolicyToolCalls(toolCalls)
			if result := p.policy.EvaluateToolCalls(sess.ID, policyToolCalls); result != nil {
				if result.ShouldTerminate {
					return p.writeBlockedResponse(w, "Tool call violates security policy", p.terminateSession(sess))
				}
				if result.ShouldBlock {
					return p.writeBlockedResponse(w, "Tool call violates security policy", false)
				}
			}
		}
	}

	// Capture response for capture-all mode
	if p.captureAll && p.captureBuffer != nil && !p.privateAgent(sess.ID) {
		p.captureBuffer.UpdateLastResponse(sess.ID, string(responseBody), resp.StatusCode)
		p.recordAssistantTurn(sess, string(responseBody), backend.Name)
	}

	// Log response (truncated for large responses)
	p.logResponse(sess.ID, responseBody)

	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	// Write response
	w.WriteHeader(resp.StatusCode)
	target.delivered = writeReply(w, responseBody, sess.ID)

	return resp.StatusCode, int64(len(responseBody))
}

func writeReply(w http.ResponseWriter, body []byte, id string) bool {
	n, err := w.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	if err != nil {
		slog.Warn("write failed", "session_id", id, "error", err)
		return false
	}
	return n > 0
}

func (p *Proxy) writeStream(w http.ResponseWriter, resp *http.Response, sess *session.Session, target *requestTarget, kill <-chan struct{}) (int, int64) {
	// Determine streaming format from content type
	contentType := resp.Header.Get("Content-Type")
	isSSE := strings.Contains(contentType, "text/event-stream")

	// Check if we have any response rules to evaluate
	var hasBlockingRules, requireBuffer bool
	if p.policy != nil {
		hasBlockingRules, requireBuffer = p.policy.ResponseScanRequirements()
	}

	if !hasBlockingRules {
		// No blocking rules - stream directly with async scan for flag-only rules
		return p.handleStreamingDirect(w, resp, sess, target, isSSE, kill)
	}

	// Determine streaming scan mode from config
	streamingMode := p.config.Policy.Streaming.Mode
	if requireBuffer {
		streamingMode = "buffered"
	}
	if streamingMode == "" {
		streamingMode = "chunked" // Default to low-latency chunked mode
	}

	switch streamingMode {
	case "buffered":
		// Full buffer mode - accumulate entire response before sending
		// Higher latency but guaranteed pattern detection
		return p.handleStreamingWithBuffer(w, resp, sess, target, isSSE, kill)
	case "chunked":
		fallthrough
	default:
		// Chunked mode - scan as chunks arrive with overlap buffer
		// Lower latency, real-time termination on detection
		return p.handleStreamingChunked(w, resp, sess, target, isSSE, kill)
	}
}

func (p *Proxy) streamBufferLimit() int {
	if n := p.config.Policy.Streaming.MaxBufferSize; n > 0 {
		return n
	}
	return 10 << 20
}

// handleStreamingWithBuffer accumulates the full response before sending
// Used when block/terminate response rules are configured (adds latency)
func (p *Proxy) handleStreamingWithBuffer(w http.ResponseWriter, resp *http.Response, sess *session.Session, target *requestTarget, isSSE bool, kill <-chan struct{}) (int, int64) {
	backend := target.backend
	limit := p.streamBufferLimit()
	timeout := p.config.Policy.Streaming.BufferTimeout
	if timeout <= 0 {
		timeout = 60
	}
	// Closing the upstream body interrupts a stalled Read, including a
	// translated stream. Never release partially scanned content on failure.
	timer := time.AfterFunc(time.Duration(timeout)*time.Second, func() { _ = resp.Body.Close() })
	var buffer bytes.Buffer
	n, err := io.Copy(&buffer, io.LimitReader(resp.Body, int64(limit)+1))
	if !timer.Stop() {
		http.Error(w, "Backend stream timed out", http.StatusGatewayTimeout)
		return http.StatusGatewayTimeout, 0
	}
	select {
	case <-kill:
		return writeKilledSession(w)
	default:
	}
	if err != nil || n > int64(limit) {
		http.Error(w, "Unable to buffer backend stream", http.StatusBadGateway)
		return http.StatusBadGateway, 0
	}
	responseBody := buffer.String()

	// A streaming request can be answered with one JSON body.
	tokenUsage := streamedTokenUsage(responseBody)
	if tokenUsage == nil {
		tokenUsage = ExtractTokenUsage(buffer.Bytes())
	}
	addTokenUsage(sess, tokenUsage, resp, backend.Name)

	// Scan accumulated response against policy rules
	if p.policy != nil && len(responseBody) > 0 {
		if result := p.policy.EvaluateResponseContent(sess.ID, responseBody); result != nil {
			if result.ShouldTerminate {
				terminated := p.terminateSession(sess)
				slog.Warn("policy blocked response", "termination_confirmed", terminated,
					"session_id", sess.ID,
					"violations", len(result.Violations),
				)
				return p.writeBlockedResponse(w, "Streaming response violates security policy", terminated)
			}
			if result.ShouldBlock {
				slog.Warn("streaming response blocked",
					"session_id", sess.ID,
					"violations", len(result.Violations),
				)
				return p.writeBlockedResponse(w, "Streaming response violates security policy", false)
			}
		}
		// Capture response for any flagged session (even if response itself has no violations)
		if p.policy.IsFlagged(sess.ID) {
			p.policy.UpdateLastCaptureWithResponseAndStatus(sess.ID, responseBody, resp.StatusCode)
			// Persist flagged session immediately to survive crashes
			p.persistFlaggedSession(sess, backend.Name)
		}
	}

	// Evaluate tool calls in buffered streaming response
	if p.policy != nil && len(responseBody) > 0 {
		if toolCalls := streamedToolCalls(buffer.Bytes(), isSSE); len(toolCalls) > 0 {
			for _, tc := range toolCalls {
				p.recordToolCall(sess, tc)
			}
			policyToolCalls := proxyToolCallsToPolicyToolCalls(toolCalls)
			if result := p.policy.EvaluateToolCalls(sess.ID, policyToolCalls); result != nil {
				if result.ShouldTerminate {
					return p.writeBlockedResponse(w, "Tool call violates security policy", p.terminateSession(sess))
				}
				if result.ShouldBlock {
					return p.writeBlockedResponse(w, "Tool call violates security policy", false)
				}
			}
		}
	}

	// The complete reply passed policy. Publish before any bytes can reach the client.
	target.finishKV(resp.StatusCode)
	sess.AddBytes(0, int64(len(responseBody)))

	// Capture response for capture-all mode
	if p.captureAll && p.captureBuffer != nil && !p.privateAgent(sess.ID) {
		p.captureBuffer.UpdateLastResponse(sess.ID, responseBody, resp.StatusCode)
		p.recordAssistantTurn(sess, responseBody, backend.Name)
	}

	// Copy response headers and send buffered content
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	target.delivered = writeReply(w, buffer.Bytes(), sess.ID)

	// Flush if supported
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	slog.Debug("buffered streaming response sent",
		"session_id", sess.ID,
		"size", len(responseBody),
		"is_sse", isSSE,
	)

	return resp.StatusCode, int64(len(responseBody))
}

// handleStreamingChunked scans chunks as they arrive with overlap for cross-boundary patterns
// Low latency: chunks are forwarded immediately, stream terminated on detection
func (p *Proxy) handleStreamingChunked(w http.ResponseWriter, resp *http.Response, sess *session.Session, target *requestTarget, isSSE bool, kill <-chan struct{}) (int, int64) {
	backend := target.backend
	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// Get flusher for streaming
	flusher, ok := w.(http.Flusher)
	if !ok {
		slog.Error("response writer does not support flushing", "session_id", sess.ID)
		return resp.StatusCode, 0
	}

	// Create streaming scanner with overlap buffer
	overlapSize := p.config.Policy.Streaming.OverlapSize
	if overlapSize <= 0 {
		overlapSize = 1024
	}
	scanner := p.policy.NewStreamingScanner(sess.ID, min(overlapSize, p.streamBufferLimit()))

	var totalBytes int64
	var chunks []string // For logging and capture
	reply := p.newReplyCollector()
	// Count the reply's tokens however the stream ends: a reply cut short by
	// a block, a kill or the client leaving was still paid for.
	var usage streamUsage
	defer func() { addTokenUsage(sess, usage.Usage(), resp, backend.Name) }()
	buf := make([]byte, streamReadBufSize)

	for {
		n, err := resp.Body.Read(buf)
		// Discard bytes returned by a read that raced with cancellation.
		select {
		case <-kill:
			slog.Warn("streaming aborted: session killed", "session_id", sess.ID)
			return resp.StatusCode, totalBytes
		default:
		}

		if n > 0 {
			chunk := buf[:n]
			totalBytes += int64(n)

			// Scan chunk with overlap buffer for cross-boundary patterns
			if result := scanner.ScanChunk(chunk); result != nil {
				if result.ShouldTerminate {
					// Terminate immediately - send error and close
					p.terminateSession(sess)
					slog.Warn("streaming terminated mid-stream by policy",
						"session_id", sess.ID,
						"violations", len(result.Violations),
						"bytes_sent", totalBytes-int64(n), // Bytes already sent before this chunk
					)
					// Write termination message inline (client already received partial response)
					if _, wErr := w.Write([]byte("\n\n[ELIDA: Stream terminated - security policy violation detected]\n")); wErr != nil {
						slog.Warn("write failed", "session_id", sess.ID, "error", wErr)
					}
					flusher.Flush()
					return resp.StatusCode, totalBytes
				}
				if result.ShouldBlock {
					// Block immediately - send error and close
					slog.Warn("streaming blocked mid-stream by policy",
						"session_id", sess.ID,
						"violations", len(result.Violations),
						"bytes_sent", totalBytes-int64(n),
					)
					if _, wErr := w.Write([]byte("\n\n[ELIDA: Stream blocked - security policy violation detected]\n")); wErr != nil {
						slog.Warn("write failed", "session_id", sess.ID, "error", wErr)
					}
					flusher.Flush()
					return resp.StatusCode, totalBytes
				}
				// Just flagged - continue streaming, will capture at end
			}

			reply.Write(chunk)
			usage.Write(chunk)

			// Store chunk for logging (limit stored chunks)
			maxChunks := p.maxCapturedChunks()
			if len(chunks) < maxChunks {
				chunks = append(chunks, string(chunk))
			} else if len(chunks) == maxChunks {
				slog.Warn("streaming chunk limit reached, further chunks will not be captured",
					"session_id", sess.ID,
					"limit", maxChunks,
					"config_key", "storage.max_captured_chunks",
				)
				chunks = append(chunks, "") // sentinel to prevent repeated warnings
			}

			if isSSE && usage.done {
				target.finishKV(resp.StatusCode)
			}
			if !writeReply(w, chunk, sess.ID) {
				return resp.StatusCode, totalBytes
			}
			flusher.Flush()
		}

		if err != nil {
			target.delivered = err == io.EOF && totalBytes > 0
			if err != io.EOF {
				slog.Error("error reading stream",
					"session_id", sess.ID,
					"error", err,
				)
			}
			break
		}
	}

	// Final scan of overlap buffer
	if result := scanner.Finalize(); result != nil {
		// Log any violations found in final scan
		for _, v := range result.Violations {
			slog.Info("final chunk scan: violation detected",
				"session_id", sess.ID,
				"rule", v.RuleName,
				"severity", v.Severity,
			)
		}
	}

	sess.AddBytes(0, totalBytes)

	p.logStreamingResponse(sess.ID, chunks, isSSE)

	// Reconstruct response once for capture and flagging
	reconstructed := joinChunks(chunks)
	// Blocking tool rules use the buffered path. Flag-only rules can be
	// evaluated after delivery, once the call fragments are available.
	if calls := streamedToolCalls([]byte(reconstructed), isSSE); len(calls) > 0 {
		for _, tc := range calls {
			p.recordToolCall(sess, tc)
		}
		p.policy.EvaluateToolCalls(sess.ID, proxyToolCallsToPolicyToolCalls(calls))
	}

	// Capture response for capture-all mode
	if p.captureAll && p.captureBuffer != nil && !p.privateAgent(sess.ID) {
		p.captureBuffer.UpdateLastResponse(sess.ID, reconstructed, resp.StatusCode)
		p.recordStreamedAssistantTurn(sess, reply, reconstructed, backend.Name)
	}

	// Capture response for flagged sessions
	if p.policy.IsFlagged(sess.ID) {
		p.policy.UpdateLastCaptureWithResponseAndStatus(sess.ID, reconstructed, resp.StatusCode)
		// Persist flagged session immediately to survive crashes
		p.persistFlaggedSession(sess, backend.Name)
	}

	slog.Debug("chunked streaming response complete",
		"session_id", sess.ID,
		"total_bytes", totalBytes,
		"chunks_scanned", len(chunks),
		"is_sse", isSSE,
	)

	return resp.StatusCode, totalBytes
}

// handleStreamingDirect streams directly to client with async scanning
// Used when only flag actions are configured (no latency impact)
func (p *Proxy) handleStreamingDirect(w http.ResponseWriter, resp *http.Response, sess *session.Session, target *requestTarget, isSSE bool, kill <-chan struct{}) (int, int64) {
	backend := target.backend
	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// Get flusher for streaming
	flusher, ok := w.(http.Flusher)
	if !ok {
		slog.Error("response writer does not support flushing", "session_id", sess.ID)
		return resp.StatusCode, 0
	}

	// Buffer for collecting chunks for logging and async scanning
	var chunks []string
	reply := p.newReplyCollector()
	// Count the reply's tokens however the stream ends: a reply cut short by
	// a block, a kill or the client leaving was still paid for.
	var usage streamUsage
	defer func() { addTokenUsage(sess, usage.Usage(), resp, backend.Name) }()
	var totalBytes int64

	// Read and forward chunks
	buf := make([]byte, streamReadBufSize)
	for {
		n, err := resp.Body.Read(buf)
		// Discard bytes returned by a read that raced with cancellation.
		select {
		case <-kill:
			slog.Warn("streaming aborted: session killed", "session_id", sess.ID)
			// Record tool calls on live session before async goroutine
			abortContent := joinChunks(chunks)
			if toolCalls := streamedToolCalls([]byte(abortContent), isSSE); len(toolCalls) > 0 {
				for _, tc := range toolCalls {
					p.recordToolCall(sess, tc)
				}
			}
			abortSnap := sess.Snapshot()
			go p.asyncScanResponse(sess.ID, &abortSnap, backend, chunks, resp.StatusCode)
			return resp.StatusCode, totalBytes
		default:
		}

		if n > 0 {
			totalBytes += int64(n)
			chunk := buf[:n]

			reply.Write(chunk)
			usage.Write(chunk)

			// Store chunk for logging and async scanning (limit stored chunks)
			maxChunks := p.maxCapturedChunks()
			if len(chunks) < maxChunks {
				chunks = append(chunks, string(chunk))
			} else if len(chunks) == maxChunks {
				slog.Warn("streaming chunk limit reached, further chunks will not be captured",
					"session_id", sess.ID,
					"limit", maxChunks,
					"config_key", "storage.max_captured_chunks",
				)
				chunks = append(chunks, "") // sentinel to prevent repeated warnings
			}

			if isSSE && usage.done {
				target.finishKV(resp.StatusCode)
			}
			if !writeReply(w, chunk, sess.ID) {
				return resp.StatusCode, totalBytes
			}
			flusher.Flush()
		}

		if err != nil {
			target.delivered = err == io.EOF && totalBytes > 0
			if err != io.EOF {
				slog.Error("error reading stream",
					"session_id", sess.ID,
					"error", err,
				)
			}
			break
		}
	}

	sess.AddBytes(0, totalBytes)

	p.logStreamingResponse(sess.ID, chunks, isSSE)

	// Reconstruct response once for capture and tool call extraction
	responseContent := joinChunks(chunks)

	// Capture response for capture-all mode
	if p.captureAll && p.captureBuffer != nil && !p.privateAgent(sess.ID) {
		p.captureBuffer.UpdateLastResponse(sess.ID, responseContent, resp.StatusCode)
		p.recordStreamedAssistantTurn(sess, reply, responseContent, backend.Name)
	}

	// Record tool calls on the live session before launching the async goroutine
	// to avoid mutating session state from a detached goroutine
	if toolCalls := streamedToolCalls([]byte(responseContent), isSSE); len(toolCalls) > 0 {
		for _, tc := range toolCalls {
			p.recordToolCall(sess, tc)
		}
	}

	// Async scan for flag-only response rules (no latency impact)
	// Pass session ID and snapshot — not the live session pointer — to avoid
	// accessing a session that may be cleaned up by the manager
	sessionID := sess.ID
	sessSnap := sess.Snapshot()
	go p.asyncScanResponse(sessionID, &sessSnap, backend, chunks, resp.StatusCode)

	return resp.StatusCode, totalBytes
}

// asyncScanResponse scans response content asynchronously for flag-only rules.
// Takes a session ID and snapshot instead of a live session pointer to avoid
// races with session cleanup.
func (p *Proxy) asyncScanResponse(sessionID string, sessSnap *session.Session, backend *router.Backend, chunks []string, statusCode int) {
	if p.policy == nil {
		return
	}

	content := joinChunks(chunks)
	if content == "" {
		return
	}

	if result := p.policy.EvaluateResponseContent(sessionID, content); result != nil {
		for _, v := range result.Violations {
			slog.Info("async response scan: violation detected",
				"session_id", sessionID,
				"rule", v.RuleName,
				"severity", v.Severity,
				"action", v.Action,
			)
		}
	}
	// Evaluate tool calls in async-scanned response. For a session that
	// ended (killed, terminated or timed out) while this scan ran, tool
	// rules are still evaluated and a flagged session still persisted
	// below, like EvaluateResponseContent above, but the calls skip
	// temporal correlation: a late batch must not re-create the ended
	// session's tool correlation state.
	if toolCalls := streamedToolCalls([]byte(content), false); len(toolCalls) > 0 {
		policyToolCalls := proxyToolCallsToPolicyToolCalls(toolCalls)
		evaluate := p.policy.EvaluateToolCalls
		if !p.sessionActive(sessionID, sessSnap) {
			evaluate = p.policy.EvaluateToolCallsUncorrelated
		}
		if result := evaluate(sessionID, policyToolCalls); result != nil {
			for _, v := range result.Violations {
				slog.Info("async tool call scan: violation detected",
					"session_id", sessionID,
					"rule", v.RuleName,
					"severity", v.Severity,
					"action", v.Action,
				)
			}
		}
	}
	// Capture response for flagged sessions (even if response itself has no violations)
	if p.policy.IsFlagged(sessionID) {
		p.policy.UpdateLastCaptureWithResponseAndStatus(sessionID, content, statusCode)
		// Persist flagged session immediately to survive crashes
		p.persistFlaggedSession(sessSnap, backend.Name)
	}
}

// sessionActive reports whether the session INSTANCE the scan was started
// for (sessSnap, the snapshot taken when the response completed) is still
// the active session under sessionID (true when the proxy has no manager).
// The instance is compared by start time, not by ID alone (the runner's
// sameInstance rule): a session that ended without a kill while its
// detached scan was pending can have its ID reused by a new instance, and
// the old instance's late tool calls must not be correlated into the new
// instance's history.
func (p *Proxy) sessionActive(sessionID string, sessSnap *session.Session) bool {
	if p.manager == nil {
		return true
	}
	sess, ok := p.manager.Get(sessionID)
	if !ok || !sess.IsActive() {
		return false
	}
	return sessSnap == nil || sess.StartTime.Equal(sessSnap.StartTime)
}

// logResponse logs a standard response
// proxyToolCallsToPolicyToolCalls converts proxy ToolCallInfo to policy ToolCall
func proxyToolCallsToPolicyToolCalls(toolCalls []ToolCallInfo) []policy.ToolCall {
	result := make([]policy.ToolCall, len(toolCalls))
	for i, tc := range toolCalls {
		result[i] = policy.ToolCall{
			ID:        tc.ID,
			Name:      tc.Name,
			Arguments: tc.Arguments,
		}
	}
	return result
}

// Internal session IDs are already client scoped. A client alias may
// itself begin with ar_ without enrolling all its ordinary traffic.
func governedAgentID(id string) bool {
	if _, raw, scoped := strings.Cut(id, ":"); scoped {
		id = raw
	}
	return strings.HasPrefix(id, session.AgentJobPrefix)
}

func (p *Proxy) privateAgent(id string) bool {
	return p.config != nil && p.config.AgentControls.Mode == "enforce" && governedAgentID(id)
}

// Policy still sees the original call. Keep only bounded labels and a
// session-scoped deduplication ID in a governed session's history.
func (p *Proxy) recordToolCall(s *session.Session, tc ToolCallInfo) {
	if p.privateAgent(s.ID) {
		tc.Arguments = ""
		if tc.Name != "catalog_read" && tc.Name != "draft_create" {
			tc.Name = "unknown"
		}
		if tc.Type != "function" && tc.Type != "tool_use" {
			tc.Type = "unknown"
		}
		if tc.ID != "" {
			tc.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(s.ID+"\x00"+tc.ID)))
		}
	}
	s.RecordToolCallOnce(tc.Name, tc.Type, tc.ID, tc.Arguments)
}

func (p *Proxy) logResponse(sessionID string, body []byte) {
	if p.privateAgent(sessionID) {
		return
	}
	// Truncate for logging if too large
	logBody := string(body)
	if len(logBody) > logTruncateLen {
		logBody = logBody[:logTruncateLen] + "...[truncated]"
	}

	slog.Debug("response",
		"session_id", sessionID,
		"size", len(body),
		"body", logBody,
	)
}

// logStreamingResponse logs an aggregated streaming response
func (p *Proxy) logStreamingResponse(sessionID string, chunks []string, isSSE bool) {
	if p.privateAgent(sessionID) {
		return
	}
	// For SSE, extract meaningful content; for NDJSON, use raw data
	content := joinChunks(chunks)
	if isSSE {
		content = parseSSEContent(content)
	}

	slog.Debug("streaming response complete",
		"session_id", sessionID,
		"chunks", len(chunks),
		"content_preview", truncate(content, logPreviewLen),
	)
}

// parseSSEContent extracts content from SSE format
func parseSSEContent(data string) string {
	var content strings.Builder
	lines := strings.Split(data, "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "data: ") {
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			// For now, just append the data line
			// In future, could parse JSON and extract actual content
			content.WriteString(payload)
		}
	}
	return content.String()
}

// joinChunks reconstructs a full response string from streaming chunks.
func joinChunks(chunks []string) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(c)
	}
	return b.String()
}

// truncate truncates a string to maxLen
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// writeBlockedResponse writes an error response when content is blocked by policy
func (p *Proxy) writeBlockedResponse(w http.ResponseWriter, message string, terminated bool) (int, int64) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Elida-Blocked", "true")

	response := map[string]interface{}{
		"error":   "response_blocked",
		"message": message,
	}
	if terminated {
		response["session_terminated"] = true
		response["message"] = message + " - session terminated"
	}

	body, _ := json.Marshal(response)
	w.WriteHeader(http.StatusForbidden)
	if _, err := w.Write(body); err != nil {
		slog.Warn("write failed", "context", "blocked_response", "error", err)
	}

	return http.StatusForbidden, int64(len(body))
}

// failoverExhaustedMessage is what a client reads when no backend could
// serve its request. It names failover_exhausted so the error can be told
// apart from a provider's own.
const failoverExhaustedMessage = "All backends unavailable (failover_exhausted)"

// statusOverloaded is Anthropic's "overloaded" status, which net/http has no
// name for.
const statusOverloaded = 529

// writeFailoverExhaustedResponse tells the client that failover was
// attempted for this request but no backend could serve it - either the
// retry-depth safety valve tripped, or the failover controller ran out of
// viable candidates (including candidates skipped for having no compatible
// model, see ResolveFailoverModel). Callers use this instead of forwarding
// the last-attempted backend's raw response.
//
// The error is written in clientFormat's own shape with a status that
// format's SDKs retry (an Anthropic overloaded_error with 529, otherwise a
// 503), so the agent's own retry logic applies.
func (p *Proxy) writeFailoverExhaustedResponse(w http.ResponseWriter, clientFormat string) (int, int64) {
	status := http.StatusServiceUnavailable
	var payload any
	switch clientFormat {
	case "anthropic":
		status = statusOverloaded
		payload = map[string]any{
			"type":  "error",
			"error": map[string]string{"type": "overloaded_error", "message": failoverExhaustedMessage},
		}
	case "ollama":
		payload = map[string]string{"error": failoverExhaustedMessage}
	default:
		payload = map[string]any{
			"error": map[string]any{
				"message": failoverExhaustedMessage,
				"type":    "server_error",
				"param":   nil,
				"code":    "failover_exhausted",
			},
		}
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		slog.Warn("write failed", "context", "failover_exhausted_response", "error", err)
	}
	return status, int64(len(body))
}

// detectFailure is DetectFailure with the failover settings applied.
func (p *Proxy) detectFailure(resp *http.Response, err error) FailureType {
	if p.failover != nil {
		return p.failover.DetectFailure(resp, err)
	}
	return DetectFailure(resp, err)
}

// rateLimitedWithRetryAfter reports whether resp is a 429 that tells the
// client how long to wait.
func rateLimitedWithRetryAfter(resp *http.Response) bool {
	return resp != nil && resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Retry-After") != ""
}

func closeResponse(resp *http.Response) {
	if resp != nil {
		_ = resp.Body.Close()
	}
}

// firstByteLimitKey carries failover.first_byte_timeout on a request's
// context.
type firstByteLimitKey struct{}

// withFirstByteLimit returns req limited to wait limit for response headers
// from each backend it is sent to. A limit of 0 leaves req as it is.
func withFirstByteLimit(req *http.Request, limit time.Duration) *http.Request {
	if limit <= 0 {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), firstByteLimitKey{}, limit))
}

// roundTripWithin sends req and gives up with errFirstByteTimeout when the
// backend has sent no response headers within the request's first-byte
// limit. Once headers have arrived the limit is over: the body can take as
// long as it takes.
func roundTripWithin(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
	limit, _ := req.Context().Value(firstByteLimitKey{}).(time.Duration)
	if limit <= 0 {
		return rt.RoundTrip(req)
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(limit, func() { cancel(errFirstByteTimeout) })
	resp, err := rt.RoundTrip(req.WithContext(ctx))
	if !timer.Stop() {
		// The limit passed. Whatever arrived since is on a canceled request.
		closeResponse(resp)
		return nil, fmt.Errorf("%w (%s)", errFirstByteTimeout, limit)
	}
	if err != nil {
		cancel(nil)
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// cancelOnClose releases a response's request context when its body is
// closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel(nil)
	return err
}

// ReverseProxy creates a standard reverse proxy using the default backend
func (p *Proxy) ReverseProxy() *httputil.ReverseProxy {
	defaultBackend := p.router.GetDefaultBackend()
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(defaultBackend.URL)
			pr.Out.Host = defaultBackend.URL.Host
		},
		Transport: defaultBackend.Transport,
	}
}

// failoverRequest returns the request failover starts from: the client's own
// URL and headers, so nothing the primary backend's request added (its base
// path, its injected API key) carries over to a fallback. The body is the
// client's own too when it can be re-read (a pinned session's backend request
// carries the pinned backend's model name), otherwise backendReq's, which
// GetBody re-reads after the failed attempt.
func failoverRequest(backendReq, clientReq *http.Request) *http.Request {
	out := backendReq.Clone(backendReq.Context())
	u := *clientReq.URL
	out.URL = &u
	out.Header = clientReq.Header.Clone()
	if clientReq.GetBody != nil {
		if body, err := clientReq.GetBody(); err == nil {
			out.Body, out.GetBody = body, clientReq.GetBody
		}
	}
	return out
}

// pinnedBackend returns the backend a failed-over session is pinned to and
// the request body addressed to it, when the pin applies to this request.
// A pin to the routed backend itself is dropped: the session is back where
// routing puts it. A pin that cannot serve the request (the backend is gone,
// speaks another API, or has no compatible model) is ignored for the request.
func (p *Proxy) pinnedBackend(sess *session.Session, routed *router.Backend, r *http.Request, body []byte, model string) (*router.Backend, []byte, bool) {
	name := sess.GetPinnedBackend()
	if name == "" {
		return nil, nil, false
	}
	if name == routed.Name {
		sess.SetPinnedBackend("")
		return nil, nil, false
	}
	if p.failover == nil || !p.failover.IsEnabled() {
		return nil, nil, false
	}
	clientFormat := apiFormat(routed.Type)
	chat := isChatRequest(r, clientFormat)
	if other, found := p.router.GetBackend(name); found && apiFormat(other.Type) != clientFormat && !chat {
		// Only the chat call goes to a backend of another API.
		return nil, nil, false
	}
	if !p.canFailOverTo(sess, name, clientFormat, model, int64(len(body)), chat) {
		return nil, nil, false
	}
	pinned, _ := p.router.GetBackend(name)
	if apiFormat(pinned.Type) != clientFormat {
		// Translated when the backend request is built.
		return pinned, body, true
	}
	newModel, _ := ResolveFailoverModel(model, pinned)

	src := r.Clone(r.Context())
	src.Body = io.NopCloser(bytes.NewReader(body))
	var rebuilt *http.Request
	var err error
	if p.agreementMode() == "enforce" && chat {
		rebuilt, err = agreementRetry(src, body, newModel)
	} else {
		rebuilt, err = GetRehydrator(pinned.Type).Rehydrate(sess.Serialize(), src, newModel)
	}
	if err != nil {
		slog.Warn("pinned backend skipped: cannot address the request to it", "session_id", sess.ID, "backend", name, "error", err)
		return nil, nil, false
	}
	pinnedBody, err := io.ReadAll(rebuilt.Body)
	if err != nil {
		return nil, nil, false
	}
	slog.Debug("request sent to the session's pinned backend", "session_id", sess.ID, "routed", routed.Name, "pinned", name)
	return pinned, pinnedBody, true
}

// apiFormat names the wire API a backend type speaks. A backend serves
// requests of another format only through cross-format failover, which
// translates between the Anthropic and OpenAI chat calls (cross_format.go).
func apiFormat(backendType string) string {
	switch backendType {
	case "anthropic", "ollama":
		return backendType
	default:
		return "openai"
	}
}

// nextFailoverResponse retries originalReq on fallback backends until one
// answers without failing, and returns that answer unread together with the
// backend that gave it. ok is false when no fallback could serve the request.
// clientFormat is the API format the client speaks; a fallback of another
// format is used only when cross-format failover allows it, and its reply
// comes back already translated.
func (p *Proxy) nextFailoverResponse(originalReq *http.Request, sess *session.Session, failedBackend *router.Backend, clientFormat string, failureType FailureType, tried []string) (resp *http.Response, backend *router.Backend, ok bool) {
	return p.failOver(originalReq, sess, failedBackend, clientFormat, failureType, tried, failedBackend.Name, failureType)
}

// failOver is nextFailoverResponse, carrying through its retries the
// backend the session left and why.
func (p *Proxy) failOver(originalReq *http.Request, sess *session.Session, failedBackend *router.Backend, clientFormat string, failureType FailureType, tried []string, left string, leftBecause FailureType) (resp *http.Response, backend *router.Backend, ok bool) {
	// The backends that have failed for this request, this one last. The
	// list lives for the request only: a backend that failed for an earlier
	// request of the session is tried again.
	tried = append(tried, failedBackend.Name)
	if len(tried) > maxFailoverRetries {
		slog.Error("failover exhausted max retries",
			"session_id", sess.ID,
			"max_retries", maxFailoverRetries,
			"last_backend", failedBackend.Name,
		)
		return nil, nil, false
	}
	ctx := originalReq.Context()
	if ctx.Err() != nil {
		return nil, nil, false
	}
	chat := isChatRequest(originalReq, clientFormat)

	// Read the model up front: which backends can take over depends on it.
	originalModel, bodySize, err := originalModelAndSize(originalReq)
	if err != nil {
		slog.Error("failed to read original request for failover model resolution",
			"session_id", sess.ID,
			"error", err,
		)
		return nil, nil, false
	}

	// Get next available backend that can serve this request. Backends that
	// cannot are passed over here, before selection, so they are neither
	// contacted nor counted as failed attempts.
	// A request that cannot be translated for a backend of another API is
	// one that backend cannot serve, like any other.
	var body []byte
	translatedFor := map[string]*translate.Request{}
	prepared := map[string]*http.Request{}
	fallbackInfo, err := p.failover.NextFallback(ctx, sess, tried, failureType, func(candidate *Backend) bool {
		if guard, _ := ctx.Value(termsKey{}).(*termsGuard); guard != nil && guard.enforce {
			if candidateBackend, exists := p.router.GetBackend(candidate.Name); exists && candidateBackend.ContextWindow > 0 && sess.EstimatePromptTokens(bodySize) > int64(candidateBackend.ContextWindow) {
				guard.skipped = "destination_limit"
				p.termsFinding(ctx, sess, guard.skipped, "deny")
				return false
			}
		}
		if !p.canFailOverTo(sess, candidate.Name, clientFormat, originalModel, bodySize, chat) {
			return false
		}
		backend, _ := p.router.GetBackend(candidate.Name)
		if apiFormat(backend.Type) == clientFormat {
			if guard, _ := ctx.Value(termsKey{}).(*termsGuard); guard != nil && guard.enforce {
				model, _ := ResolveFailoverModel(originalModel, backend)
				data, readErr := clientBody(originalReq)
				if readErr != nil {
					return false
				}
				candidateReq, buildErr := agreementRetry(originalReq, data, model)
				if buildErr != nil || p.termsDestination(ctx, sess, backend, candidateReq) != "" {
					return false
				}
				prepared[candidate.Name] = candidateReq
			}
			return true
		}
		var skip error
		if body == nil {
			body, skip = clientBody(originalReq)
		}
		var tr *translate.Request
		if skip == nil {
			tr, skip = translateRequest(body, backend, clientFormat)
		}
		if skip != nil {
			slog.Warn("failover skipped backend: the request could not be translated for it",
				"session_id", sess.ID,
				"backend", candidate.Name,
				"error", skip,
			)
			return false
		}
		if guard, _ := ctx.Value(termsKey{}).(*termsGuard); guard != nil && guard.enforce {
			if reason := guard.destination(p, sess, backend, tr.Body); reason != "" {
				guard.skipped = reason
				p.termsFinding(ctx, sess, reason, "deny")
				return false
			}
		}
		translatedFor[candidate.Name] = tr
		return true
	})
	if err != nil {
		slog.Warn("failover failed",
			"session_id", sess.ID,
			"failed_backend", failedBackend.Name,
			"error", err,
		)
		return nil, nil, false
	}

	// Get the actual backend from the router
	fallbackBackend, ok := p.router.GetBackend(fallbackInfo.Name)
	if !ok {
		slog.Error("failover backend not found in router",
			"session_id", sess.ID,
			"backend", fallbackInfo.Name,
		)
		return nil, nil, false
	}

	// Resolve which model to send to the target backend - never send a
	// request the backend can't understand.
	newModel, ok := ResolveFailoverModel(originalModel, fallbackBackend)
	if !ok {
		slog.Error("failover backend has no compatible model",
			"session_id", sess.ID,
			"original_model", originalModel,
			"backend", fallbackBackend.Name,
		)
		return nil, nil, false
	}

	// Get session state for rehydration
	state := sess.Serialize()

	translated := apiFormat(fallbackBackend.Type) != clientFormat
	var newReq *http.Request
	if translated {
		newReq, err = newCrossFormatRequest(originalReq.Context(), translatedFor[fallbackInfo.Name], fallbackBackend, clientFormat, sess, len(body))
		if err != nil {
			slog.Error("failed to address the translated request for failover",
				"session_id", sess.ID,
				"target_backend", fallbackInfo.Name,
				"error", err,
			)
			return nil, nil, false
		}
	} else {
		// Rehydrate the request with full conversation history, carrying
		// the resolved target model
		if ready := prepared[fallbackInfo.Name]; ready != nil {
			newReq = ready
		} else {
			newReq, err = GetRehydrator(fallbackInfo.Type).Rehydrate(state, originalReq, newModel)
		}
		if err != nil {
			slog.Error("failed to rehydrate request for failover",
				"session_id", sess.ID,
				"target_backend", fallbackInfo.Name,
				"error", err,
			)
			return nil, nil, false
		}

		// Address the fallback the way normal forwarding does: under its
		// base path, with its own API key and without ELIDA's own headers.
		// The request it replaces may have been a translated one.
		newReq = newReq.WithContext(withoutCrossFormat(newReq.Context()))
		newReq.URL = router.ForwardURL(fallbackBackend.URL, originalReq.URL)
		newReq.Host = fallbackBackend.URL.Host
		p.prepareBackendHeaders(newReq.Header, fallbackBackend)
	}

	if p.termsDestination(ctx, sess, fallbackBackend, newReq) != "" {
		return nil, nil, false
	}
	if guard, _ := ctx.Value(termsKey{}).(*termsGuard); guard != nil {
		guard.skipped = ""
	}
	slog.Info("executing failover request",
		"session_id", sess.ID,
		"from_backend", failedBackend.Name,
		"to_backend", fallbackInfo.Name,
		"messages", len(state.Messages),
	)

	// Record the backend switch
	sess.RecordBackend(fallbackInfo.Name)

	// Execute request on new backend
	resp, err = p.sendAttempt(fallbackBackend, newReq)
	if err != nil {
		// Failover also failed - check if we should try another
		failureType := p.detectFailure(resp, err)
		if failureType != FailureNone {
			// Try next fallback
			return p.failOver(originalReq, sess, fallbackBackend, clientFormat, failureType, tried, left, leftBecause)
		}
		slog.Error("failover request failed",
			"session_id", sess.ID,
			"backend", fallbackInfo.Name,
			"error", err,
		)
		return nil, nil, false
	}

	// A fallback that responds without a transport error can still fail at
	// the HTTP layer (5xx, or 429 without Retry-After) - the same failure
	// modes DetectFailure already checks for the initial backend and for
	// fallback transport errors above. Forwarding it straight to the client
	// would be inconsistent with how transport errors are handled (they
	// recurse to the next backend); chain to the next fallback instead.
	if failureType := p.detectFailure(resp, nil); failureType != FailureNone {
		_ = resp.Body.Close()
		return p.failOver(originalReq, sess, fallbackBackend, clientFormat, failureType, tried, left, leftBecause)
	}
	// A backend of another API that gave no usable reply is misconfigured,
	// not a place to move the session to.
	if unusableCrossFormatReply(resp) {
		slog.Warn("failover backend of another API gave no usable reply",
			"session_id", sess.ID,
			"backend", fallbackBackend.Name,
			"status", resp.StatusCode,
		)
		_ = resp.Body.Close()
		return p.failOver(originalReq, sess, fallbackBackend, clientFormat, FailureServerError, tried, left, leftBecause)
	}
	// The session stays on the backend that answered: its later requests go
	// straight there.
	sess.SetPinnedBackend(fallbackBackend.Name)
	p.manager.RecordSwitch(sess, session.FailoverEvent{
		Time: time.Now(), From: left, To: fallbackBackend.Name, Reason: leftBecause.String(), Translated: translated,
	})
	return resp, fallbackBackend, true
}

// canFailOverTo reports whether the named backend can serve a request that
// arrived in clientFormat for originalModel with a body of bodyBytes; chat
// says whether it is the chat call. A request is never sent to a backend
// that has no model compatible with the one requested or whose context
// window is smaller than the request. It is sent to a backend that speaks
// another API only translated, which takes the operator's approval, a key
// of the backend's own, and a request that can be translated.
func (p *Proxy) canFailOverTo(sess *session.Session, name, clientFormat, originalModel string, bodyBytes int64, chat bool) bool {
	backend, ok := p.router.GetBackend(name)
	if !ok || (p.kv != nil && p.kv.unavailable(name)) {
		return false
	}
	if format := apiFormat(backend.Type); format != clientFormat {
		if ok, why := p.crossFormatAllowed(backend, clientFormat, chat); !ok {
			slog.Warn("failover skipped backend: "+why,
				"session_id", sess.ID,
				"backend", name,
				"backend_format", format,
				"client_format", clientFormat,
			)
			return false
		}
	}
	if _, ok := ResolveFailoverModel(originalModel, backend); !ok {
		slog.Warn("failover skipped backend: no compatible model",
			"session_id", sess.ID,
			"original_model", originalModel,
			"backend", name,
		)
		return false
	}
	if backend.ContextWindow > 0 {
		if need := sess.EstimatePromptTokens(bodyBytes); need > int64(backend.ContextWindow) {
			slog.Warn("failover skipped backend: request larger than its context window",
				"session_id", sess.ID,
				"backend", name,
				"estimated_tokens", need,
				"context_window", backend.ContextWindow,
			)
			return false
		}
	}
	return true
}

// isHealthEndpoint returns true if the path is a health check endpoint
func isHealthEndpoint(path string) bool {
	return path == "/health" || path == "/healthz" || path == "/ready" || path == "/readyz"
}

// modelListResponse is the OpenAI /v1/models list response shape.
type modelListResponse struct {
	Object string           `json:"object"`
	Data   []modelListEntry `json:"data"`
}

// modelListEntry is a single entry in modelListResponse.Data.
type modelListEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// writeModelList writes the aggregated model list in OpenAI /v1/models
// list format.
func writeModelList(w http.ResponseWriter, models []router.ModelInfo) {
	resp := modelListResponse{
		Object: "list",
		Data:   make([]modelListEntry, len(models)),
	}
	for i, m := range models {
		resp.Data[i] = modelListEntry{ID: m.ID, Object: "model", OwnedBy: m.OwnedBy}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Warn("write failed", "error", err)
	}
}

// authenticateClient authenticates a request against the per-client keys, then
// the shared key. It returns the client's name for a per-client key and "" for
// the shared key. Every configured key is compared against every credential the
// request carries, with no early exit, so the time taken does not say which key
// (or how many) matched.
func (p *Proxy) authenticateClient(r *http.Request) (client string, ok bool) {
	provided := []string{r.Header.Get("X-Elida-API-Key")}
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		provided = append(provided, strings.TrimPrefix(authHeader, "Bearer "))
	}
	for _, k := range p.config.Proxy.Auth.Keys {
		for _, got := range provided {
			if secureCompare(got, k.Key) && !ok {
				client, ok = k.Name, true
			}
		}
	}
	if ok {
		return client, true
	}
	return "", p.validateProxyAuth(r)
}

// validateProxyAuth checks if the request has valid proxy authentication
// Uses constant-time comparison to prevent timing attacks
func (p *Proxy) validateProxyAuth(r *http.Request) bool {
	expectedKey := p.config.Proxy.Auth.APIKey
	if expectedKey == "" {
		return false
	}

	// Check X-Elida-API-Key header (preferred - doesn't conflict with backend auth)
	if secureCompare(r.Header.Get("X-Elida-API-Key"), expectedKey) {
		return true
	}

	// Check Authorization: Bearer <token> (if not already used for backend auth)
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if secureCompare(token, expectedKey) {
			return true
		}
	}

	return false
}

// secureCompare performs constant-time string comparison to prevent timing attacks
func secureCompare(provided, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

// parseTrustedNetworks parses CIDR strings; any invalid entry is an error
// (fail closed at startup rather than silently skipping).
func parseTrustedNetworks(cidrs []string) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", c, err)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

// isTrustedClient reports whether the request's DIRECT peer is inside a
// trusted network. Deliberately ignores X-Forwarded-For / X-Real-IP: those
// headers are client-controlled, and consulting them here would let any
// client spoof its way past auth (feedback #4b security invariant).
func (p *Proxy) isTrustedClient(r *http.Request) bool {
	if len(p.trustedNets) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr // no port component
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range p.trustedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// persistFlaggedSession saves a flagged session to storage immediately
// This ensures forensic data survives crashes
func (p *Proxy) persistFlaggedSession(sess *session.Session, backendName string) {
	if p.storage == nil || p.policy == nil {
		return
	}

	// Only persist if session is flagged
	if !p.policy.IsFlagged(sess.ID) {
		return
	}

	flaggedData := p.policy.GetFlaggedSession(sess.ID)
	if flaggedData == nil {
		return
	}

	// Build session record using Snapshot() for thread-safe field access
	snap := sess.Snapshot()
	record := storage.SessionRecord{
		ID:           snap.ID,
		State:        "flagged",
		StartTime:    snap.StartTime,
		EndTime:      time.Now(),
		DurationMs:   snap.Duration().Milliseconds(),
		RequestCount: snap.RequestCount,
		BytesIn:      snap.BytesIn,
		BytesOut:     snap.BytesOut,
		TokensIn:     snap.TokensIn,
		TokensOut:    snap.TokensOut,
		TokensCached: snap.TokensCached,
		Backend:      backendName,
		ClientAddr:   snap.ClientAddr,

		CacheByBackend: snap.CacheByBackend,
		// Shadow decisions carry no content, so they need no redaction.
		SemanticShadow: storage.SemanticShadowFromSession(snap.SemanticShadow),
		// Shadow correlation matches carry no content either. This is a
		// mid-session save; the session-end save replaces it.
		CorrelationShadow: storage.CorrelationShadowFromSession(snap.CorrelationShadow),
		// The agreement keeps model and tool names with schema digests.
		// The finding carries a reason, action and optional tool digest.
		// Neither includes prompts or tool arguments.
		LastTermsFinding: snap.LastTermsFinding,
		Agreement:        snap.Agreement,
		// Failover records carry only routing metadata and counts.
		FailoverEvents:     snap.FailoverEvents,
		TranslationDropped: snap.TranslationDropped,
	}

	if snap.ResumeCount() > 0 {
		record.Metadata = map[string]string{"resumed": "true"}
	}

	for _, c := range flaggedData.CapturedContent {
		record.CapturedContent = append(record.CapturedContent, storage.CapturedRequest{
			Timestamp:    c.Timestamp,
			Method:       c.Method,
			Path:         c.Path,
			RequestBody:  c.RequestBody,
			ResponseBody: c.ResponseBody,
			StatusCode:   c.StatusCode,
		})
	}

	// In capture-all mode the buffer holds every forwarded request in full;
	// keep the fuller copy of each. This is a mid-session save, so the buffer
	// is read, not emptied.
	if p.captureAll && p.captureBuffer != nil && !p.privateAgent(sess.ID) {
		var all []storage.CapturedRequest
		for _, c := range p.captureBuffer.PeekContent(sess.ID) {
			all = append(all, storage.CapturedRequest{
				Timestamp:    c.Timestamp,
				Method:       c.Method,
				Path:         c.Path,
				RequestBody:  c.RequestBody,
				ResponseBody: c.ResponseBody,
				StatusCode:   c.StatusCode,
			})
		}
		record.CapturedContent = storage.MergeCaptures(all, record.CapturedContent)
	}

	// Add violations
	for _, v := range flaggedData.Violations {
		// As at session end, let SQLite carry the original finding for a
		// reused ID. A retained block has already shed its evidence.
		if !v.ForSessionSave(snap.StartTime) {
			continue
		}
		record.Violations = append(record.Violations, storage.Violation{
			RuleName:      v.RuleName,
			Description:   v.Description,
			Severity:      string(v.Severity),
			MatchedText:   v.MatchedText,
			Action:        v.Action,
			EventCategory: v.EventCategory,
			FrameworkRef:  v.FrameworkRef,
			Frameworks:    v.Frameworks,
			SourceRole:    v.SourceRole,
			// The severity the engine shows while the session is live.
			EffectiveSeverity: string(v.EffectiveSeverity),
			EvidenceOnly:      v.EvidenceOnly,
			EventID:           v.EventID,
			Timestamp:         v.Timestamp,
			// Decision metadata carries no content, so it needs no redaction.
			Semantic: storage.SemanticEvidenceFromPolicy(v.Semantic),
			Anomaly:  v.Anomaly,
			// Match evidence carries no content either.
			Correlation: storage.CorrelationEvidenceFromPolicy(v.Correlation),
		})
	}
	// Per-decision records carry no content, so they need no redaction.
	// Records from before this session instance started (a retained entry's
	// carry-over) are skipped; SaveSession carries them from the stored row.
	record.SemanticDecisions = storage.SemanticDecisionsFromPolicy(flaggedData.SemanticDecisions, snap.StartTime)
	record.SemanticDecisionsDropped = flaggedData.SemanticDecisionsDropped

	// Redact sensitive data before persistence
	if p.redactor != nil {
		for i := range record.CapturedContent {
			record.CapturedContent[i].RequestBody = p.redactor.RedactBody(record.CapturedContent[i].RequestBody)
			record.CapturedContent[i].ResponseBody = p.redactor.RedactBody(record.CapturedContent[i].ResponseBody)
		}
		for i := range record.Violations {
			record.Violations[i].MatchedText = p.redactor.Redact(record.Violations[i].MatchedText)
		}
	}

	// Save to storage (upserts if exists)
	if err := p.storage.SaveSession(record); err != nil {
		slog.Error("failed to persist flagged session", "session_id", sess.ID, "error", err)
	} else {
		slog.Debug("persisted flagged session", "session_id", sess.ID, "violations", len(record.Violations))
	}
}

// extractScannableMessages parses a chat request and returns individual messages to scan
// with role/index attribution. System content is hash-cached: each distinct piece is scanned
// once per session. That covers the Anthropic top-level "system" field, OpenAI-style
// role "system" messages, and requests that carry both, as Claude Code's do.
// Returns nil for non-chat requests (caller should fallback).
//
// This is the policy engine's view only. The semantic assessor gets its own
// view from extractSemanticMessages.
func extractScannableMessages(body []byte, sess *session.Session, trustedTagRegexs []*regexp.Regexp, allowlistedTools ...[]string) []policy.MessageToScan {
	var req struct {
		System   any `json:"system"` // Anthropic top-level system prompt (string or content blocks)
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"` // Can be string or array of content blocks
		} `json:"messages"`
	}

	if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) == 0 {
		return nil // Not a chat request, fallback to full body
	}

	// Check if request contains only allowlisted tool usage — skip scanning if so
	var allowed []string
	if len(allowlistedTools) > 0 {
		allowed = allowlistedTools[0]
	}
	if len(allowed) > 0 && containsOnlyAllowlistedTools(req.Messages, allowed) {
		slog.Debug("skipping content scan — allowlisted tools only", "session_id", sess.ID)
		return nil
	}

	var messages []policy.MessageToScan

	// The primary system prompt is the top-level system field, or the first
	// role "system" message when there is none. Only the primary prompt can
	// "change"; further role "system" entries are additions to the list.
	primaryClaimed := false

	// Handle Anthropic top-level system field (scan once, then skip via hash cache)
	if req.System != nil {
		systemContent := extractMessageContent(req.System)
		if systemContent != "" {
			primaryClaimed = true
			if len(trustedTagRegexs) > 0 {
				systemContent = stripTrustedTags(systemContent, trustedTagRegexs)
			}
			if msg := systemMessageIfNew(systemContent, sess, -1, true); msg != nil {
				messages = append(messages, *msg)
			}
		}
	}

	for i, msg := range req.Messages {
		content := extractMessageContent(msg.Content)
		if content == "" {
			continue
		}

		// Strip content within trusted tags before scanning
		if len(trustedTagRegexs) > 0 {
			content = stripTrustedTags(content, trustedTagRegexs)
		}

		if msg.Role == "system" {
			if m := systemMessageIfNew(content, sess, i, !primaryClaimed); m != nil {
				messages = append(messages, *m)
			}
			primaryClaimed = true
		} else {
			messages = append(messages, policy.MessageToScan{
				Role:    msg.Role,
				Index:   i,
				Content: content,
			})
		}
	}

	return messages
}

// extractSemanticMessages parses a chat request into the semantic assessor's
// view: one entry per non-system message with its text (trusted tags
// stripped, as in the policy view), followed directly by one role "tool"
// entry carrying the message's Anthropic tool_result content, in message
// order. Returns nil for a non-chat request.
//
// It differs from the policy view on purpose:
//   - policy.trust.allowlisted_tools is ignored. The allowlist suppresses
//     regex false positives on known tool output; semantic detection exists
//     to score exactly that untrusted output, so an allowlisted Read result
//     is still assessed.
//   - System prompts are omitted (they are trusted and never assessed), so
//     the policy engine's system-prompt hash cache is not touched.
//   - Trusted tags are not stripped from tool results: tool output is
//     untrusted, and a trusted tag inside it must not hide content.
//
// SkippedBlocks records content blocks that could not be rendered as text
// (images, documents, nested non-text blocks), so the assessment of that
// entry is never recorded as complete.
func extractSemanticMessages(body []byte, trustedTagRegexs []*regexp.Regexp) []policy.MessageToScan {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) == 0 {
		return nil
	}

	var out []policy.MessageToScan
	for i, msg := range req.Messages {
		if msg.Role == "system" {
			continue
		}
		// A message whose blocks are all images or documents still gets an
		// entry, with empty content, so its skipped blocks are counted as an
		// unsupported_block gap rather than silently never analyzed.
		content := extractMessageContent(msg.Content)
		if skipped := unsupportedMessageBlocks(msg.Content); content != "" || skipped > 0 {
			if content != "" && len(trustedTagRegexs) > 0 {
				content = stripTrustedTags(content, trustedTagRegexs)
			}
			out = append(out, policy.MessageToScan{
				Role:          msg.Role,
				Index:         i,
				Content:       content,
				SkippedBlocks: skipped,
			})
		}
		if tr, skipped := extractToolResultContent(msg.Content); tr != "" || skipped > 0 {
			out = append(out, policy.MessageToScan{
				Role:          "tool",
				Index:         i,
				Content:       tr,
				SkippedBlocks: skipped,
			})
		}
	}
	return out
}

// unsupportedMessageBlocks counts a message's top-level content blocks that
// carry neither text nor a tool_result (images, documents, and so on): content
// the assessor never sees.
func unsupportedMessageBlocks(content any) int {
	blocks, ok := content.([]any)
	if !ok {
		return 0
	}
	n := 0
	for _, block := range blocks {
		m, ok := block.(map[string]any)
		if !ok {
			n++
			continue
		}
		switch m["type"] {
		case "text", "tool_result", "tool_use":
			// text is rendered; tool_result is its own entry; tool_use is a
			// call the model made, not content to analyze.
		default:
			n++
		}
	}
	return n
}

// extractToolResultContent returns the text of every Anthropic tool_result
// block in a message's content, joined like extractMessageContent joins text
// blocks, and how many blocks inside those tool_results were not text. A
// tool_result's content is either a string or an array of blocks, of which
// only {type: "text"} blocks carry text.
func extractToolResultContent(content any) (text string, skipped int) {
	blocks, ok := content.([]any)
	if !ok {
		return "", 0
	}
	var result strings.Builder
	for _, block := range blocks {
		m, ok := block.(map[string]any)
		if !ok || m["type"] != "tool_result" {
			continue
		}
		switch c := m["content"].(type) {
		case nil:
		case string:
			if c != "" {
				result.WriteString(c)
				result.WriteString(" ")
			}
		case []any:
			for _, inner := range c {
				im, ok := inner.(map[string]any)
				if !ok || im["type"] != "text" {
					skipped++
					continue
				}
				if t, ok := im["text"].(string); ok && t != "" {
					result.WriteString(t)
					result.WriteString(" ")
				}
			}
		default:
			skipped++
		}
	}
	return result.String(), skipped
}

// runSemanticAssessment calls the assessor with a recovered panic.
//
// The assessor touches a model, a worker pool and a queue. None of that may
// ever take down a proxied request: a failure to analyze is a coverage gap.
// The panic value is not logged: it could quote request content.
func (p *Proxy) runSemanticAssessment(ctx context.Context, sess *session.Session, messages []policy.MessageToScan) (protect bool) {
	defer func() {
		if r := recover(); r != nil {
			protect = false
			slog.Error("semantic assessment panicked; request continues unanalyzed",
				"session_id", sess.ID,
				"panic_type", fmt.Sprintf("%T", r),
			)
		}
	}()
	// The request ID makes decision IDs stable per request. The proxy has no
	// request ID of its own, so a fresh one is minted here; unlike the
	// session's request counter it cannot collide between two concurrent
	// requests on one session, and it needs no session lock.
	return p.semantic.AssessRequest(ctx, sess, uuid.New().String(), messages)
}

// applyRiskLadder applies the session's current risk-ladder action: block
// (and terminate, which the ladder also treats as block) writes the 403
// risk_threshold_exceeded response and reports blocked; throttle sleeps for
// the ladder's delay unless alreadyThrottled (this request already slept
// once) and reports throttled. It is the one ladder enforcement path, used
// before the request is processed and again after an inline semantic
// finding.
func (p *Proxy) applyRiskLadder(w http.ResponseWriter, sess *session.Session, alreadyThrottled bool) (blocked, throttled bool) {
	if p.policy.ShouldBlockByRisk(sess.ID) {
		slog.Warn("request blocked by risk ladder",
			"session_id", sess.ID,
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		if _, err := w.Write([]byte(`{"error":"risk_threshold_exceeded","message":"Session risk score too high"}`)); err != nil {
			slog.Warn("write failed", "session_id", sess.ID, "error", err)
		}
		return true, alreadyThrottled
	}
	if shouldThrottle, delayMs := p.policy.ShouldThrottle(sess.ID); shouldThrottle {
		if alreadyThrottled {
			return false, true
		}
		slog.Info("request throttled by risk ladder",
			"session_id", sess.ID,
			"delay_ms", delayMs,
		)
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
		return false, true
	}
	return false, alreadyThrottled
}

// systemMessageIfNew returns a MessageToScan for system content the session
// has not scanned before, and nil for content it has.
//
// primary marks the session's main system prompt. A primary prompt whose hash
// differs from the previous one and is new to the session is logged as
// changed. Returning to a prompt already scanned is not: a subagent that
// shares its parent's session ID alternates with it on every request.
func systemMessageIfNew(content string, sess *session.Session, index int, primary bool) *policy.MessageToScan {
	hash := hashContent(content)

	previous := ""
	if primary {
		previous = sess.GetSystemPromptHash()
		if previous != hash {
			sess.SetSystemPromptHash(hash)
		}
	}

	if !sess.MarkSystemContentSeen(hash) {
		// Already scanned in this session — skip.
		return nil
	}

	switch {
	case primary && previous != "" && previous != hash:
		sess.RecordSystemPromptChange()
		slog.Warn("system prompt changed mid-session", "session_id", sess.ID, "old_hash", previous[:16], "new_hash", hash[:16])
	case primary:
		slog.Debug("cached system prompt hash", "session_id", sess.ID, "hash", hash[:16])
	}
	return &policy.MessageToScan{Role: "system", Index: index, Content: content}
}

// containsOnlyAllowlistedTools checks if the most recent assistant message only uses allowlisted tools.
// If any tool_use block references a non-allowlisted tool, returns false.
func containsOnlyAllowlistedTools(messages []struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}, allowlisted []string) bool {
	allowSet := make(map[string]bool, len(allowlisted))
	for _, t := range allowlisted {
		allowSet[strings.ToLower(t)] = true
	}

	// Check the last assistant message for tool_use blocks
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		blocks, ok := messages[i].Content.([]any)
		if !ok {
			return false
		}
		hasToolUse := false
		for _, block := range blocks {
			m, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if m["type"] == "tool_use" {
				hasToolUse = true
				name, _ := m["name"].(string)
				if !allowSet[strings.ToLower(name)] {
					return false
				}
			}
		}
		return hasToolUse // Only check the most recent assistant message
	}
	return false
}

// extractMessageContent extracts text from message content (handles string or content blocks)
func extractMessageContent(content any) string {
	if s, ok := content.(string); ok {
		return s
	}

	// Array of content blocks (Anthropic/OpenAI vision format)
	if blocks, ok := content.([]any); ok {
		var result strings.Builder
		for _, block := range blocks {
			if m, ok := block.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					result.WriteString(text)
					result.WriteString(" ")
				}
			}
		}
		return result.String()
	}

	return ""
}

// extractModelFromBody extracts the "model" field from a JSON request body
func extractModelFromBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var req struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &req) == nil {
		return req.Model
	}
	return ""
}

// hashContent returns a SHA256 hash of the content
func hashContent(content string) string {
	h := sha256.Sum256([]byte(content))
	return fmt.Sprintf("%x", h)
}

// extractTrustedTagContent extracts the content from within trusted XML-style tags
// using pre-compiled regexes with capture groups. This is separate from the stripping
// regexes (which have no capture groups) used by the policy engine.
func extractTrustedTagContent(content string, extractRegexs []*regexp.Regexp) []string {
	var extracted []string
	for _, re := range extractRegexs {
		matches := re.FindAllStringSubmatch(content, -1)
		for _, match := range matches {
			if len(match) > 1 && match[1] != "" {
				extracted = append(extracted, match[1])
			}
		}
	}
	return extracted
}

// instructionBlocks reports whether an instruction integrity result stops the
// request. Audit mode records the finding and enforces nothing, as it does for
// policy rules.
func instructionBlocks(result instruction.ScanResult, auditMode bool) bool {
	return result.ShouldBlock && !auditMode
}

// extractInstructionFiles parses the request body and extracts instruction files
// from trusted tag content in the system prompt and user messages.
func (p *Proxy) extractInstructionFiles(body []byte) []*instruction.InstructionFile {
	var req struct {
		System   any `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil
	}

	cfg := p.config.Policy.InstructionIntegrity
	var files []*instruction.InstructionFile

	// Check system prompt
	if req.System != nil {
		systemContent := extractMessageContent(req.System)
		if systemContent != "" {
			for _, tagContent := range extractTrustedTagContent(systemContent, p.trustedTagExtractRegexs) {
				files = append(files, instruction.ExtractAll(tagContent, cfg.ShapeDetection, cfg.ShapeConfidenceThreshold)...)
			}
		}
	}

	// Check user messages
	for _, msg := range req.Messages {
		if msg.Role != "user" {
			continue
		}
		content := extractMessageContent(msg.Content)
		if content == "" {
			continue
		}
		for _, tagContent := range extractTrustedTagContent(content, p.trustedTagExtractRegexs) {
			files = append(files, instruction.ExtractAll(tagContent, cfg.ShapeDetection, cfg.ShapeConfidenceThreshold)...)
		}
	}

	return files
}

// stripTrustedTags removes content within trusted XML-style tags using
// pre-compiled regex patterns. For example, with trustedTags=["system-reminder"],
// it removes: <system-reminder>...any content...</system-reminder>
// This prevents false positives from scanning trusted system content.
func stripTrustedTags(content string, compiledRegexes []*regexp.Regexp) string {
	if len(compiledRegexes) == 0 {
		return content
	}

	result := content
	for _, re := range compiledRegexes {
		result = re.ReplaceAllString(result, "")
	}

	return result
}

// violationFrameworks returns a violation's framework tags: its own, or its
// rule's. A check returns its violations before the engine records them, so
// a violation acted on at once may not carry its rule's tags yet.
func (p *Proxy) violationFrameworks(v policy.Violation) []string {
	if len(v.Frameworks) > 0 || p.policy == nil {
		return v.Frameworks
	}
	return p.policy.RuleFrameworks(v.RuleName)
}

// Only the named HTTP authentication path may construct a reporter's
// client:execution namespace, including on shared-key and trusted paths.
func (p *Proxy) reservedOutcomeID(id string) bool {
	if len(p.config.Control.OutcomeReporters) == 0 {
		return false
	}
	client, _, ok := strings.Cut(id, ":")
	if ok {
		for _, reporter := range p.config.Control.OutcomeReporters {
			if reporter.Client == client {
				return true
			}
		}
	}
	return false
}
