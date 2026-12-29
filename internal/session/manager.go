package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// SessionEndCallback is called when a session ends (before cleanup)
type SessionEndCallback func(sess *Session)

// KillBlockMode defines how long killed sessions stay blocked
type KillBlockMode string

const (
	KillBlockDuration        KillBlockMode = "duration"
	KillBlockUntilHourChange KillBlockMode = "until_hour_change"
	KillBlockPermanent       KillBlockMode = "permanent"
)

// KillBlockConfig configures kill block behavior
type KillBlockConfig struct {
	Mode     KillBlockMode
	Duration time.Duration
}

// Manager handles session lifecycle, timeouts, and cleanup
type Manager struct {
	agentRuns    *AgentRuns
	termsLocks   [256]sync.Mutex
	observeTerms atomic.Bool
	live         atomic.Pointer[LiveFeed]
	liveOnce     sync.Once
	store        Store
	timeout      time.Duration

	// Cleanup interval for expired sessions
	cleanupInterval time.Duration
	// How long to keep completed sessions before deletion
	retentionPeriod time.Duration

	// Kill block configuration
	killBlockConfig KillBlockConfig

	// How long a killed session can be resumed before auto-terminating
	// Default: 30 minutes. Set to 0 to disable auto-termination.
	killResumeTimeout time.Duration

	// Callback for when sessions end (for persistence)
	onSessionEnd SessionEndCallback
	admitSession func() bool

	// Mutex for session lifecycle operations (check-and-delete atomicity)
	sessionMu sync.Mutex

	// Map client IPs to session IDs for IP-based session tracking
	clientSessions   map[string]string
	clientSessionsMu sync.RWMutex

	// Periodic write-back of in-flight request sessions (Redis only). Zero
	// disables it. Set before Run.
	persistInterval time.Duration
	inflightMu      sync.Mutex
	inflight        map[*Session]struct{}
	// inflightIDs counts in-flight requests per session ID, under every
	// store. With a persist interval the idle-timeout check skips a session
	// this process is serving: under a copying store the stored LastActivity
	// lags the live copy's. Without one, a session that times out while a
	// request is in flight has its end reported when that request finishes.
	inflightIDs map[string]int
	// ends holds, per session ID, how far reporting that session's end has
	// got, so the end callback runs once each time a session ends: when it
	// ends, not again when cleanup removes it. Guarded by inflightMu, so a
	// timeout that decides to wait for a request and that request's end
	// cannot miss each other. The marks are per process, like the callback's
	// own state.
	ends map[string]endMark
}

// endMark is the end-reporting state of one end of one session. The start
// time distinguishes reused IDs. The resume count orders successive kills even
// when the clock repeats. Termination can move the end within one generation.
type endMark struct {
	start   time.Time
	resumes uint64
	end     time.Time
	waiting bool      // timed out with a request in flight; not reported yet
	at      time.Time // when the mark was set, for dropping stale marks
}

func (mk endMark) reportedFor(other endMark) bool {
	// An active resume has no end yet and cannot suppress its termination.
	return !mk.waiting && !mk.end.IsZero() && mk.start.Equal(other.start) &&
		mk.resumes == other.resumes && mk.end.Equal(other.end)
}

func endMarkOf(sess *Session) endMark {
	l := sess.lifecycleState()
	mk := endMark{start: sess.StartTime, resumes: l.ResumeCount}
	if l.EndTime != nil {
		mk.end = *l.EndTime
	}
	return mk
}

// NewManager creates a new session manager with default kill block settings
func NewManager(store Store, timeout time.Duration) *Manager {
	return NewManagerWithKillBlock(store, timeout, KillBlockConfig{
		Mode:     KillBlockUntilHourChange,
		Duration: 30 * time.Minute,
	})
}

// NewManagerWithKillBlock creates a new session manager with custom kill block settings
func NewManagerWithKillBlock(store Store, timeout time.Duration, killBlock KillBlockConfig) *Manager {
	return &Manager{
		store:             store,
		timeout:           timeout,
		cleanupInterval:   30 * time.Second,
		retentionPeriod:   5 * time.Minute,
		killBlockConfig:   killBlock,
		killResumeTimeout: 30 * time.Minute, // Default: 30 min to resume before auto-terminate
		clientSessions:    make(map[string]string),
	}
}

// SetKillResumeTimeout sets how long a killed session can be resumed
// before it auto-terminates. Set to 0 to disable auto-termination.
func (m *Manager) SetKillResumeTimeout(d time.Duration) {
	m.killResumeTimeout = d
}

// SetSessionEndCallback sets a callback to be called when sessions end
func (m *Manager) SetSessionEndCallback(cb SessionEndCallback) {
	m.onSessionEnd = cb
}

// GetSessionEndCallback returns the current session end callback
func (m *Manager) GetSessionEndCallback() SessionEndCallback {
	return m.onSessionEnd
}

// Run starts the session manager's background tasks
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(m.cleanupInterval)
	defer ticker.Stop()

	var persistC <-chan time.Time
	if m.persistInterval > 0 {
		pt := time.NewTicker(m.persistInterval)
		defer pt.Stop()
		persistC = pt.C
	}

	for {
		select {
		case <-ctx.Done():
			slog.Info("session manager stopping")
			return
		case <-ticker.C:
			if m.agentRuns != nil {
				m.agentRuns.expireJobs()
			}
			m.checkTimeouts()
			m.cleanup()
		case <-persistC:
			m.persistInflight()
		}
	}
}

// DefaultRedisPersistInterval is how often in-flight request sessions are
// written back under the Redis store, bounding what a crash mid-request
// loses.
const DefaultRedisPersistInterval = 5 * time.Minute

// SetPersistInterval sets the in-flight write-back interval; 0 disables it.
// Call before Run.
func (m *Manager) SetPersistInterval(d time.Duration) {
	m.persistInterval = d
}

// TrackRequest registers a session a request is working on so the periodic
// persist can write its accumulated state while the request is still running
// (an in-flight request's state is otherwise only in this process). The
// returned func ends the request: it unregisters the session and writes it
// back with Persist. Defer it for the life of the request. Only the request
// goroutine's own copy is tracked: List returns fresh copies under Redis, so
// re-writing those would persist nothing.
//
// If the session timed out while requests were in flight, the end of the
// last of them reports the session's end (see checkTimeouts).
func (m *Manager) TrackRequest(sess *Session) (end func()) {
	if sess == nil {
		return func() {}
	}
	resumes := sess.ResumeCount()
	m.inflightMu.Lock()
	// A different replica may have resumed this session. Both HTTP and
	// WebSocket requests pass here before a content rule can stop them.
	if resumes > 0 {
		m.noteResumeLocked(sess, resumes)
	}
	if m.persistInterval > 0 {
		if m.inflight == nil {
			m.inflight = make(map[*Session]struct{})
		}
		m.inflight[sess] = struct{}{}
	}
	if m.inflightIDs == nil {
		m.inflightIDs = make(map[string]int)
	}
	m.inflightIDs[sess.ID]++
	m.live.Load().publish(sess.ID, LiveEvent{Type: "session_activity"})
	m.inflightMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.inflightMu.Lock()
			delete(m.inflight, sess)
			endWaiting := false
			if m.inflightIDs[sess.ID]--; m.inflightIDs[sess.ID] <= 0 {
				delete(m.inflightIDs, sess.ID)
				endWaiting = m.ends[sess.ID].waiting
			}
			m.inflightMu.Unlock()
			m.Persist(sess)
			if endWaiting {
				m.reportWaitingEnd(sess.ID)
			}
		})
	}
}

// reportEnd runs the session-end callback for sess, unless it already ran
// for this end of the session, and reports whether this call was the one
// that reported it. Every path that ends or removes a session goes through
// here, so a session is saved and exported once, when it ends. The callback
// is not safe to repeat: it drains the session's captured content, so a
// second run replaces the saved record with one that has lost it.
func (m *Manager) reportEnd(sess *Session) bool {
	end := endMarkOf(sess)
	m.inflightMu.Lock()
	if mk, ok := m.ends[sess.ID]; ok && mk.reportedFor(end) {
		m.inflightMu.Unlock()
		return false
	}
	m.markEndLocked(sess, end, false)
	m.inflightMu.Unlock()

	m.live.Load().publish(sess.ID, LiveEvent{Type: "session_ended"})
	if m.onSessionEnd != nil {
		m.onSessionEnd(sess)
	}
	return true
}

// IsCurrentEnd checks the generation being scored without store I/O. A
// permanent termination can move the end time of an already reported kill
// without starting another generation or running another end callback.
func (m *Manager) IsCurrentEnd(id string, start time.Time, resumes uint64) bool {
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	mark, ok := m.ends[id]
	return ok && !mark.waiting && !mark.end.IsZero() && mark.start.Equal(start) && mark.resumes == resumes
}

// endReported reports whether sess's current end has been reported.
func (m *Manager) endReported(sess *Session) bool {
	end := endMarkOf(sess)
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	mk, ok := m.ends[sess.ID]
	return ok && mk.reportedFor(end)
}

// keepEndReported re-marks sess as reported after its end time moved
// (terminating a killed session restarts its retention period), so the end
// already reported is not reported again.
func (m *Manager) keepEndReported(sess *Session) {
	end := endMarkOf(sess)
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	m.markEndLocked(sess, end, false)
}

// markEndLocked records sess's end as reported, or as waiting on a request.
// The caller holds inflightMu.
func (m *Manager) markEndLocked(sess *Session, end endMark, waiting bool) {
	if m.ends == nil {
		m.ends = make(map[string]endMark)
	}
	// The original kill still gets its callback, but a slow notification
	// must not roll back a newer report or its pending timeout.
	if cur, ok := m.ends[sess.ID]; ok && (cur.start.After(end.start) ||
		(cur.start.Equal(end.start) && cur.resumes > end.resumes)) {
		return
	}
	end.waiting, end.at = waiting, time.Now()
	m.ends[sess.ID] = end
}

// waitForInflight leaves sess's end to the request this process is still
// serving for it, and reports whether there is one.
func (m *Manager) waitForInflight(sess *Session) bool {
	end := endMarkOf(sess)
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	if m.inflightIDs[sess.ID] == 0 {
		return false
	}
	m.markEndLocked(sess, end, true)
	return true
}

// reportWaitingEnd reports the end of the stored session under id if it is
// still waiting on a request; the last in-flight request for the ID calls it
// as it finishes. It does nothing if cleanup or a reuse of the ID reported
// the session in the meantime.
func (m *Manager) reportWaitingEnd(id string) {
	cur, ok := m.store.Get(id)
	if !ok {
		return
	}
	end := endMarkOf(cur)
	m.inflightMu.Lock()
	mk, ok := m.ends[id]
	if !ok || !mk.waiting || !mk.start.Equal(end.start) || mk.resumes != end.resumes {
		m.inflightMu.Unlock()
		return
	}
	m.markEndLocked(cur, end, false)
	m.inflightMu.Unlock()

	m.live.Load().publish(cur.ID, LiveEvent{Type: "session_ended"})
	if m.onSessionEnd != nil {
		m.onSessionEnd(cur)
	}
}

// forgetEnd drops sess's end mark once the session has left the store.
func (m *Manager) forgetEnd(sess *Session) {
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	if mk, ok := m.ends[sess.ID]; ok && mk.start.Equal(sess.StartTime) {
		delete(m.ends, sess.ID)
	}
}

// dropEndMarksBefore removes marks set before cutoff whose session is no
// longer in the store. Cleanup forgets a mark as it deletes the session; a
// mark outlives that only if the session left the store some other way (a
// Redis expiry, another replica's cleanup, a reuse of its ID). A session
// cleanup keeps, such as a killed one under a long kill block, keeps its
// mark: dropping it would let cleanup report the session a second time.
func (m *Manager) dropEndMarksBefore(cutoff time.Time) {
	m.inflightMu.Lock()
	stale := make(map[string]endMark)
	for id, mk := range m.ends {
		if mk.at.Before(cutoff) {
			stale[id] = mk
		}
	}
	m.inflightMu.Unlock()

	for id, mk := range stale {
		if cur, ok := m.store.Get(id); ok && cur.StartTime.Equal(mk.start) {
			continue
		}
		m.inflightMu.Lock()
		if now, ok := m.ends[id]; ok && now == mk {
			delete(m.ends, id)
		}
		m.inflightMu.Unlock()
	}
}

// persistInflight writes back every tracked in-flight session. It persists
// outside inflightMu: Persist does store I/O. A tick can snapshot a session,
// then the request's end() runs, then the tick issues one more write for it:
// benign, but the request-end persist is not strictly guaranteed to be the
// last write.
func (m *Manager) persistInflight() {
	m.inflightMu.Lock()
	live := make([]*Session, 0, len(m.inflight))
	for s := range m.inflight {
		live = append(live, s)
	}
	m.inflightMu.Unlock()
	for _, s := range live {
		m.Persist(s)
	}
}

// SetSessionAdmission installs a new-session check before serving requests.
// Existing sessions, kill and termination do not need admission.
func (m *Manager) SetSessionAdmission(allow func() bool) { m.admitSession = allow }

// GetOrCreate retrieves an existing session or creates a new one.
// Returns nil if the session was previously killed (caller should reject request).
func (m *Manager) GetOrCreate(id, backend, clientAddr string) *Session {
	sess, _ := m.Acquire(id, backend, clientAddr)
	return sess
}

// Acquire returns a nil session without error for a blocked ID.
// Storage and admission failures return an error instead.
func (m *Manager) Acquire(id, backend, clientAddr string) (*Session, error) {
	return m.acquire(id, backend, clientAddr, "")
}

// AcquireWithClient records the authenticated client before the first request
// starts. A kill can export the session before a long-lived request saves.
func (m *Manager) AcquireWithClient(id, backend, clientAddr, client string) (*Session, error) {
	sess, err := m.acquire(id, backend, clientAddr, client)
	if sess == nil || err != nil || client == "" {
		return sess, err
	}
	sess.mu.RLock()
	owner := sess.Metadata["client"]
	sess.mu.RUnlock()
	if owner == client {
		return sess, nil
	}
	if owner != "" {
		return nil, ErrSessionChanged
	}
	// An active record from an older replica may predate attribution.
	// Update just that field and retain the request's original kill channel.
	if _, ok := m.store.(dataPutter); ok {
		_, err = m.changeSession(sess, func(current *Session) {
			current.SetMetadata("client", client)
		})
		if err != nil {
			return nil, err
		}
	}
	sess.SetMetadata("client", client)
	return sess, nil
}

func (m *Manager) acquire(id, backend, clientAddr, client string) (*Session, error) {
	if id == "" {
		id = m.generateID()
	}

	if m.observeTerms.Load() {
		lock := m.termsLock(id)
		lock.Lock()
		defer lock.Unlock()
	}
	// Try to get existing session
	if sess, err := m.Lookup(id); err != nil {
		return nil, err
	} else if sess != nil {
		// Acquiring the session is activity: the timeout pass must not end
		// it between here and the request registering itself.
		if sess.touchIfActive() {
			return sess, nil
		}
		// Session exists but is not active
		if sess.GetState() == Killed {
			// Killed sessions cannot be reused
			slog.Warn("rejected request for killed session",
				"session_id", id,
				"client", clientAddr,
			)
			return nil, nil
		}
		// TimedOut or Completed sessions - allow new session with same ID.
		// Its end is normally reported already. If not (its own request is
		// still running, or nothing reported it), report it now: once the
		// ID is reused, nothing else will.
		m.reportEnd(sess)
	}

	if m.admitSession != nil && !m.admitSession() {
		return nil, ErrHistoryUnavailable
	}
	sess, err := m.createSession(id, backend, clientAddr, client)
	if sess == nil || err != nil {
		return nil, err
	}

	slog.Info("session created",
		"session_id", id,
		"backend", backend,
		"client", clientAddr,
	)

	return sess, nil
}

// GetOrCreateByClient retrieves or creates a session based on client IP and backend.
// This is used when no X-Session-ID header is provided, to group requests
// from the same client to the same backend into a single session.
// Each (client, backend) pair gets its own session for granular control.
func (m *Manager) GetOrCreateByClient(clientAddr, backendName, backendURL string) *Session {
	sess, _ := m.AcquireByClient(clientAddr, backendName, backendURL)
	return sess
}

// AcquireByClient returns a nil session without error for a blocked ID.
// Storage and admission failures return an error instead.
func (m *Manager) AcquireByClient(clientAddr, backendName, backendURL string) (*Session, error) {
	// Extract IP from client address (remove port)
	clientIP := extractIP(clientAddr)

	// Generate the session ID (deterministic based on IP + backend + time window)
	sessionID := m.generateClientSessionID(clientIP, backendName)
	if m.observeTerms.Load() {
		lock := m.termsLock(sessionID)
		lock.Lock()
		defer lock.Unlock()
	}

	// Serialize the local block check and removal.
	var replaced *Session
	m.sessionMu.Lock()
	if sess, err := m.Lookup(sessionID); err != nil {
		m.sessionMu.Unlock()
		return nil, err
	} else if sess != nil {
		// Acquiring the session is activity; see GetOrCreate.
		if sess.touchIfActive() {
			m.sessionMu.Unlock()
			return sess, nil
		}
		// Session exists but is not active - check state
		if sess.GetState() == Killed {
			// Check if kill block has expired based on mode
			if m.killBlockRetains(sess) {
				m.sessionMu.Unlock()
				slog.Warn("rejected request for killed client session",
					"session_id", sessionID,
					"client_ip", clientIP,
					"backend", backendName,
					"kill_block_mode", m.killBlockConfig.Mode,
				)
				return nil, nil // BLOCK - don't create new session
			}
			// Kill block expired - allow new session
			slog.Info("kill block expired, allowing new session",
				"session_id", sessionID,
				"client_ip", clientIP,
				"backend", backendName,
			)
			m.store.Delete(sessionID)
		} else {
			// TimedOut or Completed - allow creating new session
			m.store.Delete(sessionID)
			replaced = sess
		}
	}
	m.sessionMu.Unlock()

	// Report the replaced session's end if nothing has yet; see GetOrCreate.
	// Outside sessionMu: the callback does storage and export I/O.
	if replaced != nil {
		m.reportEnd(replaced)
	}

	if m.admitSession != nil && !m.admitSession() {
		return nil, ErrHistoryUnavailable
	}
	sess, err := m.createSession(sessionID, backendURL, clientAddr, "")
	if sess == nil || err != nil {
		return nil, err
	}

	// Update client mapping (now includes backend)
	m.clientSessionsMu.Lock()
	m.clientSessions[clientIP+"-"+backendName] = sessionID
	m.clientSessionsMu.Unlock()

	slog.Info("client session created",
		"session_id", sessionID,
		"client_ip", clientIP,
		"backend", backendName,
	)

	return sess, nil
}

// Older records may omit the configured block. New kills snapshot it so a
// different replica or a changed default cannot shorten the original block.
func (m *Manager) killBlockOf(l lifecycle) KillBlockConfig {
	if l.KillBlockMode != "" {
		return KillBlockConfig{Mode: l.KillBlockMode, Duration: l.KillBlockDuration}
	}
	return m.killBlockConfig
}

// KillBlockStatus describes the block on a killed session for display: the
// mode that applies (its own or the configured one) and when it ends, nil
// for permanent. It returns "" for a session that is not killed.
func (m *Manager) KillBlockStatus(sess *Session) (mode KillBlockMode, until *time.Time) {
	l := sess.lifecycleState()
	if l.State != Killed || l.EndTime == nil {
		return "", nil
	}
	kb := m.killBlockOf(l)
	return kb.Mode, kb.deadline(*l.EndTime)
}

// deadline is shared by the API, cleanup and Redis expiry. A nil deadline
// means the block cannot be expired on a timer.
func (kb KillBlockConfig) deadline(end time.Time) *time.Time {
	var until time.Time
	switch kb.Mode {
	case KillBlockDuration:
		until = end.Add(kb.Duration)
	case KillBlockUntilHourChange:
		// Use the kill timestamp's offset, even on a replica in a
		// different zone. Truncating to a UTC hour can expire it early.
		until = end.Truncate(time.Minute).Add(time.Duration(60-end.Minute()) * time.Minute)
	default:
		return nil
	}
	return &until
}

// ParseKillBlock reads the block a kill asks for: "permanent",
// "until_hour_change", or a positive duration such as "30m" or "2h". The empty
// string and "default" ask for nothing, so the configured kill_block applies
// (set is false). Anything else is an error.
func ParseKillBlock(s string) (cfg KillBlockConfig, set bool, err error) {
	switch s {
	case "", "default":
		return KillBlockConfig{}, false, nil
	case string(KillBlockPermanent):
		return KillBlockConfig{Mode: KillBlockPermanent}, true, nil
	case string(KillBlockUntilHourChange):
		return KillBlockConfig{Mode: KillBlockUntilHourChange}, true, nil
	}
	d, perr := time.ParseDuration(s)
	if perr != nil || d <= 0 {
		return KillBlockConfig{}, false, fmt.Errorf("block %q: want permanent, until_hour_change or a positive duration such as 30m", s)
	}
	return KillBlockConfig{Mode: KillBlockDuration, Duration: d}, true, nil
}

// generateClientSessionID creates a session ID based on client IP, backend, and timestamp
func (m *Manager) generateClientSessionID(clientIP, backendName string) string {
	// Create a short hash of the IP + backend + current hour (sessions reset hourly)
	hourKey := time.Now().Format("2006-01-02-15")
	data := clientIP + "-" + backendName + "-" + hourKey
	hash := sha256.Sum256([]byte(data))
	shortHash := hex.EncodeToString(hash[:4]) // 8 char hex

	// Include backend name in session ID for clarity
	return "client-" + shortHash + "-" + backendName
}

// RealClientAddr returns the best available client address from the request.
// Checks X-Forwarded-For and X-Real-IP headers (trusted proxy scenarios)
// before falling back to RemoteAddr. In NAT/shared-IP environments without
// these headers, multiple clients behind the same IP will share a session.
func RealClientAddr(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// X-Forwarded-For can contain multiple IPs; use the first (original client)
		if idx := strings.Index(xff, ","); idx != -1 {
			return strings.TrimSpace(xff[:idx])
		}
		return strings.TrimSpace(xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	return r.RemoteAddr
}

// extractIP extracts the IP address from a client address (host:port)
func extractIP(clientAddr string) string {
	host, _, err := net.SplitHostPort(clientAddr)
	if err != nil {
		// Maybe it's just an IP without port
		return clientAddr
	}
	return host
}

// Get retrieves a session by ID
func (m *Manager) Get(id string) (*Session, bool) {
	return m.store.Get(id)
}

// Persist atomically merges request accounting into the current instance.
// MemoryStore already shares the live session pointer.
func (m *Manager) Persist(sess *Session) {
	if dp, ok := m.store.(dataPutter); ok && sess != nil {
		saveCopy(dp, sess, true)
	}
}

// Kill terminates a session; the configured kill_block decides how long
// requests for it are refused.
func (m *Manager) Kill(id string) bool {
	return m.KillWithBlock(id, nil)
}

// KillWithBlock is Kill with a block of its own for this session: kb replaces
// the configured kill_block until the session is resumed or removed. A nil kb
// is Kill.
func (m *Manager) KillWithBlock(id string, kb *KillBlockConfig) bool {
	ok, err := m.KillWithBlockChecked(id, kb)
	return ok && err == nil
}

// KillWithBlockChecked reports storage and notification failures separately.
func (m *Manager) KillWithBlockChecked(id string, kb *KillBlockConfig) (bool, error) {
	sess, err := m.Lookup(id)
	if err != nil || sess == nil || !sess.IsActive() {
		return false, err
	}
	if kb == nil || kb.Mode == "" {
		kb = &m.killBlockConfig
	}
	var ended, live *Session
	sess, err = m.changeSession(sess, func(s *Session) {
		if s == sess {
			live = s
			ended = s.killForReport(kb)
		} else {
			// A copy-backed store already gives the transaction its own session.
			s.killWith(kb)
			ended = s
		}
	})
	if live != nil {
		defer live.finishKillReport(ended)
	}
	if err != nil {
		return false, err
	}
	notifyErr := m.publishKill(sess)

	// Export CDR immediately when session is killed. Cleanup finds it
	// reported and only removes it.
	m.reportEnd(ended)

	slog.Info("session killed",
		"session_id", id,
		"duration", ended.Duration(),
		"requests", ended.RequestCount,
	)

	return notifyErr == nil, notifyErr
}

// Resume reactivates a killed session, allowing it to continue
// Returns false if session is terminated (cannot be resumed)
func (m *Manager) Resume(id string) bool {
	ok, _ := m.ResumeWithCheck(id, nil)
	return ok
}

// ResumeWithCheck passes the session start and number of prior resumes to
// the control plane. Together they identify one kill, even if the clock
// repeats. Run the check once, outside locks and store retries.
func (m *Manager) ResumeWithCheck(id string, check func(time.Time, uint64) error) (bool, error) {
	sess, err := m.Lookup(id)
	if err != nil || sess == nil {
		return false, err
	}

	l := sess.lifecycleState()
	if l.State != Killed || l.Terminated {
		return false, nil
	}

	if check != nil {
		if err = check(sess.StartTime, l.ResumeCount); err != nil {
			return false, err
		}
	}
	var resumed bool
	if live, ok := m.store.(interface{ resumeIfCurrent(*Session, uint64) bool }); ok {
		resumed = live.resumeIfCurrent(sess, l.ResumeCount)
	} else {
		// Copy-backed stores check the original resume count on every retry.
		sess, err = m.changeSession(sess, func(s *Session) { resumed = s.Resume() })
		if err != nil {
			return false, err
		}
	}
	if !resumed {
		return false, ErrSessionChanged
	}
	m.inflightMu.Lock()
	m.noteResumeLocked(sess, l.ResumeCount+1)
	m.inflightMu.Unlock()
	m.live.Load().publish(sess.ID, LiveEvent{Type: "session_resumed"})

	slog.Info("session resumed",
		"session_id", id,
		"duration", sess.Duration(),
		"requests", sess.RequestCount,
	)

	return true, nil
}

// noteResumeLocked marks an active resume with no end time, preserving any newer ending.
func (m *Manager) noteResumeLocked(sess *Session, resumes uint64) {
	if cur, ok := m.ends[sess.ID]; ok && cur.start.Equal(sess.StartTime) && cur.resumes >= resumes {
		return
	}
	m.markEndLocked(sess, endMark{start: sess.StartTime, resumes: resumes}, false)
}

// ActiveResume identifies resumed requests before metric evaluation, including
// ones denied by a content or tool rule. It never reads the backing store.
func (m *Manager) ActiveResume(id string) (time.Time, uint64) {
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	if cur, ok := m.ends[id]; ok && cur.end.IsZero() && cur.resumes != 0 {
		return cur.start, cur.resumes
	}
	return time.Time{}, 0
}

// Unpin removes a session's failover pin, so its next request goes through
// normal routing again. It reports whether the session was pinned.
func (m *Manager) Unpin(id string) bool {
	ok, _ := m.UnpinChecked(id)
	return ok
}

// UnpinChecked distinguishes a missing session from a failed lookup.
func (m *Manager) UnpinChecked(id string) (bool, error) {
	sess, err := m.Lookup(id)
	if err != nil {
		return false, err
	}
	if sess == nil {
		return false, ErrSessionNotFound
	}
	from := sess.GetPinnedBackend()
	if from == "" {
		return false, nil
	}
	if _, err = m.changeSession(sess, func(s *Session) { s.SetPinnedBackend("") }); err != nil {
		return false, err
	}
	slog.Info("session unpinned", "session_id", id, "was_pinned_to", from)
	return true, nil
}

// Terminate permanently kills a session (cannot be resumed)
// Use this for malicious or runaway agents
func (m *Manager) Terminate(id string) bool {
	ok, err := m.TerminateChecked(id)
	return ok && err == nil
}

// TerminateChecked can upgrade a prior kill to a non-resumable block.
func (m *Manager) TerminateChecked(id string) (bool, error) {
	sess, err := m.Lookup(id)
	if err != nil || sess == nil || (!sess.IsActive() && sess.GetState() != Killed) {
		return false, err
	}

	// Terminating a session that was killed first moves its end time, so
	// note beforehand whether the kill already reported it.
	reported := m.endReported(sess)

	sess, err = m.changeSession(sess, func(s *Session) { s.terminateWith(m.killBlockConfig) })
	if err != nil {
		return false, err
	}
	notifyErr := m.publishKill(sess)

	// Export session record immediately, unless the kill already did: the
	// record has nothing to gain from the upgrade and its captured content
	// to lose.
	if reported {
		m.keepEndReported(sess)
	} else {
		m.reportEnd(sess)
	}

	slog.Warn("session terminated (permanent)",
		"session_id", id,
		"duration", sess.Duration(),
		"requests", sess.RequestCount,
	)

	return notifyErr == nil, notifyErr
}

// Complete marks a session as completed
func (m *Manager) Complete(id string) {
	sess, ok := m.store.Get(id)
	if !ok {
		return
	}

	sess.SetState(Completed)

	// Persist completed state to store (important for Redis-backed deployments)
	if !m.persistTransition(sess) {
		return
	}
	m.reportEnd(sess)

	slog.Info("session completed",
		"session_id", id,
		"duration", sess.Duration(),
		"requests", sess.RequestCount,
		"bytes_in", sess.BytesIn,
		"bytes_out", sess.BytesOut,
	)
}

// ListActive returns all active sessions
func (m *Manager) ListActive() []*Session {
	return m.store.List(ActiveFilter)
}

// ListAll returns all sessions
func (m *Manager) ListAll() []*Session {
	return m.store.List(nil)
}

// Stats returns session statistics
func (m *Manager) Stats() Stats {
	sessions := m.store.List(nil)

	stats := Stats{}
	for _, s := range sessions {
		switch s.GetState() {
		case Active:
			stats.Active++
		case Completed:
			stats.Completed++
		case Killed:
			stats.Killed++
		case TimedOut:
			stats.TimedOut++
		}
		stats.TotalRequests += s.RequestCount
		stats.TotalBytesIn += s.BytesIn
		stats.TotalBytesOut += s.BytesOut
	}
	stats.Total = len(sessions)

	return stats
}

// isInflight reports whether a request in this process is currently working
// on the session ID.
func (m *Manager) isInflight(id string) bool {
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	return m.inflightIDs[id] > 0
}

// checkTimeouts checks for and handles timed out sessions
func (m *Manager) checkTimeouts() {
	// Check active sessions for idle timeout
	sessions := m.store.List(ActiveFilter)
	for _, sess := range sessions {
		if sess.IdleTime() <= m.timeout {
			continue
		}
		// Under a copying store (the persist interval is set), a request
		// this process is serving keeps its session alive even though the
		// stored LastActivity (refreshed only at write-back) may be older
		// than the timeout. Under the memory store the listed session is the
		// live one, and the timeout decision does not look at requests.
		if m.persistInterval > 0 && m.isInflight(sess.ID) {
			continue
		}
		// Re-read before writing: under a copying store the listed copy can
		// predate a request's write-back, and the state must be written back
		// for the timeout to exist outside this process at all.
		cur, ok := m.store.Get(sess.ID)
		if !ok || !cur.timeOutIfIdle(m.timeout) {
			continue
		}
		if !m.persistTransition(cur) {
			continue
		}

		slog.Warn("session timed out",
			"session_id", cur.ID,
			"idle_time", cur.IdleTime(),
			"timeout", m.timeout,
		)

		// Save and export the session now, not when cleanup removes it a
		// retention period later. A request still running for it (a long
		// stream, an open WebSocket) has more to add, so its end reports the
		// session instead; cleanup remains the backstop for one that never
		// finishes.
		if !m.waitForInflight(cur) {
			m.reportEnd(cur)
		}
	}

	// Check killed sessions for auto-termination
	if m.killResumeTimeout > 0 {
		m.checkKilledSessionsForTermination()
	}
}

// checkKilledSessionsForTermination auto-terminates killed sessions
// that have exceeded the resume timeout window
func (m *Manager) checkKilledSessionsForTermination() {
	sessions := m.store.List(func(s *Session) bool {
		return s.GetState() == Killed && !s.IsTerminated()
	})

	for _, sess := range sessions {
		if sess.EndTime != nil && time.Since(*sess.EndTime) > m.killResumeTimeout {
			reported := m.endReported(sess)
			sess.terminateWith(m.killBlockConfig)
			if !m.persistTransition(sess) {
				continue
			}
			if reported {
				m.keepEndReported(sess) // the end time moved
			}

			slog.Warn("killed session auto-terminated after resume timeout",
				"session_id", sess.ID,
				"killed_duration", time.Since(*sess.EndTime),
				"timeout", m.killResumeTimeout,
			)
		}
	}
}

// killBlockRetains reports whether the kill block still needs sess, a killed
// session, to stay in the store. A killed session is what turns requests
// away, so removing it lifts the block: kill_block.mode must decide how long
// it stays, not the retention period that applies to every other ended
// session.
func (m *Manager) killBlockRetains(sess *Session) bool {
	l := sess.lifecycleState()
	if l.State != Killed || l.EndTime == nil {
		return false
	}
	until := m.killBlockOf(l).deadline(*l.EndTime)
	return until == nil || time.Now().Before(*until)
}

// cleanup removes old completed/terminated sessions
func (m *Manager) cleanup() {
	// Marks older than this are dropped at the end of the pass. Taken before
	// listing: a session with a mark that old is past its retention period
	// in the listing, so this pass removes it and its mark together, however
	// long the pass takes.
	staleMarks := time.Now().Add(-(m.retentionPeriod + 2*m.cleanupInterval))

	sessions := m.store.List(func(s *Session) bool {
		// Keep active sessions
		if s.IsActive() {
			return false
		}
		// Remove sessions that ended more than retentionPeriod ago, except a
		// killed one the kill block still depends on.
		if s.EndTime != nil {
			return time.Since(*s.EndTime) > m.retentionPeriod && !m.killBlockRetains(s)
		}
		return false
	})

	for _, sess := range sessions {
		// Report the end before deleting, if nothing has reported it yet: a
		// session that was killed or timed out was reported then (or timed
		// out and is still waiting on a request, which ends its wait here).
		m.reportEnd(sess)
		m.store.Delete(sess.ID)
		m.forgetEnd(sess)
		slog.Debug("session cleaned up", "session_id", sess.ID)
	}
	m.dropEndMarksBefore(staleMarks)
}

// DrainActiveSessions marks all active sessions as completed and invokes
// the session end callback for each. Called during graceful shutdown to
// ensure all session data is persisted and exported before process exit.
// Returns the number of sessions drained.
func (m *Manager) DrainActiveSessions() int {
	// Snapshot active sessions
	active := m.store.List(ActiveFilter)

	// Also grab timed-out sessions that haven't been cleaned up yet: most
	// were reported when they timed out and are skipped below.
	timedOut := m.store.List(func(s *Session) bool {
		return s.GetState() == TimedOut
	})

	drained := 0

	for _, sess := range active {
		sess.SetState(Completed)
		if !m.persistTransition(sess) {
			continue
		}
		m.reportEnd(sess)

		slog.Info("drained active session",
			"session_id", sess.ID,
			"duration", sess.Duration(),
			"requests", sess.RequestCount,
		)
		drained++
	}

	for _, sess := range timedOut {
		// Already saved when it timed out, unless it was waiting on a
		// request or was timed out by another process.
		if !m.reportEnd(sess) {
			continue
		}

		slog.Info("drained timed-out session",
			"session_id", sess.ID,
			"duration", sess.Duration(),
			"requests", sess.RequestCount,
		)
		drained++
	}

	return drained
}

// generateID creates a new unique session ID
func (m *Manager) generateID() string {
	return uuid.New().String()
}

// Stats holds session statistics
type Stats struct {
	Total         int   `json:"total"`
	Active        int   `json:"active"`
	Completed     int   `json:"completed"`
	Killed        int   `json:"killed"`
	TimedOut      int   `json:"timed_out"`
	TotalRequests int   `json:"total_requests"`
	TotalBytesIn  int64 `json:"total_bytes_in"`
	TotalBytesOut int64 `json:"total_bytes_out"`
}
