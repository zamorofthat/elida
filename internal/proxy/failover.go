package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
)

// FailureType represents the type of backend failure
type FailureType int

const (
	FailureNone FailureType = iota
	FailureTimeout
	FailureConnectionRefused
	FailureConnectionReset
	FailureServerError     // 5xx
	FailureRateLimit       // 429 without retry-after
	FailureStreamInterrupt // Connection closed mid-stream
)

func (f FailureType) String() string {
	switch f {
	case FailureNone:
		return "none"
	case FailureTimeout:
		return "timeout"
	case FailureConnectionRefused:
		return "connection_refused"
	case FailureConnectionReset:
		return "connection_reset"
	case FailureServerError:
		return "server_error"
	case FailureRateLimit:
		return "rate_limit"
	case FailureStreamInterrupt:
		return "stream_interrupt"
	default:
		return "unknown"
	}
}

// errFirstByteTimeout is the error of a request whose backend sent no
// response headers within failover.first_byte_timeout.
var errFirstByteTimeout = errors.New("no response from the backend within first_byte_timeout")

// DetectFailure determines the type of failure from response/error. A 429
// that carries Retry-After is not a failure; see DetectFailureWithin.
func DetectFailure(resp *http.Response, err error) FailureType {
	return DetectFailureWithin(resp, err, 0)
}

// DetectFailureWithin is DetectFailure with a limit on Retry-After: a 429
// asking the client to wait longer than maxRetryAfter is a failure. With
// maxRetryAfter 0, or a Retry-After that cannot be read, a 429 carrying the
// header is left to the client.
func DetectFailureWithin(resp *http.Response, err error, maxRetryAfter time.Duration) FailureType {
	if err != nil {
		if errors.Is(err, errFirstByteTimeout) {
			return FailureTimeout
		}
		// Check for timeout
		if os.IsTimeout(err) {
			return FailureTimeout
		}

		// Check for context deadline
		if errors.Is(err, context.DeadlineExceeded) {
			return FailureTimeout
		}

		// Check for connection refused
		var netErr *net.OpError
		if errors.As(err, &netErr) {
			if strings.Contains(netErr.Error(), "connection refused") {
				return FailureConnectionRefused
			}
			if strings.Contains(netErr.Error(), "connection reset") {
				return FailureConnectionReset
			}
		}

		// Generic connection error
		errStr := err.Error()
		if strings.Contains(errStr, "connection refused") {
			return FailureConnectionRefused
		}
		if strings.Contains(errStr, "connection reset") {
			return FailureConnectionReset
		}
		if strings.Contains(errStr, "EOF") {
			return FailureStreamInterrupt
		}

		return FailureStreamInterrupt
	}

	if resp == nil {
		return FailureStreamInterrupt
	}

	// Check HTTP status codes
	if resp.StatusCode >= 500 {
		return FailureServerError
	}
	if resp.StatusCode == 429 {
		// Check for retry-after header - if missing, treat as hard failure
		header := resp.Header.Get("Retry-After")
		if header == "" {
			return FailureRateLimit
		}
		if wait, ok := parseRetryAfter(header, time.Now()); ok && maxRetryAfter > 0 && wait > maxRetryAfter {
			return FailureRateLimit
		}
	}

	return FailureNone
}

// FailoverConfig holds failover configuration
type FailoverConfig struct {
	Enabled        bool          `yaml:"enabled"`
	MaxRetries     int           `yaml:"max_retries"`
	RetryDelay     time.Duration `yaml:"retry_delay"`
	BackendTimeout time.Duration `yaml:"backend_timeout"`
	PreserveModel  bool          `yaml:"preserve_model"`
	FallbackOrder  []string      `yaml:"fallback_order"`
	// FirstByteTimeout is how long a streaming request waits for a backend's
	// response headers before the backend counts as failed. 0 = no limit.
	FirstByteTimeout time.Duration `yaml:"first_byte_timeout"`
	// MaxRetryAfter is the longest Retry-After on a 429 that is left to the
	// client; a longer wait counts as a failed backend. 0 = a 429 that
	// carries Retry-After is never a failure.
	MaxRetryAfter time.Duration `yaml:"max_retry_after"`
	// CrossFormat lets failover use a backend that speaks another API, when
	// the backend is named in CrossFormatAllow.
	CrossFormat      bool     `yaml:"cross_format"`
	CrossFormatAllow []string `yaml:"cross_format_allow"`
}

// DefaultFailoverConfig returns sensible defaults
func DefaultFailoverConfig() FailoverConfig {
	return FailoverConfig{
		Enabled:        false,
		MaxRetries:     2,
		RetryDelay:     100 * time.Millisecond,
		BackendTimeout: 30 * time.Second,
		PreserveModel:  true,
	}
}

// FailoverController handles backend failover logic.
//
// backends is populated exclusively via RegisterBackend at startup (see
// BuildFailoverController) and is otherwise only read from - by
// SelectFallback/HandleFailover on the request path and by GetBackend.
// MarkBackendUnhealthy/MarkBackendHealthy mutate an entry's Healthy field
// and are currently uncalled by any production code path, but if health
// marking is ever wired up (e.g. from a background health checker), note
// that the backends map is NOT safe for concurrent mutation: RegisterBackend
// and the Mark* methods write to the map/struct fields with no locking. A
// mutex (or a sync.Map) needs to guard backends before Mark* calls can
// safely run concurrently with request-path reads.
type FailoverController struct {
	config   FailoverConfig
	backends map[string]*Backend
}

// Backend represents a backend for failover purposes
type Backend struct {
	Name     string
	URL      string
	Type     string // "openai", "anthropic", "ollama"
	Priority int
	Healthy  bool
}

// NewFailoverController creates a new failover controller
func NewFailoverController(config FailoverConfig) *FailoverController {
	return &FailoverController{
		config:   config,
		backends: make(map[string]*Backend),
	}
}

// RegisterBackend adds a backend to the failover pool
func (fc *FailoverController) RegisterBackend(name, url, backendType string, priority int) {
	fc.backends[name] = &Backend{
		Name:     name,
		URL:      url,
		Type:     backendType,
		Priority: priority,
		Healthy:  true,
	}
}

// SelectFallback chooses the next available backend
func (fc *FailoverController) SelectFallback(sess *session.Session, failedBackend string) (*Backend, error) {
	return fc.selectFallback(sess, failedBackend, nil)
}

// selectFallback is SelectFallback restricted to backends eligible accepts.
// A nil eligible accepts every backend.
func (fc *FailoverController) selectFallback(sess *session.Session, failedBackend string, eligible func(*Backend) bool) (*Backend, error) {
	return fc.pickFallback(append(sess.GetFailedBackends(), failedBackend), eligible)
}

// pickFallback chooses the first healthy, eligible backend not in excluded:
// by the configured fallback order, then by priority.
func (fc *FailoverController) pickFallback(excluded []string, eligible func(*Backend) bool) (*Backend, error) {
	usable := func(b *Backend) bool {
		return b.Healthy && !contains(excluded, b.Name) && (eligible == nil || eligible(b))
	}

	// Eligibility checks can emit an audit event. Check each destination
	// once across the configured order and the priority fallback.
	ordered := make(map[string]bool)
	for _, name := range fc.config.FallbackOrder {
		if ordered[name] {
			continue
		}
		ordered[name] = true
		if backend, ok := fc.backends[name]; ok && usable(backend) {
			return backend, nil
		}
	}

	// Otherwise, select by priority
	var bestBackend *Backend
	for _, backend := range fc.backends {
		if ordered[backend.Name] || !usable(backend) {
			continue
		}
		if bestBackend == nil || backend.Priority < bestBackend.Priority {
			bestBackend = backend
		}
	}
	if bestBackend == nil {
		return nil, errors.New("no available fallback backends")
	}
	return bestBackend, nil
}

// NextFallback picks the backend to retry one request on. tried lists the
// backends that have failed for this request, the one that just failed last;
// they are passed over, and their number is what max_retries limits. Nothing
// is remembered between requests: a backend that failed for an earlier
// request of the session is a candidate again. Backends eligible rejects are
// passed over without counting as attempts; a nil eligible accepts every
// backend.
func (fc *FailoverController) NextFallback(
	ctx context.Context,
	sess *session.Session,
	tried []string,
	failureType FailureType,
	eligible func(*Backend) bool,
) (*Backend, error) {
	if !fc.config.Enabled {
		return nil, errors.New("failover not enabled")
	}
	if len(tried) == 0 {
		return nil, errors.New("no failed backend to fail over from")
	}
	failed := tried[len(tried)-1]
	// Kept on the session as a record for operators only.
	sess.AddFailedBackend(failed)

	slog.Info("failover triggered",
		"session_id", sess.ID,
		"failed_backend", failed,
		"failure_type", failureType.String(),
		"attempt", len(tried),
	)
	if len(tried) > fc.config.MaxRetries {
		return nil, fmt.Errorf("max failover retries exceeded (%d)", fc.config.MaxRetries)
	}

	fallback, err := fc.pickFallback(tried, eligible)
	if err != nil {
		return nil, err
	}
	if fc.config.RetryDelay > 0 {
		select {
		case <-time.After(fc.config.RetryDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	slog.Info("failover selected", "session_id", sess.ID, "from", failed, "to", fallback.Name)
	return fallback, nil
}

// HandleFailover attempts to failover to another backend
func (fc *FailoverController) HandleFailover(
	ctx context.Context,
	sess *session.Session,
	failedBackend string,
	failureType FailureType,
) (*Backend, error) {
	return fc.HandleFailoverAmong(ctx, sess, failedBackend, failureType, nil)
}

// HandleFailoverAmong is HandleFailover restricted to backends eligible
// accepts. Backends it rejects are passed over without being recorded as
// failed, so they do not use up the session's retry budget. A nil eligible
// accepts every backend.
func (fc *FailoverController) HandleFailoverAmong(
	ctx context.Context,
	sess *session.Session,
	failedBackend string,
	failureType FailureType,
	eligible func(*Backend) bool,
) (*Backend, error) {
	if !fc.config.Enabled {
		return nil, errors.New("failover not enabled")
	}

	// Mark backend as failed for this session
	sess.AddFailedBackend(failedBackend)

	// Log the failover attempt
	slog.Info("failover triggered",
		"session_id", sess.ID,
		"failed_backend", failedBackend,
		"failure_type", failureType.String(),
		"attempt", len(sess.GetFailedBackends()),
	)

	// Check retry limit
	if len(sess.GetFailedBackends()) > fc.config.MaxRetries {
		return nil, fmt.Errorf("max failover retries exceeded (%d)", fc.config.MaxRetries)
	}

	fallback, err := fc.selectFallback(sess, failedBackend, eligible)
	if err != nil {
		return nil, err
	}

	// Apply retry delay if configured
	if fc.config.RetryDelay > 0 {
		select {
		case <-time.After(fc.config.RetryDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	slog.Info("failover selected",
		"session_id", sess.ID,
		"from", failedBackend,
		"to", fallback.Name,
		"messages", len(sess.GetMessages()),
	)

	return fallback, nil
}

// MarkBackendUnhealthy marks a backend as unhealthy
func (fc *FailoverController) MarkBackendUnhealthy(name string) {
	if backend, ok := fc.backends[name]; ok {
		backend.Healthy = false
		slog.Warn("backend marked unhealthy", "backend", name)
	}
}

// MarkBackendHealthy marks a backend as healthy
func (fc *FailoverController) MarkBackendHealthy(name string) {
	if backend, ok := fc.backends[name]; ok {
		backend.Healthy = true
		slog.Info("backend marked healthy", "backend", name)
	}
}

// GetBackend returns a backend by name
func (fc *FailoverController) GetBackend(name string) (*Backend, bool) {
	b, ok := fc.backends[name]
	return b, ok
}

// IsEnabled returns whether failover is enabled
func (fc *FailoverController) IsEnabled() bool {
	return fc.config.Enabled
}

// BuildFailoverController translates the static config.FailoverConfig plus the
// live router backends into a ready-to-use *FailoverController. It returns nil
// when failover is disabled in config, so callers can skip wiring it in entirely.
//
// Priority assignment: backends listed in cfg.FallbackOrder get their index in
// that list (0, 1, 2, ...); backends not listed there are registered with
// priority len(cfg.FallbackOrder)+1 so they are only tried after the explicit
// fallback order is exhausted.
func BuildFailoverController(cfg config.FailoverConfig, rt *router.Router) *FailoverController {
	if !cfg.Enabled {
		return nil
	}

	fc := NewFailoverController(FailoverConfig{
		Enabled:       cfg.Enabled,
		MaxRetries:    cfg.MaxRetries,
		RetryDelay:    cfg.RetryDelay,
		PreserveModel: cfg.PreserveModel,
		FallbackOrder: cfg.FallbackOrder,

		FirstByteTimeout: cfg.FirstByteTimeout,
		MaxRetryAfter:    cfg.MaxRetryAfter,
		CrossFormat:      cfg.CrossFormat.Enabled,
		CrossFormatAllow: cfg.CrossFormat.Allow,
	})

	priority := make(map[string]int, len(cfg.FallbackOrder))
	for i, name := range cfg.FallbackOrder {
		priority[name] = i
	}
	unlisted := len(cfg.FallbackOrder) + 1

	for name, backend := range rt.Backends() {
		p, ok := priority[name]
		if !ok {
			p = unlisted
		}
		fc.RegisterBackend(name, backend.URL.String(), backend.Type, p)
	}

	return fc
}

// parseRetryAfter reads a Retry-After header: a number of seconds or an
// HTTP date. ok is false when the header is absent or unreadable.
func parseRetryAfter(header string, now time.Time) (wait time.Duration, ok bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseFloat(header, 64); err == nil {
		if seconds < 0 || seconds > maxRetryAfterSeconds {
			return 0, false
		}
		return time.Duration(seconds * float64(time.Second)), true
	}
	at, err := http.ParseTime(header)
	if err != nil {
		return 0, false
	}
	return max(at.Sub(now), 0), true
}

// maxRetryAfterSeconds bounds a numeric Retry-After so it cannot overflow a
// time.Duration; nothing legitimate asks for more than a year.
const maxRetryAfterSeconds = 365 * 24 * 3600

// FirstByteTimeout is how long a streaming request waits for a backend's
// response headers; 0 means no limit.
func (fc *FailoverController) FirstByteTimeout() time.Duration {
	return fc.config.FirstByteTimeout
}

// CrossFormatAllowed reports whether the operator approved the named
// backend to receive traffic translated from another API.
func (fc *FailoverController) CrossFormatAllowed(name string) bool {
	return fc.config.CrossFormat && contains(fc.config.CrossFormatAllow, name)
}

// DetectFailure is the package-level DetectFailure with the controller's
// max_retry_after applied.
func (fc *FailoverController) DetectFailure(resp *http.Response, err error) FailureType {
	return DetectFailureWithin(resp, err, fc.config.MaxRetryAfter)
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}
