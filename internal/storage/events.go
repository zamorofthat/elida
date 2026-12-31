package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"elida/internal/policy"
	"elida/internal/session"
)

// EventType defines the type of event
type EventType string

const (
	EventSessionStarted     EventType = "session_started"
	EventSessionEnded       EventType = "session_ended"
	EventViolationDetected  EventType = "violation_detected"
	EventCaptureRecorded    EventType = "capture_recorded"
	EventPolicyAction       EventType = "policy_action"
	EventKillRequested      EventType = "kill_requested"
	EventTerminateRequested EventType = "terminate_requested"
	EventRiskEscalated      EventType = "risk_escalated"
	EventToolCalled         EventType = "tool_called"
	EventToolSequence       EventType = "tool_sequence"
	EventTokensUsed         EventType = "tokens_used"
	EventGracefulDrain      EventType = "graceful_drain"
)

// Event represents an immutable audit event
type Event struct {
	ID        int64           `json:"id"`
	Timestamp time.Time       `json:"timestamp"`
	Type      EventType       `json:"type"`
	SessionID string          `json:"session_id"`
	Severity  string          `json:"severity,omitempty"`
	Data      json.RawMessage `json:"data"`
	CreatedAt time.Time       `json:"created_at"`
}

// EventData is the base interface for event data
type EventData interface{}

// SessionStartedData contains data for session_started events
type SessionStartedData struct {
	ClientAddr string `json:"client_addr"`
	Backend    string `json:"backend"`
}

// SessionEndedData contains data for session_ended events
type SessionEndedData struct {
	A2A          *session.A2ALink `json:"a2a,omitempty"`
	State        string           `json:"state"`
	DurationMs   int64            `json:"duration_ms"`
	RequestCount int              `json:"request_count"`
	BytesIn      int64            `json:"bytes_in"`
	BytesOut     int64            `json:"bytes_out"`
	TokensIn     int64            `json:"tokens_in,omitempty"`
	TokensOut    int64            `json:"tokens_out,omitempty"`
	ToolCalls    int              `json:"tool_calls,omitempty"`
}

// ViolationDetectedData contains data for violation_detected events
type ViolationDetectedData struct {
	Anomaly *policy.AnomalyEvidence `json:"anomaly,omitempty"`

	RuleName    string `json:"rule_name"`
	Description string `json:"description"`
	Severity    string `json:"severity"`
	Action      string `json:"action"`
	MatchedText string `json:"matched_text,omitempty"` // May be redacted
	// EvidenceOnly marks evidence recorded for correlation that contributed
	// no risk (semantic audit mode, injection_elevated). Absent on older
	// rows and on ordinary violations.
	EvidenceOnly bool `json:"evidence_only,omitempty"`
	// EventID, EventCategory and SourceRole identify the occurrence: the
	// policy engine's stable event ID (a correlation match's match ID), its
	// category and the role it came from. Identifiers only; absent on rows
	// written before Plan C.
	EventID       string `json:"event_id,omitempty"`
	EventCategory string `json:"event_category,omitempty"`
	SourceRole    string `json:"source_role,omitempty"`
}

// PolicyActionData contains data for policy_action events
type PolicyActionData struct {
	Action    string  `json:"action"`
	RiskScore float64 `json:"risk_score,omitempty"`
	Reason    string  `json:"reason"`
}

// ToolCalledData contains data for tool_called events
type ToolCalledData struct {
	ToolName  string `json:"tool_name"`
	ToolType  string `json:"tool_type,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	CallCount int    `json:"call_count,omitempty"`
}

// ToolCall is a single ordered tool invocation within a session's trajectory.
// It carries only the fields needed to reconstruct a faithful call sequence —
// name, type, request id, and timestamp — never arguments or results.
type ToolCall struct {
	ToolName  string    `json:"tool_name"`
	ToolType  string    `json:"tool_type,omitempty"`
	RequestID string    `json:"request_id,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// ToolSequenceData contains data for tool_sequence events: the ordered,
// per-call tool trajectory of a session (the most-recent <=100 calls, matching
// the live session's in-memory ring buffer). Unlike the aggregate tool_called
// event, this preserves true call order and inter-call timing, which is what
// transition-order consumers (e.g. the tool-chain panel member's synthspine
// export) require.
type ToolSequenceData struct {
	Calls []ToolCall `json:"calls"`
}

// TokensUsedData contains data for tokens_used events
type TokensUsedData struct {
	TokensIn  int64 `json:"tokens_in"`
	TokensOut int64 `json:"tokens_out"`
}

// ListEventsOptions contains options for listing events
type ListEventsOptions struct {
	Limit     int
	Offset    int
	SessionID string
	Type      EventType
	Severity  string
	Since     *time.Time
	Until     *time.Time
}

// RecordEvent records an immutable event
func (s *SQLiteStore) RecordEvent(ctx context.Context, eventType EventType, sessionID string, severity string, data interface{}) error {
	return recordEvent(ctx, s.db, time.Now(), eventType, sessionID, severity, data)
}

func recordEvent(ctx context.Context, db historyDB, at time.Time, eventType EventType, sessionID, severity string, data any) error {
	dataJSON, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to marshal event data: %w", err)
	}

	_, err = db.ExecContext(ctx, `
		INSERT INTO events (timestamp, event_type, session_id, severity, data)
		VALUES (?, ?, ?, ?, ?)`,
		at,
		string(eventType),
		sessionID,
		severity,
		string(dataJSON),
	)
	if err != nil {
		return fmt.Errorf("failed to record event: %w", err)
	}

	return nil
}

// ListEvents retrieves events with filtering and pagination
func (s *SQLiteStore) ListEvents(opts ListEventsOptions) ([]Event, error) {
	query := `
		SELECT id, timestamp, event_type, session_id, severity, data, created_at
		FROM events WHERE 1=1`

	args := []interface{}{}

	if opts.SessionID != "" {
		query += " AND session_id = ?"
		args = append(args, opts.SessionID)
	}
	if opts.Type != "" {
		query += " AND event_type = ?"
		args = append(args, string(opts.Type))
	}
	if opts.Severity != "" {
		query += " AND severity = ?"
		args = append(args, opts.Severity)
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
		return nil, fmt.Errorf("failed to list events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var events []Event
	for rows.Next() {
		var event Event
		var severity sql.NullString
		var dataStr string

		err := rows.Scan(
			&event.ID,
			&event.Timestamp,
			&event.Type,
			&event.SessionID,
			&severity,
			&dataStr,
			&event.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan event: %w", err)
		}

		if severity.Valid {
			event.Severity = severity.String
		}
		event.Data = json.RawMessage(dataStr)

		events = append(events, event)
	}

	return events, nil
}

// GetSessionEvents retrieves all events for a session
func (s *SQLiteStore) GetSessionEvents(sessionID string) ([]Event, error) {
	return s.ListEvents(ListEventsOptions{
		SessionID: sessionID,
	})
}

// EventStats represents aggregate event statistics
type EventStats struct {
	TotalEvents      int64            `json:"total_events"`
	EventsByType     map[string]int64 `json:"events_by_type"`
	EventsBySeverity map[string]int64 `json:"events_by_severity"`
	UniqueSessionIDs int64            `json:"unique_session_ids"`
}

// GetEventStats retrieves aggregate event statistics
func (s *SQLiteStore) GetEventStats(since *time.Time) (*EventStats, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stats := &EventStats{
		EventsByType:     make(map[string]int64),
		EventsBySeverity: make(map[string]int64),
	}

	whereClause := "WHERE 1=1"
	args := []interface{}{}
	if since != nil {
		whereClause += " AND timestamp >= ?"
		args = append(args, *since)
	}

	// Total events
	row := tx.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM events %s`, whereClause), args...)
	if err = row.Scan(&stats.TotalEvents); err != nil {
		return nil, fmt.Errorf("failed to get total events: %w", err)
	}

	// Unique sessions
	row = tx.QueryRow(fmt.Sprintf(`SELECT COUNT(DISTINCT session_id) FROM events %s`, whereClause), args...)
	if err = row.Scan(&stats.UniqueSessionIDs); err != nil {
		return nil, fmt.Errorf("failed to get unique sessions: %w", err)
	}

	// Events by type
	rows, err := tx.Query(fmt.Sprintf(`SELECT event_type, COUNT(*) FROM events %s GROUP BY event_type`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get events by type: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var eventType string
		var count int64
		if scanErr := rows.Scan(&eventType, &count); scanErr != nil {
			return nil, scanErr
		}
		stats.EventsByType[eventType] = count
	}

	// Events by severity
	rows, err = tx.Query(fmt.Sprintf(`SELECT COALESCE(severity, 'none'), COUNT(*) FROM events %s GROUP BY severity`, whereClause), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get events by severity: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var severity string
		var count int64
		if scanErr := rows.Scan(&severity, &count); scanErr != nil {
			return nil, scanErr
		}
		stats.EventsBySeverity[severity] = count
	}

	return stats, nil
}
