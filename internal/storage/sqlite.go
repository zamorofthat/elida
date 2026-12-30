package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"elida/internal/instruction"
	"elida/internal/policy"
	"elida/internal/session"

	_ "modernc.org/sqlite"
)

// unmarshalJSON safely unmarshals JSON from a nullable SQL string.
// Logs at debug level if unmarshal fails (indicates data corruption).
func unmarshalJSON(src sql.NullString, dst interface{}, field, id string) {
	if !src.Valid || src.String == "" {
		return
	}
	if err := json.Unmarshal([]byte(src.String), dst); err != nil {
		slog.Debug("failed to unmarshal JSON field", "field", field, "id", id, "error", err)
	}
}

// SessionRecord represents a historical session record
// CapturedRequest stores request/response content for session records
type CapturedRequest struct {
	Timestamp    time.Time `json:"timestamp"`
	Method       string    `json:"method"`
	Path         string    `json:"path"`
	RequestBody  string    `json:"request_body,omitempty"`
	ResponseBody string    `json:"response_body,omitempty"`
	StatusCode   int       `json:"status_code"`
}

// Violation records a policy violation for session records
type Violation struct {
	Anomaly *policy.AnomalyEvidence `json:"anomaly,omitempty"`

	RuleName      string   `json:"rule_name"`
	Description   string   `json:"description"`
	Severity      string   `json:"severity"`
	MatchedText   string   `json:"matched_text,omitempty"`
	Action        string   `json:"action"`
	EventCategory string   `json:"event_category,omitempty"`
	FrameworkRef  string   `json:"framework_ref,omitempty"`
	Frameworks    []string `json:"frameworks,omitempty"`
	SourceRole    string   `json:"source_role,omitempty"`
	// EffectiveSeverity is Severity weighted by SourceRole, the severity the
	// engine reports for a live session. History keeps it so a session shows
	// the same severity after it ends. Absent on older rows, which fall back
	// to Severity.
	EffectiveSeverity string `json:"effective_severity,omitempty"`
	// EvidenceOnly marks a violation recorded as evidence for correlation
	// that contributed no risk, so history does not present it as an
	// ordinary violation. It lives in the violations JSON column: rows
	// written before it existed have no key and restore as false.
	EvidenceOnly bool `json:"evidence_only,omitempty"`
	// EventID is the policy engine's stable ID for the occurrence behind
	// this violation. SaveSession uses it to deduplicate history carried
	// from an earlier session with the same ID. Absent on older rows.
	EventID string `json:"event_id,omitempty"`
	// Timestamp is when the rule last fired. The session-end path uses it
	// to tell violations of the ending session from ones a retained policy
	// entry carried over from an earlier session with the same ID. Absent
	// on older rows.
	Timestamp time.Time `json:"timestamp,omitempty"`
	// Semantic is the representative decision's metadata for a semantic
	// rule (see policy.mergeSemanticViolation). Absent on older rows and on
	// non-semantic violations. It carries no request content.
	Semantic *SemanticEvidence `json:"semantic,omitempty"`
	// Correlation is the match evidence for a temporal-correlation violation
	// (rule correlation.<name>): the contributing event IDs, categories and
	// times. Nil for every other violation and absent on rows written before
	// Plan C. It carries no request content.
	Correlation *CorrelationEvidence `json:"correlation,omitempty"`
}

// TranscriptEntry represents a single utterance in a voice session
type TranscriptEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Speaker   string    `json:"speaker"` // "user" or "assistant"
	Text      string    `json:"text"`
	IsFinal   bool      `json:"is_final"`
	Source    string    `json:"source"` // "stt", "tts", "text"
}

// VoiceSessionRecord represents a historical voice session record (CDR)
type VoiceSessionRecord struct {
	ID              string            `json:"id"`
	ParentSessionID string            `json:"parent_session_id"`
	State           string            `json:"state"`
	StartTime       time.Time         `json:"start_time"`
	AnswerTime      *time.Time        `json:"answer_time,omitempty"`
	EndTime         *time.Time        `json:"end_time,omitempty"`
	DurationMs      int64             `json:"duration_ms"`
	AudioDurationMs int64             `json:"audio_duration_ms"`
	TurnCount       int               `json:"turn_count"`
	Model           string            `json:"model,omitempty"`
	Voice           string            `json:"voice,omitempty"`
	Language        string            `json:"language,omitempty"`
	Protocol        string            `json:"protocol,omitempty"`
	AudioBytesIn    int64             `json:"audio_bytes_in"`
	AudioBytesOut   int64             `json:"audio_bytes_out"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	Transcript      []TranscriptEntry `json:"transcript,omitempty"`
}

// TTSRequest represents a text-to-speech API call
type TTSRequest struct {
	ID            string    `json:"id"`
	SessionID     string    `json:"session_id"`
	Timestamp     time.Time `json:"timestamp"`
	Provider      string    `json:"provider"`       // "openai", "deepgram", "elevenlabs"
	Model         string    `json:"model"`          // e.g., "tts-1", "aura-asteria-en"
	Voice         string    `json:"voice"`          // e.g., "alloy", "nova"
	Text          string    `json:"text"`           // Text being synthesized
	TextLength    int       `json:"text_length"`    // Character count
	ResponseBytes int64     `json:"response_bytes"` // Audio response size
	DurationMs    int64     `json:"duration_ms"`    // Request duration
	StatusCode    int       `json:"status_code"`
}

type SessionRecord struct {
	// Stored on the individual session_ended event, never merged across generations.
	A2A *session.A2ALink `json:"a2a,omitempty"`

	ID           string    `json:"id"`
	State        string    `json:"state"`
	StartTime    time.Time `json:"start_time"`
	EndTime      time.Time `json:"end_time"`
	DurationMs   int64     `json:"duration_ms"`
	RequestCount int       `json:"request_count"`
	BytesIn      int64     `json:"bytes_in"`
	BytesOut     int64     `json:"bytes_out"`
	TokensIn     int64     `json:"tokens_in"`
	TokensOut    int64     `json:"tokens_out"`
	TokensCached int64     `json:"tokens_cached"`

	CacheByBackend map[string]session.CacheStats `json:"cache_by_backend,omitempty"`

	Backend         string            `json:"backend"`
	ClientAddr      string            `json:"client_addr"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	CapturedContent []CapturedRequest `json:"captured_content,omitempty"`
	Violations      []Violation       `json:"violations,omitempty"`
	Integrity       *SDRIntegrity     `json:"integrity,omitempty"`

	FingerprintDistance float64 `json:"fingerprint_distance"`
	FingerprintBucket   string  `json:"fingerprint_bucket,omitempty"`
	FingerprintClass    string  `json:"fingerprint_class,omitempty"`

	// SemanticShadow holds shadow-mode semantic decisions, newest first.
	// Loaded by GetSession only; ListSessions leaves it empty to keep list
	// payloads small.
	SemanticShadow []SemanticShadow `json:"semantic_shadow,omitempty"`

	// CorrelationShadow holds shadow-mode correlation matches, newest first
	// (at most session.MaxCorrelationShadow per session instance, plus
	// carried history up to MaxCarriedCorrelationShadow in total). Loaded by
	// GetSession only, like SemanticShadow.
	CorrelationShadow []CorrelationShadow `json:"correlation_shadow,omitempty"`

	// SemanticDecisions holds one record per semantic decision recorded as a
	// violation, oldest first: what explains an enforcement action after the
	// session ended. Loaded by GetSession only, like SemanticShadow.
	SemanticDecisions        []SemanticDecision `json:"semantic_decisions,omitempty"`
	SemanticDecisionsDropped int                `json:"semantic_decisions_dropped,omitempty"`

	// PanelOpinions holds one entry per seated behavioral-panel member, in
	// seat order: the eval surface for promoting a shadow member. They are
	// this session instance's assessment, so on session-ID reuse the latest
	// instance's opinions replace the earlier instance's rather than being
	// carried the way violations and shadow matches are (see SaveSession).
	// Loaded by GetSession only, like SemanticShadow.
	PanelOpinions []PanelOpinion `json:"panel_opinions,omitempty"`

	// FailoverEvents records each time the session moved to another
	// backend, and TranslationDropped what translation for a backend of
	// another API left out; see session.Session.
	LastTermsFinding   *session.TermsFinding   `json:"last_terms_finding,omitempty"`
	Agreement          *session.Agreement      `json:"agreement,omitempty"`
	FailoverEvents     []session.FailoverEvent `json:"failover_events,omitempty"`
	TranslationDropped map[string]int          `json:"translation_dropped,omitempty"`
}

// PanelOpinion is one panel member's assessment of a session, persisted for
// promotion evaluation. Fixed fields only: numbers, enums and short keys.
// There is deliberately no map or free-text field, so content cannot ride.
type PanelOpinion struct {
	Member     string  `json:"member"`
	Shadow     bool    `json:"shadow"`
	Weight     float64 `json:"weight"`
	Anomaly    float64 `json:"anomaly"`
	Veto       bool    `json:"veto,omitempty"`
	Bucket     string  `json:"bucket,omitempty"`     // m3-lite
	Distance   float64 `json:"distance,omitempty"`   // m3-lite
	Perplexity float64 `json:"perplexity,omitempty"` // tool-chain
	Percentile float64 `json:"percentile,omitempty"` // tool-chain
	ClassUsed  string  `json:"class_used,omitempty"` // tool-chain
	Reason     string  `json:"reason,omitempty"`     // tool-chain: insufficient-trajectory | no-chain
}

// SemanticShadow mirrors session.SemanticShadow for persistence. The storage
// package keeps its own copies of the types it writes (see Violation and
// CapturedRequest) so the schema does not move every time an in-memory
// struct does. It carries no request content.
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
	ExecutionMode    string    `json:"execution_mode"`
	ProtectionScope  string    `json:"protection_scope"`
	CoverageComplete bool      `json:"coverage_complete"`
	LatencyMs        int64     `json:"latency_ms"`
}

// SemanticShadowFromSession copies a session's shadow list into its
// persisted form, preserving order (newest first). It returns nil for an
// empty list so a record without shadow decisions stays unchanged.
//
// The conversion is field-for-field: it compiles only while the two structs
// have identical fields, so the persisted form cannot silently drift from
// the in-memory one.
func SemanticShadowFromSession(in []session.SemanticShadow) []SemanticShadow {
	if len(in) == 0 {
		return nil
	}
	out := make([]SemanticShadow, len(in))
	for i, s := range in {
		out[i] = SemanticShadow(s)
	}
	return out
}

// CorrelationShadow mirrors session.CorrelationShadow for persistence: one
// shadow-mode correlation match (calibration data, never a violation). It
// carries identifiers, categories and times, never content.
type CorrelationShadow struct {
	Timestamp  time.Time `json:"timestamp"`
	MatchID    string    `json:"match_id"`
	Rule       string    `json:"rule"`
	Shape      string    `json:"shape"`
	Severity   string    `json:"severity"`
	Mode       string    `json:"mode"`
	EventIDs   []string  `json:"event_ids"`
	Categories []string  `json:"categories"`
	FirstEvent time.Time `json:"first_event"`
	LastEvent  time.Time `json:"last_event"`
}

// CorrelationShadowFromSession copies a session's shadow correlation list
// into its persisted form, preserving order (newest first). The input is a
// snapshot (session.Snapshot deep-copies the slices), so the struct
// conversion, which compiles only while the two types have identical
// fields, is enough. It returns nil for an empty list.
func CorrelationShadowFromSession(in []session.CorrelationShadow) []CorrelationShadow {
	if len(in) == 0 {
		return nil
	}
	out := make([]CorrelationShadow, len(in))
	for i, c := range in {
		out[i] = CorrelationShadow(c)
	}
	return out
}

// SemanticEvidence mirrors policy.SemanticEvidence for persistence: the
// decision metadata behind a semantic violation. Same fields, types and JSON
// tags. It carries no request content: only scores, identifiers and byte
// offsets.
type SemanticEvidence struct {
	Signal           string  `json:"signal"`
	Probability      float64 `json:"probability"`
	AuxProbability   float64 `json:"aux_probability,omitempty"`
	Vetoed           bool    `json:"vetoed,omitempty"`
	Model            string  `json:"model"`
	ModelVersion     string  `json:"model_version"`
	ModelChecksum    string  `json:"model_checksum,omitempty"`
	ThresholdSet     string  `json:"threshold_set"`
	DecisionID       string  `json:"decision_id"`
	Transform        string  `json:"transform,omitempty"`
	TransformDepth   int     `json:"transform_depth,omitempty"`
	WindowStartByte  int     `json:"window_start_byte"`
	WindowEndByte    int     `json:"window_end_byte"`
	CoverageComplete bool    `json:"coverage_complete"`
	ExecutionMode    string  `json:"execution_mode"`
	ProtectionScope  string  `json:"protection_scope"`
}

// SemanticDecision mirrors policy.SemanticDecision for persistence: one
// semantic decision recorded as a violation. Severities are stored as plain
// strings, as in Violation. It carries no request content.
type SemanticDecision struct {
	EventID               string           `json:"event_id"`
	RuleName              string           `json:"rule_name"`
	EventCategory         string           `json:"event_category,omitempty"`
	Severity              string           `json:"severity"`
	EffectiveSeverity     string           `json:"effective_severity,omitempty"`
	SourceRole            string           `json:"source_role"`
	MessageIndex          int              `json:"message_index"`
	EvidenceOnly          bool             `json:"evidence_only,omitempty"`
	WouldContributePoints float64          `json:"would_contribute_points,omitempty"`
	Timestamp             time.Time        `json:"timestamp"`
	Evidence              SemanticEvidence `json:"evidence"`
}

// SemanticEvidenceFromPolicy copies a violation's semantic metadata into its
// persisted form. The conversion is a struct conversion, so it compiles only
// while the two types have identical fields.
func SemanticEvidenceFromPolicy(e *policy.SemanticEvidence) *SemanticEvidence {
	if e == nil {
		return nil
	}
	s := SemanticEvidence(*e)
	return &s
}

// CorrelationEvidence mirrors policy.CorrelationEvidence for persistence:
// what a temporal-correlation match was made of. Identifiers, categories
// and timestamps only, never content. Same fields, types and JSON tags as
// the policy type.
type CorrelationEvidence struct {
	MatchID    string    `json:"match_id"`
	Rule       string    `json:"rule"`
	Shape      string    `json:"shape"`
	Mode       string    `json:"mode"`
	EventIDs   []string  `json:"event_ids"`
	Categories []string  `json:"categories"`
	FirstEvent time.Time `json:"first_event"`
	LastEvent  time.Time `json:"last_event"`
}

// CorrelationEvidenceFromPolicy copies a match's evidence into its persisted
// form, copying the slices so the record never aliases the engine's view.
func CorrelationEvidenceFromPolicy(c *policy.CorrelationEvidence) *CorrelationEvidence {
	if c == nil {
		return nil
	}
	return &CorrelationEvidence{
		MatchID: c.MatchID, Rule: c.Rule, Shape: c.Shape, Mode: c.Mode,
		EventIDs:   append([]string(nil), c.EventIDs...),
		Categories: append([]string(nil), c.Categories...),
		FirstEvent: c.FirstEvent, LastEvent: c.LastEvent,
	}
}

// SemanticDecisionsFromPolicy copies the policy engine's per-decision records
// into their persisted form, skipping records stamped before notBefore (a
// retained entry's carry-over from an earlier session with the same ID; see
// enrichRecordFromPolicy). A zero notBefore keeps every record. It returns
// nil for an empty result.
func SemanticDecisionsFromPolicy(in []policy.SemanticDecision, notBefore time.Time) []SemanticDecision {
	if len(in) == 0 {
		return nil
	}
	out := make([]SemanticDecision, 0, len(in))
	for _, d := range in {
		if !notBefore.IsZero() && !d.Timestamp.IsZero() && d.Timestamp.Before(notBefore) {
			continue
		}
		out = append(out, SemanticDecision{
			EventID:               d.EventID,
			RuleName:              d.RuleName,
			EventCategory:         d.EventCategory,
			Severity:              string(d.Severity),
			EffectiveSeverity:     string(d.EffectiveSeverity),
			SourceRole:            d.SourceRole,
			MessageIndex:          d.MessageIndex,
			EvidenceOnly:          d.EvidenceOnly,
			WouldContributePoints: d.WouldContributePoints,
			Timestamp:             d.Timestamp,
			Evidence:              SemanticEvidence(d.Evidence),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// failoverColumn is the JSON stored in the failover column. Like the
// token counts and the backend, it describes the latest session saved under
// an ID: a reused ID replaces it rather than carrying it in prior_history.
type failoverColumn struct {
	LastTermsFinding *session.TermsFinding   `json:"last_terms_finding,omitempty"`
	Agreement        *session.Agreement      `json:"agreement,omitempty"`
	Events           []session.FailoverEvent `json:"events,omitempty"`
	Dropped          map[string]int          `json:"dropped,omitempty"`
}

// semanticDecisionsColumn is the JSON stored in the semantic_decisions column.
type semanticDecisionsColumn struct {
	Decisions []SemanticDecision `json:"decisions,omitempty"`
	Dropped   int                `json:"dropped,omitempty"`
}

// SQLiteStore provides persistent storage for session history
type SQLiteStore struct {
	history *historyWriter
	db      *sql.DB
	live    func(context.Context, string) (*session.Session, error)
}

// WithLiveSessions binds outcome lookups to the control plane's current
// sessions. The original store still owns the shared database connection.
func (s *SQLiteStore) WithLiveSessions(live session.Store) *SQLiteStore {
	view := &SQLiteStore{db: s.db, history: s.history}
	// A Redis read error must not be treated as an absent live session.
	if remote, ok := live.(interface {
		GetContext(context.Context, string) (*session.Session, error)
	}); ok {
		view.live = remote.GetContext
	} else if live != nil {
		view.live = func(_ context.Context, id string) (*session.Session, error) {
			sess, _ := live.Get(id)
			return sess, nil
		}
	}
	return view
}

// SchemaVersion is the version of the database layout this release reads and
// writes, kept in the file as SQLite's user_version. Raise it in the same
// change as any migration an older release could not read correctly. A
// database with a higher number was opened by a newer release and is
// refused: this binary cannot know what that release changed.
//
// Releases up to v0.36.0 neither wrote nor checked it, so their databases
// carry 0 and they start on any database without complaint.
const SchemaVersion = 1

// NewSQLiteStore creates a new SQLite-backed storage
func NewSQLiteStore(dbPath string) (*SQLiteStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// SQLite supports only one writer at a time. Serialize all access to
	// prevent "database is locked" errors under concurrent load.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0) // connections don't expire

	// Check the schema version before anything is written, WAL mode included.
	var found int
	if err := db.QueryRow("PRAGMA user_version").Scan(&found); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to read the database schema version: %w", err)
	}
	if found > SchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("the database at %s was written by a newer ELIDA release (schema version %d; this release understands up to %d): "+
			"run that release again, or restore the backup taken before the update", dbPath, found, SchemaVersion)
	}

	// Enable WAL mode for better concurrent performance
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to enable WAL mode: %w", err)
	}

	store := &SQLiteStore{db: db, history: &historyWriter{}}

	if err := store.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}
	if found != SchemaVersion {
		// PRAGMA takes no bound parameter; the value is a compile-time constant.
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("failed to record the database schema version: %w", err)
		}
	}

	slog.Info("SQLite storage initialized", "path", dbPath)
	return store, nil
}

// migrate creates the necessary tables
func (s *SQLiteStore) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		state TEXT NOT NULL,
		start_time DATETIME NOT NULL,
		end_time DATETIME NOT NULL,
		duration_ms INTEGER NOT NULL,
		request_count INTEGER NOT NULL DEFAULT 0,
		bytes_in INTEGER NOT NULL DEFAULT 0,
		bytes_out INTEGER NOT NULL DEFAULT 0,
		tokens_in INTEGER NOT NULL DEFAULT 0,
		tokens_out INTEGER NOT NULL DEFAULT 0,
		tokens_cached INTEGER NOT NULL DEFAULT 0,
		cache_by_backend TEXT,
		backend TEXT NOT NULL,
		client_addr TEXT NOT NULL,
		metadata TEXT,
		captured_content TEXT,
		violations TEXT,
		fingerprint_distance REAL DEFAULT 0,
		fingerprint_bucket TEXT DEFAULT '',
		fingerprint_class TEXT DEFAULT '',
		semantic_shadow TEXT DEFAULT '',
		semantic_decisions TEXT DEFAULT '',
		correlation_shadow TEXT DEFAULT '',
		panel_opinions TEXT DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_sessions_start_time ON sessions(start_time);
	CREATE INDEX IF NOT EXISTS idx_sessions_end_time ON sessions(end_time);
	CREATE INDEX IF NOT EXISTS idx_sessions_state ON sessions(state);
	CREATE INDEX IF NOT EXISTS idx_sessions_backend ON sessions(backend);

	-- An outcome belongs to one instance of a named session. SaveSession
	-- replaces rows even for the same instance, so keep matches on resave.
	CREATE TABLE IF NOT EXISTS session_outcomes (
		session_id TEXT NOT NULL,
		start_time DATETIME NOT NULL,
		evaluator TEXT NOT NULL,
		result TEXT NOT NULL,
		recorded_at DATETIME NOT NULL,
		PRIMARY KEY (session_id, evaluator)
	);
	CREATE TRIGGER IF NOT EXISTS expire_session_outcomes AFTER DELETE ON sessions
	BEGIN
		DELETE FROM session_outcomes WHERE session_id=OLD.id;
	END;

	CREATE TABLE IF NOT EXISTS experiments (
		seq INTEGER PRIMARY KEY,
		client TEXT NOT NULL,
		evaluator TEXT NOT NULL,
		experiment_id TEXT NOT NULL,
		problem_id TEXT NOT NULL,
		recorded_at DATETIME NOT NULL,
		payload TEXT NOT NULL,
		UNIQUE (client, evaluator, experiment_id)
	);
	CREATE INDEX IF NOT EXISTS idx_experiment_history ON experiments(client, evaluator, problem_id, seq);
	CREATE INDEX IF NOT EXISTS idx_experiment_retention ON experiments(recorded_at);

	CREATE TABLE IF NOT EXISTS recommendations (
		client TEXT NOT NULL,
		evaluator TEXT NOT NULL,
		proposal_id TEXT NOT NULL,
		evidence_id TEXT NOT NULL,
		approval_id TEXT NOT NULL DEFAULT '',
		check_id TEXT NOT NULL DEFAULT '',
		payload TEXT NOT NULL,
		PRIMARY KEY (client, evaluator, proposal_id)
	);
	CREATE TRIGGER IF NOT EXISTS expire_recommendations AFTER DELETE ON experiments
	BEGIN
		DELETE FROM recommendations WHERE client=OLD.client AND evaluator=OLD.evaluator
			AND OLD.experiment_id IN (evidence_id,approval_id,check_id);
	END;

	-- Voice session CDR table
	CREATE TABLE IF NOT EXISTS voice_sessions (
		id TEXT PRIMARY KEY,
		parent_session_id TEXT NOT NULL,
		state TEXT NOT NULL,
		start_time DATETIME NOT NULL,
		answer_time DATETIME,
		end_time DATETIME,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		audio_duration_ms INTEGER NOT NULL DEFAULT 0,
		turn_count INTEGER NOT NULL DEFAULT 0,
		model TEXT,
		voice TEXT,
		language TEXT,
		protocol TEXT,
		audio_bytes_in INTEGER NOT NULL DEFAULT 0,
		audio_bytes_out INTEGER NOT NULL DEFAULT 0,
		metadata TEXT,
		transcript TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_voice_sessions_parent ON voice_sessions(parent_session_id);
	CREATE INDEX IF NOT EXISTS idx_voice_sessions_start_time ON voice_sessions(start_time);
	CREATE INDEX IF NOT EXISTS idx_voice_sessions_state ON voice_sessions(state);

	-- TTS (Text-to-Speech) request table
	CREATE TABLE IF NOT EXISTS tts_requests (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		timestamp DATETIME NOT NULL,
		provider TEXT NOT NULL,
		model TEXT,
		voice TEXT,
		text TEXT,
		text_length INTEGER NOT NULL DEFAULT 0,
		response_bytes INTEGER NOT NULL DEFAULT 0,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		status_code INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_tts_session ON tts_requests(session_id);
	CREATE INDEX IF NOT EXISTS idx_tts_timestamp ON tts_requests(timestamp);
	CREATE INDEX IF NOT EXISTS idx_tts_provider ON tts_requests(provider);

	-- Events table (immutable audit log)
	CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp DATETIME NOT NULL,
		event_type TEXT NOT NULL,
		session_id TEXT NOT NULL,
		severity TEXT,
		data TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id);
	CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events(timestamp);
	CREATE INDEX IF NOT EXISTS idx_events_type ON events(event_type);
	CREATE INDEX IF NOT EXISTS idx_events_severity ON events(severity);

	-- SDR integrity table (Merkle root for finalized AI Session Detail Records)
	CREATE TABLE IF NOT EXISTS sdr_integrity (
		session_id TEXT PRIMARY KEY,
		algorithm TEXT NOT NULL,
		canonicalization_version TEXT NOT NULL,
		event_count INTEGER NOT NULL,
		root_hash TEXT NOT NULL,
		leaf_hashes_json TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_sdr_integrity_created_at ON sdr_integrity(created_at);
	`

	_, err := s.db.Exec(schema + agentEventSchema)
	if err != nil {
		return err
	}

	for _, migration := range []string{
		"ALTER TABLE agent_events ADD COLUMN operation_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN runner_ref TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN record_ref TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN mcp_server TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN mcp_revision TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN delivery_withheld INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE agent_events ADD COLUMN a2a_agent TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN a2a_policy_sha256 TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN a2a_task_ref TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN a2a_context_ref TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE agent_events ADD COLUMN a2a_update INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE agent_events ADD COLUMN a2a_budget_limit INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE agent_events ADD COLUMN a2a_budget_used INTEGER NOT NULL DEFAULT 0",
	} {
		if _, err = s.db.Exec(migration); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("adding tool operation evidence: %w", err)
		}
	}
	if _, err = s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS agent_draft_result ON agent_events(operation_id)
		WHERE kind IN ('draft_succeeded','draft_failed','draft_canceled')`); err != nil {
		return err
	}
	// Instruction file integrity table
	instructionSchema := `
	CREATE TABLE IF NOT EXISTS instruction_files (
		hash TEXT PRIMARY KEY,
		file_type TEXT NOT NULL,
		confidence TEXT NOT NULL,
		source_path TEXT,
		content TEXT NOT NULL,
		scan_status TEXT NOT NULL,
		scan_results TEXT,
		first_seen DATETIME NOT NULL,
		last_seen DATETIME NOT NULL,
		session_count INTEGER DEFAULT 1,
		prev_hash TEXT,
		diff TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_instruction_files_type ON instruction_files(file_type);
	CREATE INDEX IF NOT EXISTS idx_instruction_files_status ON instruction_files(scan_status);
	CREATE INDEX IF NOT EXISTS idx_instruction_files_first_seen ON instruction_files(first_seen);
	`
	if _, err := s.db.Exec(instructionSchema); err != nil {
		return fmt.Errorf("instruction_files migration: %w", err)
	}

	// One row per version of a named instruction file, across sessions and
	// restarts. diff holds counts and rule names only, never text.
	pathVersionSchema := `
	CREATE TABLE IF NOT EXISTS instruction_path_versions (
		source_path TEXT NOT NULL,
		hash        TEXT NOT NULL,
		prev_hash   TEXT,
		first_seen  DATETIME NOT NULL,
		last_seen   DATETIME NOT NULL,
		change_type TEXT NOT NULL,
		caused      INTEGER NOT NULL DEFAULT 0,
		cause_tool  TEXT,
		diff        TEXT,
		PRIMARY KEY (source_path, hash)
	);
	CREATE INDEX IF NOT EXISTS idx_instruction_path_versions_last_seen ON instruction_path_versions(last_seen);
	`
	if _, err := s.db.Exec(pathVersionSchema); err != nil {
		return fmt.Errorf("instruction_path_versions migration: %w", err)
	}

	// Add instruction columns to sessions table (idempotent — ignore "duplicate column" errors)
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN instruction_hash TEXT")
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN instruction_file_type TEXT")

	// Add fingerprint columns to sessions table (idempotent — ignore "duplicate column" errors)
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN fingerprint_distance REAL DEFAULT 0")
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN fingerprint_bucket TEXT DEFAULT ''")
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN fingerprint_class TEXT DEFAULT ''")

	// Add the semantic shadow column (idempotent — ignore "duplicate column" errors)
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN semantic_shadow TEXT DEFAULT ''")

	// Per-decision semantic records (idempotent — ignore "duplicate column" errors)
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN semantic_decisions TEXT DEFAULT ''")

	// Shadow-mode correlation matches (idempotent — ignore "duplicate column" errors)
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN correlation_shadow TEXT DEFAULT ''")

	// Per-member behavioral-panel opinions (idempotent — ignore "duplicate column" errors)
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN panel_opinions TEXT DEFAULT ''")

	// History carried from earlier sessions with the same ID (see
	// SaveSession). Idempotent — ignore "duplicate column" errors.
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN prior_history TEXT DEFAULT ''")

	// The session's failover record (failoverColumn). Idempotent — ignore
	// "duplicate column" errors.
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN failover TEXT DEFAULT ''")

	// Token counts, so they outlive the session. Idempotent — ignore
	// "duplicate column" errors.
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN tokens_in INTEGER NOT NULL DEFAULT 0")
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN tokens_out INTEGER NOT NULL DEFAULT 0")
	_, _ = s.db.Exec("ALTER TABLE sessions ADD COLUMN tokens_cached INTEGER NOT NULL DEFAULT 0")
	if _, err := s.db.Exec("ALTER TABLE sessions ADD COLUMN cache_by_backend TEXT"); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return fmt.Errorf("adding cache coverage: %w", err)
	}

	return nil
}

// SaveSession saves a session record, keyed by session ID.
//
// Session IDs are reusable: a TimedOut or Completed session's ID can start a
// new session (session.Manager.GetOrCreate). A plain replace would then
// erase the earlier session's history. So, inside one transaction,
// SaveSession reads the stored row. When its start_time differs from
// record.StartTime the stored row belongs to an earlier session, and its
// violations, captured content, semantic shadow decisions and per-decision
// semantic records become the carried "prior history". A save of the same
// session (equal start_time, e.g. the proxy's flagged-session save followed
// by the session-end save) keeps the prior history already carried. The written lists are the
// record's own entries merged with the prior history; mergeHistory documents
// the deduplication and the caps.
//
// Panel opinions are deliberately not part of that history: they describe
// one session instance's behavior, so the latest instance's opinions replace
// the stored ones outright (and an instance with none clears them).
//
// The Redis session store (session.RedisStore) holds live session state
// only, never this history (no violations, captures, shadow decisions or
// semantic decision records), so there is nothing to merge there.
func (s *SQLiteStore) SaveSession(record SessionRecord) error {
	// A flagged save for a reused ID must not overtake its queued ending.
	s.history.mu.Lock()
	defer s.history.mu.Unlock()
	if s.history.pendingFor(record.ID) {
		return errHistoryPending
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := saveSession(tx, record); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}

	return nil
}

func saveSession(tx *sql.Tx, record SessionRecord) error {
	prior, evidenceOnly, err := loadPriorHistory(tx, &record)
	if err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}
	record, prior = mergeHistory(record, prior)
	violations, err := json.Marshal(record.Violations)
	if err != nil {
		return fmt.Errorf("encoding session violations: %w", err)
	}
	capturedContent, err := json.Marshal(record.CapturedContent)
	if err != nil {
		return fmt.Errorf("encoding captures: %w", err)
	}

	semanticShadow, err := json.Marshal(record.SemanticShadow)
	if err != nil {
		return fmt.Errorf("encoding semantic shadow: %w", err)
	}

	semanticDecisions, err := json.Marshal(semanticDecisionsColumn{Decisions: record.SemanticDecisions, Dropped: record.SemanticDecisionsDropped})
	if err != nil {
		return fmt.Errorf("encoding semantic decisions: %w", err)
	}

	correlationShadow, err := json.Marshal(record.CorrelationShadow)
	if err != nil {
		return fmt.Errorf("encoding correlation shadow: %w", err)
	}

	priorJSON, err := json.Marshal(prior)
	if err != nil {
		return fmt.Errorf("encoding prior history: %w", err)
	}

	if evidenceOnly {
		_, err = tx.Exec(`UPDATE sessions SET violations = ?, captured_content = ?, semantic_shadow = ?,
			semantic_decisions = ?, correlation_shadow = ?, prior_history = ? WHERE id = ?`,
			string(violations), string(capturedContent), string(semanticShadow), string(semanticDecisions),
			string(correlationShadow), string(priorJSON), record.ID)
		return err
	}
	cacheJSON, err := json.Marshal(record.CacheByBackend)
	if err != nil {
		return fmt.Errorf("encoding cache coverage: %w", err)
	}
	metadata, err := json.Marshal(record.Metadata)
	if err != nil {
		metadata = []byte("{}")
	}

	// A session with no opinions stores the empty string rather than "null",
	// keeping rows written before the panel existed indistinguishable from
	// rows whose panel seated nothing (see unmarshalJSON).
	panelOpinions := ""
	if len(record.PanelOpinions) > 0 {
		raw, merr := json.Marshal(record.PanelOpinions)
		if merr != nil {
			raw = []byte("[]")
		}
		panelOpinions = string(raw)
	}

	// Sessions without agreement or failover metadata store an empty string, like rows
	// written before the column existed (see unmarshalJSON).
	failover := ""
	if record.LastTermsFinding != nil || record.Agreement != nil || len(record.FailoverEvents) > 0 || len(record.TranslationDropped) > 0 {
		raw, merr := json.Marshal(failoverColumn{LastTermsFinding: record.LastTermsFinding, Agreement: record.Agreement, Events: record.FailoverEvents, Dropped: record.TranslationDropped})
		if merr == nil {
			failover = string(raw)
		}
	}

	_, err = tx.Exec(`
		INSERT OR REPLACE INTO sessions
		(id, state, start_time, end_time, duration_ms, request_count, bytes_in, bytes_out, backend, client_addr, metadata, captured_content, violations, fingerprint_distance, fingerprint_bucket, fingerprint_class, semantic_shadow, semantic_decisions, correlation_shadow, panel_opinions, prior_history, tokens_in, tokens_out, tokens_cached, cache_by_backend, failover)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID,
		record.State,
		record.StartTime,
		record.EndTime,
		record.DurationMs,
		record.RequestCount,
		record.BytesIn,
		record.BytesOut,
		record.Backend,
		record.ClientAddr,
		string(metadata),
		string(capturedContent),
		string(violations),
		record.FingerprintDistance,
		record.FingerprintBucket,
		record.FingerprintClass,
		string(semanticShadow),
		string(semanticDecisions),
		string(correlationShadow),
		panelOpinions,
		string(priorJSON),
		record.TokensIn,
		record.TokensOut,
		record.TokensCached,
		string(cacheJSON),
		failover,
	)
	if err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}
	return nil
}

// GetSession retrieves a session by ID
func (s *SQLiteStore) GetSession(id string) (*SessionRecord, error) {
	return s.GetSessionCtx(context.Background(), id)
}

// GetSessionCtx retrieves a session by ID using the provided context.
func (s *SQLiteStore) GetSessionCtx(ctx context.Context, id string) (*SessionRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, state, start_time, end_time, duration_ms, request_count, bytes_in, bytes_out, backend, client_addr, metadata, captured_content, violations, fingerprint_distance, fingerprint_bucket, fingerprint_class, semantic_shadow, semantic_decisions, correlation_shadow, panel_opinions, tokens_in, tokens_out, tokens_cached, cache_by_backend, failover
		FROM sessions WHERE id = ?`, id)

	var record SessionRecord
	var metadataStr, capturedStr, violationsStr, cacheStr sql.NullString
	var fingerprintDistance sql.NullFloat64
	var fingerprintBucket, fingerprintClass sql.NullString
	var semanticShadowStr, semanticDecisionsStr, correlationShadowStr, panelOpinionsStr, failoverStr sql.NullString
	err := row.Scan(
		&record.ID,
		&record.State,
		&record.StartTime,
		&record.EndTime,
		&record.DurationMs,
		&record.RequestCount,
		&record.BytesIn,
		&record.BytesOut,
		&record.Backend,
		&record.ClientAddr,
		&metadataStr,
		&capturedStr,
		&violationsStr,
		&fingerprintDistance,
		&fingerprintBucket,
		&fingerprintClass,
		&semanticShadowStr,
		&semanticDecisionsStr,
		&correlationShadowStr,
		&panelOpinionsStr,
		&record.TokensIn,
		&record.TokensOut,
		&record.TokensCached,
		&cacheStr,
		&failoverStr,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}
	if fingerprintDistance.Valid {
		record.FingerprintDistance = fingerprintDistance.Float64
	}
	if fingerprintBucket.Valid {
		record.FingerprintBucket = fingerprintBucket.String
	}
	if fingerprintClass.Valid {
		record.FingerprintClass = fingerprintClass.String
	}

	unmarshalJSON(cacheStr, &record.CacheByBackend, "cache_by_backend", record.ID)
	unmarshalJSON(metadataStr, &record.Metadata, "metadata", record.ID)
	unmarshalJSON(capturedStr, &record.CapturedContent, "captured_content", record.ID)
	unmarshalJSON(violationsStr, &record.Violations, "violations", record.ID)
	unmarshalJSON(semanticShadowStr, &record.SemanticShadow, "semantic_shadow", record.ID)
	// NULL or '' (rows written before the column existed) loads as no
	// decisions; see unmarshalJSON.
	var sd semanticDecisionsColumn
	unmarshalJSON(semanticDecisionsStr, &sd, "semantic_decisions", record.ID)
	record.SemanticDecisions = sd.Decisions
	record.SemanticDecisionsDropped = sd.Dropped
	unmarshalJSON(correlationShadowStr, &record.CorrelationShadow, "correlation_shadow", record.ID)
	// NULL or '' (rows written before the column existed, and sessions whose
	// panel seated nothing) loads as no opinions; see unmarshalJSON.
	unmarshalJSON(panelOpinionsStr, &record.PanelOpinions, "panel_opinions", record.ID)
	var fo failoverColumn
	unmarshalJSON(failoverStr, &fo, "failover", record.ID)
	record.LastTermsFinding = fo.LastTermsFinding
	record.Agreement = fo.Agreement
	record.FailoverEvents, record.TranslationDropped = fo.Events, fo.Dropped

	integrity, integrityErr := s.GetSDRIntegrity(ctx, record.ID)
	if integrityErr != nil {
		slog.Debug("failed to load SDR integrity metadata", "session_id", record.ID, "error", integrityErr)
	} else {
		record.Integrity = integrity
	}

	return &record, nil
}

// ListSessionsOptions contains options for listing sessions
type ListSessionsOptions struct {
	Limit   int
	Offset  int
	State   string // Filter by state
	Backend string // Filter by backend
	Since   *time.Time
	Until   *time.Time
	// Flagged keeps only sessions that recorded at least one violation. A
	// flagged session's state is how it ended, so state cannot select them.
	Flagged bool
}

// flaggedClause matches rows whose violations column holds a non-empty JSON
// array. SaveSession writes "[]" for none; older rows may hold NULL or "null".
const flaggedClause = " AND violations IS NOT NULL AND violations NOT IN ('', '[]', 'null')"

// CountSessions returns the total number of sessions matching the filter options (ignoring Limit/Offset)
func (s *SQLiteStore) CountSessions(opts ListSessionsOptions) (int, error) {
	query := `SELECT COUNT(*) FROM sessions WHERE 1=1`
	args := []interface{}{}

	if opts.State != "" {
		query += " AND state = ?"
		args = append(args, opts.State)
	}
	if opts.Backend != "" {
		query += " AND backend = ?"
		args = append(args, opts.Backend)
	}
	if opts.Flagged {
		query += flaggedClause
	}
	if opts.Since != nil {
		query += " AND start_time >= ?"
		args = append(args, *opts.Since)
	}
	if opts.Until != nil {
		query += " AND start_time <= ?"
		args = append(args, *opts.Until)
	}

	var count int
	if err := s.db.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("failed to count sessions: %w", err)
	}
	return count, nil
}

// ListSessions retrieves sessions with filtering and pagination
func (s *SQLiteStore) ListSessions(opts ListSessionsOptions) ([]SessionRecord, error) {
	query := `
		SELECT id, state, start_time, end_time, duration_ms, request_count, bytes_in, bytes_out, backend, client_addr, metadata, captured_content, violations, fingerprint_distance, fingerprint_bucket, fingerprint_class, tokens_in, tokens_out, tokens_cached, cache_by_backend
		FROM sessions WHERE 1=1`

	args := []interface{}{}

	if opts.State != "" {
		query += " AND state = ?"
		args = append(args, opts.State)
	}
	if opts.Backend != "" {
		query += " AND backend = ?"
		args = append(args, opts.Backend)
	}
	if opts.Flagged {
		query += flaggedClause
	}
	if opts.Since != nil {
		query += " AND start_time >= ?"
		args = append(args, *opts.Since)
	}
	if opts.Until != nil {
		query += " AND start_time <= ?"
		args = append(args, *opts.Until)
	}

	query += " ORDER BY start_time DESC"

	if opts.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, opts.Limit)
	}
	if opts.Offset > 0 {
		query += " OFFSET ?"
		args = append(args, opts.Offset)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var records []SessionRecord
	for rows.Next() {
		var record SessionRecord
		var metadataStr, capturedStr, violationsStr, cacheStr sql.NullString
		var fingerprintDistance sql.NullFloat64
		var fingerprintBucket, fingerprintClass sql.NullString
		err := rows.Scan(
			&record.ID,
			&record.State,
			&record.StartTime,
			&record.EndTime,
			&record.DurationMs,
			&record.RequestCount,
			&record.BytesIn,
			&record.BytesOut,
			&record.Backend,
			&record.ClientAddr,
			&metadataStr,
			&capturedStr,
			&violationsStr,
			&fingerprintDistance,
			&fingerprintBucket,
			&fingerprintClass,
			&record.TokensIn,
			&record.TokensOut,
			&record.TokensCached,
			&cacheStr,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan session: %w", err)
		}

		unmarshalJSON(cacheStr, &record.CacheByBackend, "cache_by_backend", record.ID)
		unmarshalJSON(metadataStr, &record.Metadata, "metadata", record.ID)
		unmarshalJSON(capturedStr, &record.CapturedContent, "captured_content", record.ID)
		unmarshalJSON(violationsStr, &record.Violations, "violations", record.ID)
		if fingerprintDistance.Valid {
			record.FingerprintDistance = fingerprintDistance.Float64
		}
		if fingerprintBucket.Valid {
			record.FingerprintBucket = fingerprintBucket.String
		}
		if fingerprintClass.Valid {
			record.FingerprintClass = fingerprintClass.String
		}

		records = append(records, record)
	}

	return records, nil
}

// Stats represents aggregate statistics
type Stats struct {
	TotalSessions     int64            `json:"total_sessions"`
	TotalRequests     int64            `json:"total_requests"`
	TotalBytesIn      int64            `json:"total_bytes_in"`
	TotalBytesOut     int64            `json:"total_bytes_out"`
	AvgDurationMs     float64          `json:"avg_duration_ms"`
	AvgRequestCount   float64          `json:"avg_request_count"`
	SessionsByState   map[string]int64 `json:"sessions_by_state"`
	SessionsByBackend map[string]int64 `json:"sessions_by_backend"`
}

// GetStats retrieves aggregate statistics
func (s *SQLiteStore) GetStats(since *time.Time) (*Stats, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stats := &Stats{
		SessionsByState:   make(map[string]int64),
		SessionsByBackend: make(map[string]int64),
	}

	// Build base WHERE clause
	whereClause := "WHERE 1=1"
	args := []interface{}{}
	if since != nil {
		whereClause += " AND start_time >= ?"
		args = append(args, *since)
	}

	// Get aggregate stats
	row := tx.QueryRow(fmt.Sprintf(`
		SELECT
			COUNT(*),
			COALESCE(SUM(request_count), 0),
			COALESCE(SUM(bytes_in), 0),
			COALESCE(SUM(bytes_out), 0),
			COALESCE(AVG(duration_ms), 0),
			COALESCE(AVG(request_count), 0)
		FROM sessions %s`, whereClause), args...)

	if err = row.Scan(
		&stats.TotalSessions,
		&stats.TotalRequests,
		&stats.TotalBytesIn,
		&stats.TotalBytesOut,
		&stats.AvgDurationMs,
		&stats.AvgRequestCount,
	); err != nil {
		return nil, fmt.Errorf("failed to get aggregate stats: %w", err)
	}

	// Get sessions by state
	rows, err := tx.Query(fmt.Sprintf(`
		SELECT state, COUNT(*) FROM sessions %s GROUP BY state`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get state stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var state string
		var count int64
		if scanErr := rows.Scan(&state, &count); scanErr != nil {
			return nil, scanErr
		}
		stats.SessionsByState[state] = count
	}

	// Get sessions by backend
	rows, err = tx.Query(fmt.Sprintf(`
		SELECT backend, COUNT(*) FROM sessions %s GROUP BY backend`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get backend stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var backend string
		var count int64
		if err := rows.Scan(&backend, &count); err != nil {
			return nil, err
		}
		stats.SessionsByBackend[backend] = count
	}

	return stats, nil
}

// TimeSeriesPoint represents a point in a time series
type TimeSeriesPoint struct {
	Timestamp    time.Time `json:"timestamp"`
	SessionCount int64     `json:"session_count"`
	RequestCount int64     `json:"request_count"`
	BytesIn      int64     `json:"bytes_in"`
	BytesOut     int64     `json:"bytes_out"`
}

// GetTimeSeries retrieves time series data for the dashboard
func (s *SQLiteStore) GetTimeSeries(since time.Time, interval string) ([]TimeSeriesPoint, error) {
	// start_time is persisted in a format SQLite's own date functions cannot parse
	// directly: legacy rows use Go's time.Time.String() ("... -0400 EDT m=+<mono>")
	// and current rows use the modernc driver's RFC3339 ("...T...-04:00"); datetime()
	// returns NULL on both, which previously made every bucket 'unknown' and dropped
	// all rows via the HAVING clause. Normalize to a bare "YYYY-MM-DD HH:MM:SS" — take
	// the first 19 chars (drops fractional seconds, tz, and any monotonic-clock tail)
	// and unify the T/space date separator — so strftime() can bucket every format,
	// with no data migration required. See .kerno/FINDINGS.md (F-4).
	//
	// The bucket string is a wall-clock time in the zone the rows were written
	// in, not UTC. Each bucket's zone is read back from one of its rows' stored
	// timestamps, so the returned Timestamp is the bucket's actual instant.
	//
	// The SQL below is a single static statement: the bucket granularity is
	// supplied as strftime()'s format via a bind parameter, so no part of the
	// query is assembled from Go values.
	const query = `
		SELECT
			COALESCE(strftime(?, replace(substr(start_time, 1, 19), 'T', ' ')), 'unknown') as bucket,
			COUNT(*) as session_count,
			COALESCE(SUM(request_count), 0) as request_count,
			COALESCE(SUM(bytes_in), 0) as bytes_in,
			COALESCE(SUM(bytes_out), 0) as bytes_out,
			MIN(start_time) as sample_start
		FROM sessions
		WHERE replace(substr(start_time, 1, 19), 'T', ' ') >= ?
		GROUP BY bucket
		HAVING bucket != 'unknown'
		ORDER BY bucket ASC`

	// Bucket granularity, chosen from a fixed set — never taken from the caller verbatim.
	var bucketFormat string
	switch interval {
	case "day":
		bucketFormat = "%Y-%m-%d"
	case "minute":
		bucketFormat = "%Y-%m-%d %H:%M:00"
	case "hour":
		bucketFormat = "%Y-%m-%d %H:00:00"
	default:
		bucketFormat = "%Y-%m-%d %H:00:00" // default to hourly
	}

	// Bind `since` in the same normalized wall-clock form the WHERE compares against.
	rows, err := s.db.Query(query, bucketFormat, since.Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, fmt.Errorf("failed to get time series: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var points []TimeSeriesPoint
	for rows.Next() {
		var point TimeSeriesPoint
		var bucket, sample string
		if err := rows.Scan(&bucket, &point.SessionCount, &point.RequestCount, &point.BytesIn, &point.BytesOut, &sample); err != nil {
			return nil, err
		}
		loc := storedTimeLocation(sample)
		point.Timestamp, _ = time.ParseInLocation("2006-01-02 15:04:05", bucket, loc)
		if point.Timestamp.IsZero() {
			point.Timestamp, _ = time.ParseInLocation("2006-01-02", bucket, loc)
		}
		points = append(points, point)
	}

	return points, nil
}

// storedTimeLocation returns the zone of a start_time as stored: RFC3339 from
// the current driver ("2026-12-06T00:22:42.26-05:00") or Go's Time.String()
// from legacy rows ("2026-12-06 00:22:42.26 -0500 EST m=+1.0"). Anything it
// cannot parse falls back to the server's local zone, which is the zone rows
// are written in.
func storedTimeLocation(stored string) *time.Location {
	if i := strings.Index(stored, " m="); i >= 0 {
		stored = stored[:i]
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999 -0700 MST", "2006-01-02 15:04:05.999999999-07:00"} {
		if t, err := time.Parse(layout, stored); err == nil {
			return t.Location()
		}
	}
	return time.Local
}

// DB returns the underlying database handle for shared use by subsystems.
func (s *SQLiteStore) DB() *sql.DB {
	return s.db
}

// Close closes the database connection
func (s *SQLiteStore) Close() error {
	return errors.Join(s.closeHistory(), s.db.Close())
}

// SaveVoiceSession saves a voice session record (CDR with transcript)
func (s *SQLiteStore) SaveVoiceSession(record VoiceSessionRecord) error {
	metadata, err := json.Marshal(record.Metadata)
	if err != nil {
		metadata = []byte("{}")
	}

	transcript, err := json.Marshal(record.Transcript)
	if err != nil {
		transcript = []byte("[]")
	}

	_, err = s.db.Exec(`
		INSERT OR REPLACE INTO voice_sessions
		(id, parent_session_id, state, start_time, answer_time, end_time, duration_ms, audio_duration_ms, turn_count, model, voice, language, protocol, audio_bytes_in, audio_bytes_out, metadata, transcript)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID,
		record.ParentSessionID,
		record.State,
		record.StartTime,
		record.AnswerTime,
		record.EndTime,
		record.DurationMs,
		record.AudioDurationMs,
		record.TurnCount,
		record.Model,
		record.Voice,
		record.Language,
		record.Protocol,
		record.AudioBytesIn,
		record.AudioBytesOut,
		string(metadata),
		string(transcript),
	)
	if err != nil {
		return fmt.Errorf("failed to save voice session: %w", err)
	}

	slog.Debug("voice session saved to history",
		"voice_session_id", record.ID,
		"parent_session_id", record.ParentSessionID,
		"state", record.State,
		"transcript_entries", len(record.Transcript),
	)
	return nil
}

// GetVoiceSession retrieves a voice session by ID
func (s *SQLiteStore) GetVoiceSession(id string) (*VoiceSessionRecord, error) {
	row := s.db.QueryRow(`
		SELECT id, parent_session_id, state, start_time, answer_time, end_time, duration_ms, audio_duration_ms, turn_count, model, voice, language, protocol, audio_bytes_in, audio_bytes_out, metadata, transcript
		FROM voice_sessions WHERE id = ?`, id)

	var record VoiceSessionRecord
	var answerTime, endTime sql.NullTime
	var model, voice, language, protocol sql.NullString
	var metadataStr, transcriptStr sql.NullString

	err := row.Scan(
		&record.ID,
		&record.ParentSessionID,
		&record.State,
		&record.StartTime,
		&answerTime,
		&endTime,
		&record.DurationMs,
		&record.AudioDurationMs,
		&record.TurnCount,
		&model,
		&voice,
		&language,
		&protocol,
		&record.AudioBytesIn,
		&record.AudioBytesOut,
		&metadataStr,
		&transcriptStr,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get voice session: %w", err)
	}

	if answerTime.Valid {
		record.AnswerTime = &answerTime.Time
	}
	if endTime.Valid {
		record.EndTime = &endTime.Time
	}
	if model.Valid {
		record.Model = model.String
	}
	if voice.Valid {
		record.Voice = voice.String
	}
	if language.Valid {
		record.Language = language.String
	}
	if protocol.Valid {
		record.Protocol = protocol.String
	}
	unmarshalJSON(metadataStr, &record.Metadata, "metadata", record.ID)
	unmarshalJSON(transcriptStr, &record.Transcript, "transcript", record.ID)

	return &record, nil
}

// ListVoiceSessionsOptions contains options for listing voice sessions
type ListVoiceSessionsOptions struct {
	Limit           int
	Offset          int
	ParentSessionID string // Filter by parent HTTP session
	State           string
	Since           *time.Time
	Until           *time.Time
}

// ListVoiceSessions retrieves voice sessions with filtering and pagination
func (s *SQLiteStore) ListVoiceSessions(opts ListVoiceSessionsOptions) ([]VoiceSessionRecord, error) {
	query := `
		SELECT id, parent_session_id, state, start_time, answer_time, end_time, duration_ms, audio_duration_ms, turn_count, model, voice, language, protocol, audio_bytes_in, audio_bytes_out, metadata, transcript
		FROM voice_sessions WHERE 1=1`

	args := []interface{}{}

	if opts.ParentSessionID != "" {
		query += " AND parent_session_id = ?"
		args = append(args, opts.ParentSessionID)
	}
	if opts.State != "" {
		query += " AND state = ?"
		args = append(args, opts.State)
	}
	if opts.Since != nil {
		query += " AND start_time >= ?"
		args = append(args, *opts.Since)
	}
	if opts.Until != nil {
		query += " AND start_time <= ?"
		args = append(args, *opts.Until)
	}

	query += " ORDER BY start_time DESC"

	if opts.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, opts.Limit)
	}
	if opts.Offset > 0 {
		query += " OFFSET ?"
		args = append(args, opts.Offset)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list voice sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var records []VoiceSessionRecord
	for rows.Next() {
		var record VoiceSessionRecord
		var answerTime, endTime sql.NullTime
		var model, voice, language, protocol sql.NullString
		var metadataStr, transcriptStr sql.NullString

		err := rows.Scan(
			&record.ID,
			&record.ParentSessionID,
			&record.State,
			&record.StartTime,
			&answerTime,
			&endTime,
			&record.DurationMs,
			&record.AudioDurationMs,
			&record.TurnCount,
			&model,
			&voice,
			&language,
			&protocol,
			&record.AudioBytesIn,
			&record.AudioBytesOut,
			&metadataStr,
			&transcriptStr,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan voice session: %w", err)
		}

		if answerTime.Valid {
			record.AnswerTime = &answerTime.Time
		}
		if endTime.Valid {
			record.EndTime = &endTime.Time
		}
		if model.Valid {
			record.Model = model.String
		}
		if voice.Valid {
			record.Voice = voice.String
		}
		if language.Valid {
			record.Language = language.String
		}
		if protocol.Valid {
			record.Protocol = protocol.String
		}
		unmarshalJSON(metadataStr, &record.Metadata, "metadata", record.ID)
		unmarshalJSON(transcriptStr, &record.Transcript, "transcript", record.ID)

		records = append(records, record)
	}

	return records, nil
}

// GetVoiceSessionsByParent retrieves all voice sessions for a parent HTTP session
func (s *SQLiteStore) GetVoiceSessionsByParent(parentSessionID string) ([]VoiceSessionRecord, error) {
	return s.ListVoiceSessions(ListVoiceSessionsOptions{
		ParentSessionID: parentSessionID,
	})
}

// VoiceStats represents aggregate statistics for voice sessions
type VoiceStats struct {
	TotalSessions      int64            `json:"total_sessions"`
	TotalAudioMs       int64            `json:"total_audio_ms"`
	TotalTurns         int64            `json:"total_turns"`
	AvgDurationMs      float64          `json:"avg_duration_ms"`
	AvgTurnsPerSession float64          `json:"avg_turns_per_session"`
	SessionsByState    map[string]int64 `json:"sessions_by_state"`
	SessionsByModel    map[string]int64 `json:"sessions_by_model"`
}

// GetVoiceStats retrieves aggregate statistics for voice sessions
func (s *SQLiteStore) GetVoiceStats(since *time.Time) (*VoiceStats, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stats := &VoiceStats{
		SessionsByState: make(map[string]int64),
		SessionsByModel: make(map[string]int64),
	}

	whereClause := "WHERE 1=1"
	args := []interface{}{}
	if since != nil {
		whereClause += " AND start_time >= ?"
		args = append(args, *since)
	}

	row := tx.QueryRow(fmt.Sprintf(`
		SELECT
			COUNT(*),
			COALESCE(SUM(audio_duration_ms), 0),
			COALESCE(SUM(turn_count), 0),
			COALESCE(AVG(duration_ms), 0),
			COALESCE(AVG(turn_count), 0)
		FROM voice_sessions %s`, whereClause), args...)

	if err = row.Scan(
		&stats.TotalSessions,
		&stats.TotalAudioMs,
		&stats.TotalTurns,
		&stats.AvgDurationMs,
		&stats.AvgTurnsPerSession,
	); err != nil {
		return nil, fmt.Errorf("failed to get voice stats: %w", err)
	}

	// Sessions by state
	rows, err := tx.Query(fmt.Sprintf(`
		SELECT state, COUNT(*) FROM voice_sessions %s GROUP BY state`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get voice state stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var state string
		var count int64
		if scanErr := rows.Scan(&state, &count); scanErr != nil {
			return nil, scanErr
		}
		stats.SessionsByState[state] = count
	}

	// Sessions by model
	rows, err = tx.Query(fmt.Sprintf(`
		SELECT COALESCE(model, 'unknown'), COUNT(*) FROM voice_sessions %s GROUP BY model`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get voice model stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var model string
		var count int64
		if err := rows.Scan(&model, &count); err != nil {
			return nil, err
		}
		stats.SessionsByModel[model] = count
	}

	return stats, nil
}

// SaveTTSRequest saves a TTS request record
func (s *SQLiteStore) SaveTTSRequest(req TTSRequest) error {
	_, err := s.db.Exec(`
		INSERT INTO tts_requests
		(id, session_id, timestamp, provider, model, voice, text, text_length, response_bytes, duration_ms, status_code)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID,
		req.SessionID,
		req.Timestamp,
		req.Provider,
		req.Model,
		req.Voice,
		req.Text,
		req.TextLength,
		req.ResponseBytes,
		req.DurationMs,
		req.StatusCode,
	)
	if err != nil {
		return fmt.Errorf("failed to save TTS request: %w", err)
	}

	slog.Debug("TTS request saved",
		"id", req.ID,
		"session_id", req.SessionID,
		"provider", req.Provider,
		"text_length", req.TextLength,
	)
	return nil
}

// ListTTSRequestsOptions contains options for listing TTS requests
type ListTTSRequestsOptions struct {
	Limit     int
	Offset    int
	SessionID string
	Provider  string
	Since     *time.Time
	Until     *time.Time
}

// ListTTSRequests retrieves TTS requests with filtering
func (s *SQLiteStore) ListTTSRequests(opts ListTTSRequestsOptions) ([]TTSRequest, error) {
	query := `
		SELECT id, session_id, timestamp, provider, model, voice, text, text_length, response_bytes, duration_ms, status_code
		FROM tts_requests WHERE 1=1`

	args := []interface{}{}

	if opts.SessionID != "" {
		query += " AND session_id = ?"
		args = append(args, opts.SessionID)
	}
	if opts.Provider != "" {
		query += " AND provider = ?"
		args = append(args, opts.Provider)
	}
	if opts.Since != nil {
		query += " AND timestamp >= ?"
		args = append(args, *opts.Since)
	}
	if opts.Until != nil {
		query += " AND timestamp <= ?"
		args = append(args, *opts.Until)
	}

	query += " ORDER BY timestamp DESC"

	if opts.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, opts.Limit)
	}
	if opts.Offset > 0 {
		query += " OFFSET ?"
		args = append(args, opts.Offset)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list TTS requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var requests []TTSRequest
	for rows.Next() {
		var req TTSRequest
		var model, voice, text sql.NullString

		err := rows.Scan(
			&req.ID,
			&req.SessionID,
			&req.Timestamp,
			&req.Provider,
			&model,
			&voice,
			&text,
			&req.TextLength,
			&req.ResponseBytes,
			&req.DurationMs,
			&req.StatusCode,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan TTS request: %w", err)
		}

		if model.Valid {
			req.Model = model.String
		}
		if voice.Valid {
			req.Voice = voice.String
		}
		if text.Valid {
			req.Text = text.String
		}

		requests = append(requests, req)
	}

	return requests, nil
}

// GetTTSRequestsBySession retrieves all TTS requests for a session
func (s *SQLiteStore) GetTTSRequestsBySession(sessionID string) ([]TTSRequest, error) {
	return s.ListTTSRequests(ListTTSRequestsOptions{
		SessionID: sessionID,
	})
}

// SaveInstructionFile inserts or replaces an instruction file record.
func (s *SQLiteStore) SaveInstructionFile(record instruction.Record) error {
	scanResults, err := json.Marshal(record.ScanResults)
	if err != nil {
		scanResults = []byte("[]")
	}

	_, err = s.db.Exec(`
		INSERT OR REPLACE INTO instruction_files
		(hash, file_type, confidence, source_path, content, scan_status, scan_results, first_seen, last_seen, session_count, prev_hash, diff)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.Hash, record.FileType, record.Confidence, record.SourcePath,
		record.Content, record.ScanStatus, string(scanResults),
		record.FirstSeen, record.LastSeen, record.SessionCount,
		record.PrevHash, record.Diff,
	)
	return err
}

// GetInstructionFile retrieves an instruction file by hash.
func (s *SQLiteStore) GetInstructionFile(hash string) (*instruction.Record, error) {
	row := s.db.QueryRow(`
		SELECT hash, file_type, confidence, source_path, content, scan_status, scan_results,
		       first_seen, last_seen, session_count, prev_hash, diff
		FROM instruction_files WHERE hash = ?`, hash)

	var r instruction.Record
	var scanResultsStr, sourcePath, prevHash, diff sql.NullString
	err := row.Scan(&r.Hash, &r.FileType, &r.Confidence, &sourcePath,
		&r.Content, &r.ScanStatus, &scanResultsStr,
		&r.FirstSeen, &r.LastSeen, &r.SessionCount, &prevHash, &diff)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get instruction file: %w", err)
	}

	if sourcePath.Valid {
		r.SourcePath = sourcePath.String
	}
	if prevHash.Valid {
		r.PrevHash = prevHash.String
	}
	if diff.Valid {
		r.Diff = diff.String
	}
	unmarshalJSON(scanResultsStr, &r.ScanResults, "scan_results", r.Hash)
	return &r, nil
}

// IncrementInstructionFileSessionCount bumps the session count and updates last_seen.
func (s *SQLiteStore) IncrementInstructionFileSessionCount(hash string, lastSeen time.Time) error {
	_, err := s.db.Exec(`
		UPDATE instruction_files SET session_count = session_count + 1, last_seen = ?
		WHERE hash = ?`, lastSeen, hash)
	return err
}

// InstructionEvent wraps an instruction integrity event for the events table.
type InstructionEvent struct {
	Timestamp time.Time
	EventType string
	SessionID string
	Severity  string
	Data      map[string]interface{}
}

// SaveInstructionEvent writes an instruction integrity event to the events table.
func (s *SQLiteStore) SaveInstructionEvent(evt InstructionEvent) error {
	data, err := json.Marshal(evt.Data)
	if err != nil {
		data = []byte("{}")
	}
	_, err = s.db.Exec(`
		INSERT INTO events (timestamp, event_type, session_id, severity, data)
		VALUES (?, ?, ?, ?, ?)`,
		evt.Timestamp, evt.EventType, evt.SessionID, evt.Severity, string(data),
	)
	return err
}

// ListInstructionFiles returns instruction file records, optionally filtered.
func (s *SQLiteStore) ListInstructionFiles(fileType, scanStatus string) ([]instruction.Record, error) {
	query := `SELECT hash, file_type, confidence, source_path, content, scan_status, scan_results,
	                 first_seen, last_seen, session_count, prev_hash, diff
	          FROM instruction_files WHERE 1=1`
	args := []interface{}{}

	if fileType != "" {
		query += " AND file_type = ?"
		args = append(args, fileType)
	}
	if scanStatus != "" {
		query += " AND scan_status = ?"
		args = append(args, scanStatus)
	}
	query += " ORDER BY last_seen DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var records []instruction.Record
	for rows.Next() {
		var r instruction.Record
		var scanResultsStr, sourcePath, prevHash, diff sql.NullString
		if err := rows.Scan(&r.Hash, &r.FileType, &r.Confidence, &sourcePath,
			&r.Content, &r.ScanStatus, &scanResultsStr,
			&r.FirstSeen, &r.LastSeen, &r.SessionCount, &prevHash, &diff); err != nil {
			return nil, err
		}
		if sourcePath.Valid {
			r.SourcePath = sourcePath.String
		}
		if prevHash.Valid {
			r.PrevHash = prevHash.String
		}
		if diff.Valid {
			r.Diff = diff.String
		}
		unmarshalJSON(scanResultsStr, &r.ScanResults, "scan_results", r.Hash)
		records = append(records, r)
	}
	return records, rows.Err()
}

// pathVersionDiff is the JSON stored in instruction_path_versions.diff.
type pathVersionDiff struct {
	Known         bool     `json:"known"`
	LinesAdded    int      `json:"lines_added"`
	LinesRemoved  int      `json:"lines_removed"`
	AddedRuleHits []string `json:"added_rule_hits"`
}

// SaveInstructionPathVersion upserts one version on (source_path, hash).
// first_seen, prev_hash, change_type and diff stay as first written;
// last_seen only advances; caused never goes back from 1 to 0, and
// cause_tool is taken from the write that first sets it.
//
// Times are written in UTC. The driver stores them as time.Time.String(), so
// within one zone the text orders as the instant does; the last_seen
// comparison and ListInstructionPathVersions' ORDER BY rely on that.
func (s *SQLiteStore) SaveInstructionPathVersion(v instruction.PathVersion) error {
	hits := v.AddedRuleHits
	if hits == nil {
		hits = []string{}
	}
	diff, err := json.Marshal(pathVersionDiff{
		Known: v.DiffKnown, LinesAdded: v.LinesAdded, LinesRemoved: v.LinesRemoved, AddedRuleHits: hits,
	})
	if err != nil {
		return fmt.Errorf("marshal path version diff: %w", err)
	}
	caused := 0
	if v.Caused {
		caused = 1
	}
	_, err = s.db.Exec(`
		INSERT INTO instruction_path_versions
		(source_path, hash, prev_hash, first_seen, last_seen, change_type, caused, cause_tool, diff)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_path, hash) DO UPDATE SET
			last_seen = CASE WHEN excluded.last_seen > last_seen
			                 THEN excluded.last_seen ELSE last_seen END,
			cause_tool = CASE WHEN caused = 0 AND excluded.caused = 1
			                  THEN excluded.cause_tool ELSE cause_tool END,
			caused = MAX(caused, excluded.caused)`,
		v.SourcePath, v.Hash, v.PrevHash, v.FirstSeen.UTC(), v.LastSeen.UTC(),
		v.ChangeType, caused, v.CauseTool, string(diff),
	)
	return err
}

// ListInstructionPathVersions returns at most limit versions, newest
// last_seen first.
func (s *SQLiteStore) ListInstructionPathVersions(limit int) ([]instruction.PathVersion, error) {
	rows, err := s.db.Query(`
		SELECT source_path, hash, prev_hash, first_seen, last_seen, change_type, caused, cause_tool, diff
		FROM instruction_path_versions ORDER BY last_seen DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []instruction.PathVersion
	for rows.Next() {
		var v instruction.PathVersion
		var prevHash, causeTool, diffStr sql.NullString
		var caused int
		if err := rows.Scan(&v.SourcePath, &v.Hash, &prevHash, &v.FirstSeen, &v.LastSeen,
			&v.ChangeType, &caused, &causeTool, &diffStr); err != nil {
			return nil, err
		}
		v.PrevHash, v.CauseTool, v.Caused = prevHash.String, causeTool.String, caused != 0
		var d pathVersionDiff
		unmarshalJSON(diffStr, &d, "diff", v.SourcePath)
		v.DiffKnown, v.LinesAdded, v.LinesRemoved = d.Known, d.LinesAdded, d.LinesRemoved
		if len(d.AddedRuleHits) > 0 {
			v.AddedRuleHits = d.AddedRuleHits
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// TTSStats represents aggregate statistics for TTS requests
type TTSStats struct {
	TotalRequests      int64            `json:"total_requests"`
	TotalCharacters    int64            `json:"total_characters"`
	TotalResponseBytes int64            `json:"total_response_bytes"`
	AvgTextLength      float64          `json:"avg_text_length"`
	RequestsByProvider map[string]int64 `json:"requests_by_provider"`
	RequestsByVoice    map[string]int64 `json:"requests_by_voice"`
}

// GetTTSStats retrieves aggregate TTS statistics
func (s *SQLiteStore) GetTTSStats(since *time.Time) (*TTSStats, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stats := &TTSStats{
		RequestsByProvider: make(map[string]int64),
		RequestsByVoice:    make(map[string]int64),
	}

	whereClause := "WHERE 1=1"
	args := []interface{}{}
	if since != nil {
		whereClause += " AND timestamp >= ?"
		args = append(args, *since)
	}

	row := tx.QueryRow(fmt.Sprintf(`
		SELECT
			COUNT(*),
			COALESCE(SUM(text_length), 0),
			COALESCE(SUM(response_bytes), 0),
			COALESCE(AVG(text_length), 0)
		FROM tts_requests %s`, whereClause), args...)

	if err = row.Scan(
		&stats.TotalRequests,
		&stats.TotalCharacters,
		&stats.TotalResponseBytes,
		&stats.AvgTextLength,
	); err != nil {
		return nil, fmt.Errorf("failed to get TTS stats: %w", err)
	}

	// Requests by provider
	rows, err := tx.Query(fmt.Sprintf(`
		SELECT provider, COUNT(*) FROM tts_requests %s GROUP BY provider`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get TTS provider stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var provider string
		var count int64
		if scanErr := rows.Scan(&provider, &count); scanErr != nil {
			return nil, scanErr
		}
		stats.RequestsByProvider[provider] = count
	}

	// Requests by voice
	rows, err = tx.Query(fmt.Sprintf(`
		SELECT COALESCE(voice, 'unknown'), COUNT(*) FROM tts_requests %s GROUP BY voice`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get TTS voice stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var voice string
		var count int64
		if err := rows.Scan(&voice, &count); err != nil {
			return nil, err
		}
		stats.RequestsByVoice[voice] = count
	}

	return stats, nil
}
