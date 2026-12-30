package session

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// State represents the current state of a session
type State int

const (
	Active State = iota
	Completed
	Killed
	TimedOut
)

func (s State) String() string {
	switch s {
	case Active:
		return "active"
	case Completed:
		return "completed"
	case Killed:
		return "killed"
	case TimedOut:
		return "timeout"
	default:
		return "unknown"
	}
}

// Session represents an agent session
type Session struct {
	persistMu sync.Mutex
	saved     *sessionData
	// Only the copy serving a live upgrade sets this flag (under persistMu).
	// Subsequent HTTP requests inherit the durable IsWebSocket flag.
	webSocketRequest bool

	// Live only. Never copied into sessionData, snapshots or durable history.
	enforcedAgreement        string
	agentIncarnation         string
	agentEpoch               uint64
	agentPriorNodes          int
	agentChat, agentAttached bool
	agentPending             *agentDelivery
	agentClose               func(string)

	// Immutable after registration. A frozen ending keeps its own link across resume.
	a2aLink *A2ALink

	LastTermsFinding *TermsFinding `json:"last_terms_finding,omitempty"`
	Agreement        *Agreement    `json:"agreement,omitempty"`
	mu               sync.RWMutex

	ID           string            `json:"id"`
	State        State             `json:"state"`
	StartTime    time.Time         `json:"start_time"`
	LastActivity time.Time         `json:"last_activity"`
	EndTime      *time.Time        `json:"end_time,omitempty"`
	RequestCount int               `json:"request_count"`
	BytesIn      int64             `json:"bytes_in"`
	BytesOut     int64             `json:"bytes_out"`
	Backend      string            `json:"backend"`
	ClientAddr   string            `json:"client_addr"`
	Metadata     map[string]string `json:"metadata,omitempty"`

	// Track all backends used and request count per backend
	BackendsUsed map[string]int `json:"backends_used,omitempty"`

	// Terminated sessions cannot be resumed (for malicious agents)
	Terminated bool `json:"terminated,omitempty"`

	// The effective block at kill time, including any per-kill override.
	// Resume clears it. Older records may use the manager's default.
	KillBlockMode     KillBlockMode `json:"kill_block_mode,omitempty"`
	KillBlockDuration time.Duration `json:"kill_block_duration,omitempty"`

	// Hash of the session's most recent primary system prompt (the top-level
	// `system` field, or the first role "system" message when there is none).
	// Only tells "the prompt changed" from "the prompt is the same"; whether
	// content still needs scanning is seenSystemHashes' question.
	SystemPromptHash string `json:"-"` // Not persisted, session-local cache

	// SystemPromptChanges counts how many times the session's primary system
	// prompt changed to one it had not scanned before. A change is often
	// legitimate (a deployment, a new agent) and sometimes the only trace of a
	// caller rewriting the rules mid-session.
	SystemPromptChanges int `json:"system_prompt_changes,omitempty"`

	// seenSystemHashes holds the hash of every piece of system content the
	// policy engine has already scanned in this session. One session carries
	// several at once: a top-level prompt, role "system" entries in the
	// message list, and a different prompt for each subagent sharing the ID.
	// Not persisted; bounded by maxSeenSystemHashes.
	seenSystemHashes map[string]struct{}

	// WebSocket session fields
	IsWebSocket  bool  `json:"is_websocket,omitempty"`
	FrameCount   int64 `json:"frame_count,omitempty"`
	TextFrames   int64 `json:"text_frames,omitempty"`
	BinaryFrames int64 `json:"binary_frames,omitempty"`

	// For rate limiting - track recent request times
	RequestTimes []time.Time `json:"-"`

	// For kill signaling
	killChan    chan struct{}
	stopKill    func()   // idempotent closer when Redis shares the signal across copies
	resumeCount uint64   // each resume invalidates approvals for the previous kill
	killReport  *Session // only while a memory-backed kill is being reported

	// Token tracking (for LLM API usage)
	TokensIn  int64 `json:"tokens_in"`
	TokensOut int64 `json:"tokens_out"`
	// TokensCached is the part of TokensIn the provider served from its
	// prompt cache.
	TokensCached   int64                 `json:"tokens_cached"`
	CacheByBackend map[string]CacheStats `json:"cache_by_backend,omitempty"`

	// Tool/function call tracking
	ToolCalls      int            `json:"tool_calls"`
	ToolCallCounts map[string]int `json:"tool_call_counts,omitempty"` // Per-tool counts

	// Tool call history (who called what)
	ToolCallHistory []ToolCallRecord `json:"tool_call_history,omitempty"`

	// seenToolCallIDs holds the call IDs RecordToolCallOnce has counted.
	// Bounded by maxSeenToolCallIDs.
	seenToolCallIDs map[string]struct{}

	// Shadow-mode semantic decisions, newest first, capped at
	// MaxSemanticShadow. Never contributes to risk.
	SemanticShadow []SemanticShadow `json:"semantic_shadow,omitempty"`
	// SemanticShadowDropped counts the shadow decisions discarded because the
	// list was at MaxSemanticShadow. It is the only trace of what was lost.
	SemanticShadowDropped int `json:"semantic_shadow_dropped,omitempty"`

	// Shadow-mode correlation matches, newest first, capped at
	// MaxCorrelationShadow. Calibration data only: never a violation,
	// never risk.
	CorrelationShadow []CorrelationShadow `json:"correlation_shadow,omitempty"`
	// CorrelationShadowDropped counts the shadow correlation matches discarded
	// because the list was at MaxCorrelationShadow.
	CorrelationShadowDropped int `json:"correlation_shadow_dropped,omitempty"`

	// Conversation history for failover/replay
	Messages []Message `json:"messages,omitempty"`

	// Transcript is the conversation as the dashboard shows it: each user
	// message as it first arrives and each assistant reply, newest last,
	// capped at MaxTranscriptEntries entries of MaxTranscriptEntryRunes. It is
	// display-only and deliberately separate from Messages: failover rebuilds
	// the upstream request from Messages, and a truncated transcript without
	// tool results must never be replayed to a backend. Content is stored as
	// sent and redacted when served. Never sent to Redis or history.
	Transcript   []Message `json:"transcript,omitempty"`
	SystemPrompt string    `json:"system_prompt,omitempty"`

	// Backends that have failed for this session: a record for operators.
	// Failover does not exclude a backend because it is listed here.
	FailedBackends []string `json:"failed_backends,omitempty"`

	// PromptSampleTokens and PromptSampleBytes are the prompt tokens the
	// provider counted for the session's latest reply and the size of the
	// request body they were counted from. Together they size the next
	// request when failover checks it against a backend's context window.
	PromptSampleTokens int64 `json:"-"`
	PromptSampleBytes  int64 `json:"-"`

	// PinnedBackend is the backend this session failed over to. While it is
	// set the session's requests go straight there, not to the routed
	// backend. Empty when the session is on its routed backend.
	PinnedBackend string `json:"pinned_backend,omitempty"`

	// FailoverEvents records each time the session moved to another
	// backend, oldest first.
	FailoverEvents []FailoverEvent `json:"failover_events,omitempty"`
	// TranslationDropped counts what was left out of the session's requests
	// and replies when they were translated for a backend of another API:
	// "thinking", "cache_control" and so on.
	TranslationDropped map[string]int `json:"translation_dropped,omitempty"`
}

// ToolCallRecord tracks a single tool/function call
type ToolCallRecord struct {
	Timestamp time.Time      `json:"timestamp"`
	ToolName  string         `json:"tool_name"`
	ToolType  string         `json:"tool_type,omitempty"` // "function", "code_interpreter", etc.
	RequestID string         `json:"request_id,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Result    string         `json:"result,omitempty"`
}

// MaxSemanticShadow caps the per-session shadow-decision list.
//
// Shadow mode exists to gather calibration data, not to keep a complete
// history: fifty newest entries is enough to see how a session scored
// without letting a long-running session grow without bound.
const MaxSemanticShadow = 50

// SemanticShadow is one shadow-mode semantic decision, retained for
// calibration review.
//
// It carries probabilities, locations and model identity, never the window
// text. Raw content is persisted only under the existing capture and
// redaction policy, and threshold selection does not need it.
type SemanticShadow struct {
	Timestamp        time.Time `json:"timestamp"`
	DecisionID       string    `json:"decision_id"`
	Signal           string    `json:"signal"`
	Probability      float64   `json:"probability"`
	AuxProbability   float64   `json:"aux_probability,omitempty"`
	Vetoed           bool      `json:"vetoed,omitempty"`
	SourceRole       string    `json:"source_role"`
	MessageIndex     int       `json:"message_index"`
	Transform        string    `json:"transform,omitempty"`
	TransformDepth   int       `json:"transform_depth,omitempty"`
	WindowStartByte  int       `json:"window_start_byte"`
	WindowEndByte    int       `json:"window_end_byte"`
	Model            string    `json:"model"`
	ModelVersion     string    `json:"model_version"`
	ModelChecksum    string    `json:"model_checksum,omitempty"`
	ThresholdSet     string    `json:"threshold_set"`
	ExecutionMode    string    `json:"execution_mode"`   // "inline" or "async"
	ProtectionScope  string    `json:"protection_scope"` // see decision.ProtectionScope
	CoverageComplete bool      `json:"coverage_complete"`
	LatencyMs        int64     `json:"latency_ms"`
}

// MaxCorrelationShadow caps the per-session shadow correlation list, as
// MaxSemanticShadow caps the shadow decision list.
const MaxCorrelationShadow = 50

// CorrelationShadow is one temporal-correlation match over shadow-mode
// semantic decisions. It is calibration data: it records what a correlation
// rule would have matched had the decisions been recorded as violations,
// and it is never a violation. EventIDs are the contributing DecisionIDs
// (see SemanticShadow) recorded under this session ID while this session
// instance was bound to the semantic runner: a session that reuses an
// ended session's ID starts with empty shadow correlation state. It carries
// identifiers, categories and times, never content.
type CorrelationShadow struct {
	Timestamp time.Time `json:"timestamp"`
	MatchID   string    `json:"match_id"`
	Rule      string    `json:"rule"`
	Shape     string    `json:"shape"`
	Severity  string    `json:"severity"`
	// Mode is the matched rule's configured mode (audit or enforce). In
	// shadow it is informational: a shadow match never moves risk.
	Mode       string    `json:"mode"`
	EventIDs   []string  `json:"event_ids"`
	Categories []string  `json:"categories"`
	FirstEvent time.Time `json:"first_event"`
	LastEvent  time.Time `json:"last_event"`
}

func (c CorrelationShadow) clone() CorrelationShadow {
	c.EventIDs = append([]string(nil), c.EventIDs...)
	c.Categories = append([]string(nil), c.Categories...)
	return c
}

// Message represents a single message in the conversation history
type Message struct {
	Role      string    `json:"role"` // "user", "assistant", "system"
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
	Backend   string    `json:"backend,omitempty"` // which backend generated this
}

// SessionState is a serializable snapshot of session state for failover
type SessionState struct {
	ID             string            `json:"id"`
	StartTime      time.Time         `json:"start_time"`
	Messages       []Message         `json:"messages"`
	ToolCalls      []ToolCallRecord  `json:"tool_calls"`
	SystemPrompt   string            `json:"system_prompt,omitempty"`
	TokensIn       int64             `json:"tokens_in"`
	TokensOut      int64             `json:"tokens_out"`
	TokensCached   int64             `json:"tokens_cached"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CurrentBackend string            `json:"current_backend"`
	FailedBackends []string          `json:"failed_backends,omitempty"`
}

// NewSession creates a new session with the given ID
func NewSession(id, backend, clientAddr string) *Session {
	now := time.Now()
	return &Session{
		ID:           id,
		State:        Active,
		StartTime:    now,
		LastActivity: now,
		Backend:      backend,
		ClientAddr:   clientAddr,
		Metadata:     make(map[string]string),
		BackendsUsed: make(map[string]int),
		killChan:     make(chan struct{}),
	}
}

// Touch updates the last activity time and increments request count
func (s *Session) Touch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.LastActivity = now
	s.RequestCount++

	// Track request time for rate limiting (keep last 2 minutes)
	s.RequestTimes = append(s.RequestTimes, now)
	cutoff := now.Add(-2 * time.Minute)
	for len(s.RequestTimes) > 0 && s.RequestTimes[0].Before(cutoff) {
		s.RequestTimes = s.RequestTimes[1:]
	}
}

// GetRequestTimes returns a copy of recent request times
func (s *Session) GetRequestTimes() []time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]time.Time, len(s.RequestTimes))
	copy(result, s.RequestTimes)
	return result
}

// AddBytes adds bytes to the session counters
func (s *Session) AddBytes(in, out int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.BytesIn += in
	s.BytesOut += out
}

// TouchAndRecord atomically updates activity time, adds request bytes,
// and records the backend — all under a single lock acquisition.
// This prevents concurrent requests from observing inconsistent state
// between individual Touch/AddBytes/RecordBackend calls.
func (s *Session) TouchAndRecord(bytesIn int64, backend string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchAndRecordLocked(bytesIn, backend)
}

// RecordAgentBootstrap counts only the admitted first chat. Two independent
// inference challenges may be approved, but only one may start the session.
func (s *Session) RecordAgentBootstrap(bytesIn int64, backend string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.RequestCount != 0 || s.agentAttached || s.State != Active {
		return false
	}
	s.touchAndRecordLocked(bytesIn, backend)
	return true
}

func (s *Session) touchAndRecordLocked(bytesIn int64, backend string) {
	now := time.Now()
	s.LastActivity = now
	s.RequestCount++

	// Track request time for rate limiting (keep last 2 minutes)
	s.RequestTimes = append(s.RequestTimes, now)
	cutoff := now.Add(-2 * time.Minute)
	for len(s.RequestTimes) > 0 && s.RequestTimes[0].Before(cutoff) {
		s.RequestTimes = s.RequestTimes[1:]
	}

	s.BytesIn += bytesIn

	if s.BackendsUsed == nil {
		s.BackendsUsed = make(map[string]int)
	}
	s.BackendsUsed[backend]++
	s.Backend = backend
}

// AddTokens adds token counts to the session
func (s *Session) AddTokens(in, out int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TokensIn += in
	s.TokensOut += out
}

// AddCachedTokens records how many of the prompt tokens already added were
// served from the provider's prompt cache.
func (s *Session) AddCachedTokens(cached int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TokensCached += cached
}

// SetPromptSample records what the provider counted for one request: its
// prompt tokens (cached ones included) and the size of the request body they
// were counted from. EstimatePromptTokens sizes later requests from it.
func (s *Session) SetPromptSample(tokens, bodyBytes int64) {
	if tokens <= 0 || bodyBytes <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PromptSampleTokens, s.PromptSampleBytes = tokens, bodyBytes
}

// fallbackBytesPerToken sizes a request before any provider has counted one
// for the session.
const fallbackBytesPerToken = 4

// EstimatePromptTokens estimates how many prompt tokens a request body of
// bodyBytes is, from the tokens-per-byte the provider last reported for this
// session, or from the body's length alone when it has reported none.
func (s *Session) EstimatePromptTokens(bodyBytes int64) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.PromptSampleTokens > 0 && s.PromptSampleBytes > 0 {
		return int64(float64(bodyBytes) * float64(s.PromptSampleTokens) / float64(s.PromptSampleBytes))
	}
	return bodyBytes / fallbackBytesPerToken
}

// GetTokens returns current token counts
func (s *Session) GetTokens() (in, out int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.TokensIn, s.TokensOut
}

// maxSeenToolCallIDs bounds the per-session set of counted call IDs. Past it
// the set starts over, so a call re-sent after that many newer ones could be
// counted twice; a session that long has far outlived the counts' precision.
const maxSeenToolCallIDs = 4096

// RecordToolCallOnce records a call the proxy saw on the wire, identified by
// the provider's call ID (tool_use id, tool_calls id). Every request re-sends
// the conversation, so the same call arrives in the response that makes it
// and again in each later request: a call whose ID was already recorded is
// skipped, and false is returned. A call without an ID cannot be matched and
// is always recorded.
func (s *Session) RecordToolCallOnce(toolName, toolType, callID, argsJSON string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if callID != "" {
		if _, seen := s.seenToolCallIDs[callID]; seen {
			return false
		}
		if s.seenToolCallIDs == nil || len(s.seenToolCallIDs) >= maxSeenToolCallIDs {
			s.seenToolCallIDs = make(map[string]struct{})
		}
		s.seenToolCallIDs[callID] = struct{}{}
	}
	s.recordToolCallLocked(toolName, toolType, callID, argsJSON)
	return true
}

// RecordToolCall records a tool/function call unconditionally.
func (s *Session) RecordToolCall(toolName, toolType, requestID, argsJSON string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordToolCallLocked(toolName, toolType, requestID, argsJSON)
}

func (s *Session) recordToolCallLocked(toolName, toolType, requestID, argsJSON string) {
	s.ToolCalls++

	if s.ToolCallCounts == nil {
		s.ToolCallCounts = make(map[string]int)
	}
	s.ToolCallCounts[toolName]++

	// Parse arguments JSON into map for structured access
	var args map[string]any
	if argsJSON != "" {
		_ = json.Unmarshal([]byte(argsJSON), &args)
	}

	// Keep history (limited to avoid memory bloat)
	record := ToolCallRecord{
		Timestamp: time.Now(),
		ToolName:  toolName,
		ToolType:  toolType,
		RequestID: requestID,
		Arguments: args,
	}
	s.ToolCallHistory = append(s.ToolCallHistory, record)
	if len(s.ToolCallHistory) > maxToolCallHistory {
		s.ToolCallHistory = s.ToolCallHistory[1:]
	}
}

// GetToolCalls returns total tool call count
func (s *Session) GetToolCalls() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ToolCalls
}

// GetToolFanout returns the number of distinct tools used
func (s *Session) GetToolFanout() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.ToolCallCounts)
}

// GetToolCallCounts returns a copy of per-tool call counts
func (s *Session) GetToolCallCounts() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]int, len(s.ToolCallCounts))
	for k, v := range s.ToolCallCounts {
		result[k] = v
	}
	return result
}

// GetToolCallHistory returns a copy of the tool call history
func (s *Session) GetToolCallHistory() []ToolCallRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]ToolCallRecord, len(s.ToolCallHistory))
	copy(result, s.ToolCallHistory)
	return result
}

// RecordSemanticShadow prepends a shadow decision, newest first, and drops
// the oldest beyond MaxSemanticShadow.
func (s *Session) RecordSemanticShadow(sh SemanticShadow) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := len(s.SemanticShadow) + 1
	if n > MaxSemanticShadow {
		n = MaxSemanticShadow
		s.SemanticShadowDropped++
	}
	out := make([]SemanticShadow, n)
	out[0] = sh
	copy(out[1:], s.SemanticShadow)
	s.SemanticShadow = out
	s.updateReportShadowsLocked()
}

// GetSemanticShadow returns a copy of the shadow list, newest first.
func (s *Session) GetSemanticShadow() []SemanticShadow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.SemanticShadow == nil {
		return nil
	}
	out := make([]SemanticShadow, len(s.SemanticShadow))
	copy(out, s.SemanticShadow)
	return out
}

// RecordCorrelationShadow prepends a shadow correlation match, newest
// first, and drops the oldest beyond MaxCorrelationShadow. The entry is
// deep-copied, so the caller keeps its slices.
func (s *Session) RecordCorrelationShadow(cs CorrelationShadow) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := len(s.CorrelationShadow) + 1
	if n > MaxCorrelationShadow {
		n = MaxCorrelationShadow
		s.CorrelationShadowDropped++
	}
	out := make([]CorrelationShadow, n)
	out[0] = cs.clone()
	copy(out[1:], s.CorrelationShadow)
	s.CorrelationShadow = out
	s.updateReportShadowsLocked()
}

// GetCorrelationShadow returns a deep copy of the shadow correlation list,
// newest first.
func (s *Session) GetCorrelationShadow() []CorrelationShadow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneCorrelationShadow(s.CorrelationShadow)
}

// cloneCorrelationShadow deep-copies a correlation_shadow list. The caller
// holds the session lock.
func cloneCorrelationShadow(in []CorrelationShadow) []CorrelationShadow {
	if in == nil {
		return nil
	}
	out := make([]CorrelationShadow, len(in))
	for i, c := range in {
		out[i] = c.clone()
	}
	return out
}

// maxSeenSystemHashes bounds seenSystemHashes, which is filled from
// client-supplied content. A session that exceeds it starts the set again,
// at the cost of scanning its current system content one more time.
const maxSeenSystemHashes = 4096

// MarkSystemContentSeen records hash as scanned and reports whether this is
// the first time the session has seen it.
func (s *Session) MarkSystemContentSeen(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, seen := s.seenSystemHashes[hash]; seen {
		return false
	}
	if s.seenSystemHashes == nil || len(s.seenSystemHashes) >= maxSeenSystemHashes {
		s.seenSystemHashes = make(map[string]struct{})
	}
	s.seenSystemHashes[hash] = struct{}{}
	return true
}

// GetSystemPromptHash returns the cached system prompt hash
func (s *Session) GetSystemPromptHash() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.SystemPromptHash
}

// SetSystemPromptHash sets the cached system prompt hash
func (s *Session) SetSystemPromptHash(hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SystemPromptHash = hash
}

// RecordSystemPromptChange counts one change of the primary system prompt.
func (s *Session) RecordSystemPromptChange() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SystemPromptChanges++
}

// FrameType represents the type of WebSocket frame
type FrameType int

const (
	FrameText FrameType = iota
	FrameBinary
)

// FrameDirection represents the direction of a WebSocket frame
type FrameDirection int

const (
	FrameInbound FrameDirection = iota
	FrameOutbound
)

// AddFrame records a WebSocket frame and updates byte counters
func (s *Session) AddFrame(frameType FrameType, size int64, direction FrameDirection) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.FrameCount++
	s.LastActivity = time.Now()

	switch frameType {
	case FrameText:
		s.TextFrames++
	case FrameBinary:
		s.BinaryFrames++
	}

	switch direction {
	case FrameInbound:
		s.BytesIn += size
	case FrameOutbound:
		s.BytesOut += size
	}
}

// SetWebSocket marks this session as a WebSocket session
func (s *Session) SetWebSocket() {
	s.persistMu.Lock()
	s.webSocketRequest = true
	s.mu.Lock()
	s.IsWebSocket = true
	revoke := s.retireAgentLocked()
	s.mu.Unlock()
	s.persistMu.Unlock()
	if revoke != nil {
		revoke("websocket")
	}
}

// RecordBackend tracks which backend was used for a request
func (s *Session) RecordBackend(backend string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.BackendsUsed == nil {
		s.BackendsUsed = make(map[string]int)
	}
	s.BackendsUsed[backend]++
	// Also update the Backend field to show the last used backend
	s.Backend = backend
}

// GetBackendsUsed returns a copy of the backends used map
func (s *Session) GetBackendsUsed() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]int, len(s.BackendsUsed))
	for k, v := range s.BackendsUsed {
		result[k] = v
	}
	return result
}

// SetState updates the session state
func (s *Session) SetState(state State) {
	s.mu.Lock()
	defer s.unlockLifecycle(state.String())
	s.State = state
	if state != Active {
		now := time.Now()
		s.EndTime = &now
	}
}

// timeOutIfIdle ends an active session that has been idle for longer than
// timeout and reports whether it did. The idle check and the state change
// are one step under the session lock, so activity recorded by touchIfActive
// either keeps the session alive or finds it already ended, never both.
func (s *Session) timeOutIfIdle(timeout time.Duration) bool {
	s.mu.Lock()
	defer s.unlockLifecycle("timeout")
	if s.State != Active || time.Since(s.LastActivity) <= timeout {
		return false
	}
	now := time.Now()
	s.State = TimedOut
	s.EndTime = &now
	return true
}

// touchIfActive restarts the idle clock of an active session and reports
// whether the session is active. It does not count a request; Touch and
// TouchAndRecord do that once the request is under way.
func (s *Session) touchIfActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.State != Active {
		return false
	}
	s.LastActivity = time.Now()
	return true
}

// GetState returns the current session state
func (s *Session) GetState() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.State
}

// MatchesOutcome checks whether the stored ending still identifies one
// unambiguous run. Administrative termination can move the end time.
func (s *Session) MatchesOutcome(start time.Time) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.State != Active && s.StartTime.Equal(start) && s.Metadata["resumed"] != "true"
}

// IsActive returns true if the session is still active
func (s *Session) IsActive() bool {
	return s.GetState() == Active
}

// Kill signals the session to terminate (can be resumed later)
func (s *Session) Kill() {
	s.killWith(nil)
}

// killWith kills an active session, recording the block the kill asked for
// (nil: the configured one) in the same step, so no reader sees the session
// killed without it.
func (s *Session) killWith(kb *KillBlockConfig) {
	s.mu.Lock()
	defer s.unlockLifecycle("killed")
	s.killLocked(kb)
}

// Freeze the ending before unlocking a live session. A concurrent resume
// can otherwise change its generation and clear EndTime before reportEnd.
func (s *Session) killForReport(kb *KillBlockConfig) *Session {
	s.mu.Lock()
	defer s.unlockLifecycle("killed")
	s.killLocked(kb)
	ended := s.snapshotLocked()
	s.killReport = &ended
	return &ended
}

// updateReportShadowsLocked copies shadow evidence accepted before Unbind into the pending kill report.
func (s *Session) updateReportShadowsLocked() {
	if report := s.killReport; report != nil {
		report.mu.Lock()
		report.CorrelationShadow, report.CorrelationShadowDropped = s.CorrelationShadow, s.CorrelationShadowDropped
		report.SemanticShadow, report.SemanticShadowDropped = s.SemanticShadow, s.SemanticShadowDropped
		report.mu.Unlock()
	}
}

func (s *Session) finishKillReport(report *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killReport == report {
		s.killReport = nil
	}
}

func (s *Session) killLocked(kb *KillBlockConfig) {
	if s.State == Active {
		s.State = Killed
		now := time.Now()
		s.EndTime = &now
		if kb != nil {
			s.KillBlockMode, s.KillBlockDuration = kb.Mode, kb.Duration
		}
		s.signalKill()
	}
}

// signalKill runs with the session locked.
func (s *Session) signalKill() {
	if s.stopKill != nil {
		s.stopKill()
		return
	}
	select {
	case <-s.killChan:
	default:
		close(s.killChan)
	}
}

// Terminate permanently kills the session (cannot be resumed)
// Use this for malicious or runaway agents
func (s *Session) Terminate() {
	s.terminateWith(KillBlockConfig{})
}

func (s *Session) terminateWith(fallback KillBlockConfig) {
	s.mu.Lock()
	defer s.unlockLifecycle("terminated")
	if s.State == Active || s.State == Killed {
		s.State = Killed
		s.Terminated = true
		// Upgrading a prior kill must keep its original block.
		if s.KillBlockMode == "" {
			s.KillBlockMode, s.KillBlockDuration = fallback.Mode, fallback.Duration
		}
		now := time.Now()
		s.EndTime = &now
		s.signalKill()
	}
}

// IsTerminated returns true if the session was permanently terminated
func (s *Session) IsTerminated() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Terminated
}

// ResumeCount distinguishes successive lifetimes that share a start time.
// The same counter is persisted and compared by the Redis session store.
func (s *Session) ResumeCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resumeCount
}

// Resume reactivates a killed session, allowing new requests
// Returns false if session is terminated (cannot be resumed)
func (s *Session) Resume() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeLocked()
}

func (s *Session) resumeLocked() bool {
	if s.Terminated {
		return false // Cannot resume terminated sessions
	}
	if s.State == Killed {
		// Resume preserves StartTime. Delayed reports from the first ending
		// cannot be distinguished from reports after a later kill.
		if s.Metadata == nil {
			s.Metadata = make(map[string]string)
		}
		s.Metadata["resumed"] = "true"
		s.killReport = nil
		s.resumeCount++
		s.a2aLink = nil
		s.State = Active
		s.EndTime = nil
		s.KillBlockMode, s.KillBlockDuration = "", 0
		s.LastActivity = time.Now()
		// Create new kill channel for future kill operations
		s.killChan = make(chan struct{})
		s.stopKill = nil
		return true
	}
	return false
}

// lifecycle is the part of a session that only the manager's lifecycle
// methods (Kill, Resume, Terminate, Complete, timeout) change.
type lifecycle struct {
	State             State
	EndTime           *time.Time
	Terminated        bool
	ResumeCount       uint64
	KillBlockMode     KillBlockMode
	KillBlockDuration time.Duration
}

func (s *Session) lifecycleState() lifecycle {
	s.mu.RLock()
	defer s.mu.RUnlock()
	l := lifecycle{State: s.State, Terminated: s.Terminated, ResumeCount: s.resumeCount, KillBlockMode: s.KillBlockMode, KillBlockDuration: s.KillBlockDuration}
	if s.EndTime != nil {
		t := *s.EndTime
		l.EndTime = &t
	}
	return l
}

// KillChan returns the channel that's closed when the session is killed
func (s *Session) KillChan() <-chan struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.killChan
}

// Duration returns how long the session has been running
func (s *Session) Duration() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.EndTime != nil {
		return s.EndTime.Sub(s.StartTime)
	}
	return time.Since(s.StartTime)
}

// IdleTime returns how long since the last activity
func (s *Session) IdleTime() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return time.Since(s.LastActivity)
}

// SetMetadata sets a metadata key-value pair
func (s *Session) SetMetadata(key, value string) {
	s.mu.Lock()
	var revoke func(string)
	if key == "client" && s.Metadata[key] != value {
		revoke = s.retireAgentLocked()
	}
	s.Metadata[key] = value
	s.mu.Unlock()
	if revoke != nil {
		revoke("client_changed")
	}
}

// MaxUserAgentLen caps the stored User-Agent: the header is caller-controlled.
const MaxUserAgentLen = 200

// ObserveUserAgent records the client software a session's requests claim to
// come from. The first non-empty value is kept as metadata "user_agent"; a
// later request that sends a different one sets "user_agent_changed" to
// "true" and leaves the first value in place. The value is self-asserted by
// the caller, so it labels a session and is never an identity.
func (s *Session) ObserveUserAgent(raw string) {
	ua := sanitizeUserAgent(raw)
	if ua == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	first, seen := s.Metadata["user_agent"]
	switch {
	case !seen:
		s.Metadata["user_agent"] = ua
	case first != ua:
		s.Metadata["user_agent_changed"] = "true"
	}
}

// sanitizeUserAgent drops control characters and truncates to MaxUserAgentLen
// bytes on a rune boundary.
func sanitizeUserAgent(raw string) string {
	b := make([]rune, 0, len(raw))
	n := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			continue
		}
		n += utf8.RuneLen(r)
		if n > MaxUserAgentLen {
			break
		}
		b = append(b, r)
	}
	return string(b)
}

// MaxTranscriptEntries caps Session.Transcript; the oldest entries go first.
const MaxTranscriptEntries = 100

// MaxTranscriptEntryRunes caps one transcript entry's content.
const MaxTranscriptEntryRunes = 4000

// AppendTranscript adds a conversation entry for display. Empty content and
// a repeat of the newest entry (a retried request) are ignored.
func (s *Session) AppendTranscript(role, content, backend string) {
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	if r := []rune(content); len(r) > MaxTranscriptEntryRunes {
		content = string(r[:MaxTranscriptEntryRunes]) + "…"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.Transcript); n > 0 && s.Transcript[n-1].Role == role && s.Transcript[n-1].Content == content {
		return
	}
	s.Transcript = append(s.Transcript, Message{Role: role, Content: content, Timestamp: time.Now(), Backend: backend})
	if over := len(s.Transcript) - MaxTranscriptEntries; over > 0 {
		s.Transcript = append([]Message(nil), s.Transcript[over:]...)
	}
}

// RecordMessage adds a message to the conversation history
func (s *Session) RecordMessage(role, content, backend string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	msg := Message{
		Role:      role,
		Content:   content,
		Timestamp: time.Now(),
		Backend:   backend,
	}

	s.Messages = append(s.Messages, msg)

	// Keep last 100 messages to avoid memory bloat
	if len(s.Messages) > 100 {
		s.Messages = s.Messages[1:]
	}
}

// SetSystemPrompt sets the system prompt for the session
func (s *Session) SetSystemPrompt(prompt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SystemPrompt = prompt
}

// GetMessages returns a copy of the conversation history
func (s *Session) GetMessages() []Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Message, len(s.Messages))
	copy(result, s.Messages)
	return result
}

// AddFailedBackend records a backend that failed for this session
func (s *Session) AddFailedBackend(backend string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if already recorded
	for _, b := range s.FailedBackends {
		if b == backend {
			return
		}
	}
	s.FailedBackends = append(s.FailedBackends, backend)
}

// GetPinnedBackend returns the backend the session is pinned to, or "".
func (s *Session) GetPinnedBackend() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.PinnedBackend
}

// FailoverEvent is one move of a session from a failed backend to another.
type FailoverEvent struct {
	Time   time.Time `json:"time"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	Reason string    `json:"reason"`
	// Translated is true when To speaks another API than the client, so the
	// session's requests and replies are translated from here on.
	Translated bool `json:"translated"`
}

// MaxFailoverEvents bounds the failover record of one session; the oldest
// events are dropped first.
const MaxFailoverEvents = 50

// AddFailoverEvent records a move to another backend.
func (s *Session) AddFailoverEvent(ev FailoverEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.FailoverEvents = append(s.FailoverEvents, ev)
	if extra := len(s.FailoverEvents) - MaxFailoverEvents; extra > 0 {
		s.FailoverEvents = slices.Clone(s.FailoverEvents[extra:])
	}
}

// AddTranslationDropped adds to the count of what translation left out.
func (s *Session) AddTranslationDropped(dropped map[string]int) {
	if len(dropped) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.TranslationDropped == nil {
		s.TranslationDropped = make(map[string]int, len(dropped))
	}
	for kind, n := range dropped {
		s.TranslationDropped[kind] += n
	}
}

// SetPinnedBackend pins the session to a backend; "" removes the pin.
func (s *Session) SetPinnedBackend(backend string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PinnedBackend = backend
}

// GetFailedBackends returns the list of failed backends
func (s *Session) GetFailedBackends() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]string, len(s.FailedBackends))
	copy(result, s.FailedBackends)
	return result
}

// Serialize creates a serializable snapshot of session state for failover
func (s *Session) Serialize() *SessionState {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Copy messages
	messages := make([]Message, len(s.Messages))
	copy(messages, s.Messages)

	toolCalls := make([]ToolCallRecord, len(s.ToolCallHistory))
	copy(toolCalls, s.ToolCallHistory)

	// Copy metadata
	metadata := make(map[string]string, len(s.Metadata))
	for k, v := range s.Metadata {
		metadata[k] = v
	}

	failedBackends := make([]string, len(s.FailedBackends))
	copy(failedBackends, s.FailedBackends)

	return &SessionState{
		ID:             s.ID,
		StartTime:      s.StartTime,
		Messages:       messages,
		ToolCalls:      toolCalls,
		SystemPrompt:   s.SystemPrompt,
		TokensIn:       s.TokensIn,
		TokensOut:      s.TokensOut,
		TokensCached:   s.TokensCached,
		Metadata:       metadata,
		CurrentBackend: s.Backend,
		FailedBackends: failedBackends,
	}
}

// Snapshot returns a copy of the session for safe reading.
// Note: Returns a new Session with a fresh zero-value mutex, not copying s.mu.
func (s *Session) Snapshot() Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

//nolint:govet // mutex field is zero-initialized, not copied from source
func (s *Session) snapshotLocked() Session {
	snap := Session{
		a2aLink:      s.a2aLink,
		resumeCount:  s.resumeCount,
		ID:           s.ID,
		State:        s.State,
		StartTime:    s.StartTime,
		LastActivity: s.LastActivity,
		EndTime:      s.EndTime,
		RequestCount: s.RequestCount,
		BytesIn:      s.BytesIn,
		BytesOut:     s.BytesOut,
		Backend:      s.Backend,
		ClientAddr:   s.ClientAddr,
		Metadata:     make(map[string]string, len(s.Metadata)),
		BackendsUsed: make(map[string]int, len(s.BackendsUsed)),
		IsWebSocket:  s.IsWebSocket,
		FrameCount:   s.FrameCount,
		TextFrames:   s.TextFrames,
		BinaryFrames: s.BinaryFrames,
		TokensIn:     s.TokensIn,
		TokensOut:    s.TokensOut,
		TokensCached: s.TokensCached,
		ToolCalls:    s.ToolCalls,
	}
	// Snapshots are read-only; a closed killChan prevents nil-channel blocks
	snap.killChan = make(chan struct{})
	snap.CacheByBackend = maps.Clone(s.CacheByBackend)
	close(snap.killChan)
	for k, v := range s.Metadata {
		snap.Metadata[k] = v
	}
	for k, v := range s.BackendsUsed {
		snap.BackendsUsed[k] = v
	}
	if s.ToolCallCounts != nil {
		snap.ToolCallCounts = make(map[string]int, len(s.ToolCallCounts))
		for k, v := range s.ToolCallCounts {
			snap.ToolCallCounts[k] = v
		}
	}
	if s.ToolCallHistory != nil {
		snap.ToolCallHistory = make([]ToolCallRecord, len(s.ToolCallHistory))
		copy(snap.ToolCallHistory, s.ToolCallHistory)
	}
	if s.Transcript != nil {
		snap.Transcript = make([]Message, len(s.Transcript))
		copy(snap.Transcript, s.Transcript)
	}
	if s.SemanticShadow != nil {
		snap.SemanticShadow = make([]SemanticShadow, len(s.SemanticShadow))
		copy(snap.SemanticShadow, s.SemanticShadow)
	}
	snap.CorrelationShadow = cloneCorrelationShadow(s.CorrelationShadow)
	snap.SemanticShadowDropped = s.SemanticShadowDropped
	snap.CorrelationShadowDropped = s.CorrelationShadowDropped
	snap.SystemPromptChanges = s.SystemPromptChanges
	if s.Messages != nil {
		snap.Messages = make([]Message, len(s.Messages))
		copy(snap.Messages, s.Messages)
	}
	snap.SystemPrompt = s.SystemPrompt
	if s.FailedBackends != nil {
		snap.FailedBackends = make([]string, len(s.FailedBackends))
		copy(snap.FailedBackends, s.FailedBackends)
	}
	snap.PinnedBackend = s.PinnedBackend
	snap.LastTermsFinding = s.LastTermsFinding.clone()
	snap.Agreement = s.Agreement.clone()
	snap.FailoverEvents = slices.Clone(s.FailoverEvents)
	snap.TranslationDropped = maps.Clone(s.TranslationDropped)
	return snap
}
