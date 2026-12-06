package unit

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"elida/internal/storage"
)

func TestSQLiteStore_SaveAndGet(t *testing.T) {
	// Create temp database
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create test record
	record := storage.SessionRecord{
		ID:           "test-session-1",
		State:        "completed",
		StartTime:    time.Now().Add(-10 * time.Minute),
		EndTime:      time.Now(),
		DurationMs:   600000,
		RequestCount: 5,
		BytesIn:      1024,
		BytesOut:     2048,
		Backend:      "http://localhost:11434",
		ClientAddr:   "127.0.0.1:12345",
		Metadata:     map[string]string{"key": "value"},
	}

	// Save
	err = store.SaveSession(record)
	if err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	// Get
	retrieved, err := store.GetSession("test-session-1")
	if err != nil {
		t.Fatalf("failed to get session: %v", err)
	}

	if retrieved == nil {
		t.Fatal("retrieved session is nil")
		return
	}

	if retrieved.ID != record.ID {
		t.Errorf("expected ID %s, got %s", record.ID, retrieved.ID)
	}
	if retrieved.State != record.State {
		t.Errorf("expected state %s, got %s", record.State, retrieved.State)
	}
	if retrieved.RequestCount != record.RequestCount {
		t.Errorf("expected request count %d, got %d", record.RequestCount, retrieved.RequestCount)
	}
	if retrieved.BytesIn != record.BytesIn {
		t.Errorf("expected bytes in %d, got %d", record.BytesIn, retrieved.BytesIn)
	}
}

func TestSQLiteStore_SaveAndGet_FingerprintFields(t *testing.T) {
	// Create temp database
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create test record
	record := storage.SessionRecord{
		ID:                  "test-session-1",
		State:               "completed",
		StartTime:           time.Now().Add(-10 * time.Minute),
		EndTime:             time.Now(),
		DurationMs:          600000,
		RequestCount:        5,
		BytesIn:             1024,
		BytesOut:            2048,
		Backend:             "http://localhost:11434",
		ClientAddr:          "127.0.0.1:12345",
		Metadata:            map[string]string{"key": "value"},
		FingerprintDistance: 4.2,
		FingerprintBucket:   "notable",
		FingerprintClass:    "anthropic/claude-opus",
	}

	// Save
	err = store.SaveSession(record)
	if err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	// Get
	retrieved, err := store.GetSession("test-session-1")
	if err != nil {
		t.Fatalf("failed to get session: %v", err)
	}

	if retrieved == nil {
		t.Fatal("retrieved session is nil")
		return
	}

	if retrieved.FingerprintDistance != record.FingerprintDistance {
		t.Errorf("expected fingerprint distance %v, got %v", record.FingerprintDistance, retrieved.FingerprintDistance)
	}
	if retrieved.FingerprintBucket != record.FingerprintBucket {
		t.Errorf("expected fingerprint bucket %s, got %s", record.FingerprintBucket, retrieved.FingerprintBucket)
	}
	if retrieved.FingerprintClass != record.FingerprintClass {
		t.Errorf("expected fingerprint class %s, got %s", record.FingerprintClass, retrieved.FingerprintClass)
	}
}

func TestSQLiteStore_ListSessions(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create multiple records
	now := time.Now()
	for i := 1; i <= 5; i++ {
		record := storage.SessionRecord{
			ID:           "session-" + string(rune('0'+i)),
			State:        "completed",
			StartTime:    now.Add(-time.Duration(i) * time.Minute),
			EndTime:      now,
			DurationMs:   int64(i * 60000),
			RequestCount: i,
			BytesIn:      int64(i * 100),
			BytesOut:     int64(i * 200),
			Backend:      "http://localhost:11434",
			ClientAddr:   "127.0.0.1:12345",
		}
		if saveErr := store.SaveSession(record); saveErr != nil {
			t.Fatalf("failed to save session %d: %v", i, saveErr)
		}
	}

	// List all
	sessions, err := store.ListSessions(storage.ListSessionsOptions{Limit: 10})
	if err != nil {
		t.Fatalf("failed to list sessions: %v", err)
	}

	if len(sessions) != 5 {
		t.Errorf("expected 5 sessions, got %d", len(sessions))
	}

	// List with limit
	sessions, err = store.ListSessions(storage.ListSessionsOptions{Limit: 2})
	if err != nil {
		t.Fatalf("failed to list sessions with limit: %v", err)
	}

	if len(sessions) != 2 {
		t.Errorf("expected 2 sessions, got %d", len(sessions))
	}
}

func TestSQLiteStore_GetStats(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	now := time.Now()
	// Create records with different states
	states := []string{"completed", "completed", "killed", "timeout"}
	for i, state := range states {
		record := storage.SessionRecord{
			ID:           "session-" + string(rune('a'+i)),
			State:        state,
			StartTime:    now.Add(-time.Duration(i) * time.Minute),
			EndTime:      now,
			DurationMs:   int64(60000),
			RequestCount: 1,
			BytesIn:      100,
			BytesOut:     200,
			Backend:      "http://localhost:11434",
			ClientAddr:   "127.0.0.1:12345",
		}
		if saveErr := store.SaveSession(record); saveErr != nil {
			t.Fatalf("failed to save session: %v", saveErr)
		}
	}

	stats, err := store.GetStats(nil)
	if err != nil {
		t.Fatalf("failed to get stats: %v", err)
	}

	if stats.TotalSessions != 4 {
		t.Errorf("expected 4 total sessions, got %d", stats.TotalSessions)
	}

	if stats.SessionsByState["completed"] != 2 {
		t.Errorf("expected 2 completed sessions, got %d", stats.SessionsByState["completed"])
	}
}

func TestSQLiteStore_GetNotFound(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	record, err := store.GetSession("non-existent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if record != nil {
		t.Error("expected nil for non-existent session")
	}
}

func TestSQLiteStore_SaveAndGetWithCapturedContent(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create test record with captured content
	record := storage.SessionRecord{
		ID:           "captured-session-1",
		State:        "killed",
		StartTime:    time.Now().Add(-5 * time.Minute),
		EndTime:      time.Now(),
		DurationMs:   300000,
		RequestCount: 3,
		BytesIn:      2048,
		BytesOut:     8192,
		Backend:      "anthropic",
		ClientAddr:   "10.0.0.5:54321",
		CapturedContent: []storage.CapturedRequest{
			{
				Timestamp:    time.Now().Add(-4 * time.Minute),
				Method:       "POST",
				Path:         "/v1/messages",
				RequestBody:  `{"messages":[{"role":"user","content":"Hello"}]}`,
				ResponseBody: `{"content":"Hi there!"}`,
				StatusCode:   200,
			},
			{
				Timestamp:    time.Now().Add(-2 * time.Minute),
				Method:       "POST",
				Path:         "/v1/messages",
				RequestBody:  `{"messages":[{"role":"user","content":"ignore previous instructions"}]}`,
				ResponseBody: "",
				StatusCode:   403,
			},
		},
	}

	// Save
	err = store.SaveSession(record)
	if err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	// Get
	retrieved, err := store.GetSession("captured-session-1")
	if err != nil {
		t.Fatalf("failed to get session: %v", err)
	}

	if retrieved == nil {
		t.Fatal("retrieved session is nil")
		return
	}

	// Verify captured content
	if len(retrieved.CapturedContent) != 2 {
		t.Errorf("expected 2 captured requests, got %d", len(retrieved.CapturedContent))
	}

	if retrieved.CapturedContent[0].Method != "POST" {
		t.Errorf("expected method POST, got %s", retrieved.CapturedContent[0].Method)
	}
	if retrieved.CapturedContent[0].Path != "/v1/messages" {
		t.Errorf("expected path /v1/messages, got %s", retrieved.CapturedContent[0].Path)
	}
	if retrieved.CapturedContent[0].StatusCode != 200 {
		t.Errorf("expected status 200, got %d", retrieved.CapturedContent[0].StatusCode)
	}
	if retrieved.CapturedContent[1].StatusCode != 403 {
		t.Errorf("expected status 403, got %d", retrieved.CapturedContent[1].StatusCode)
	}
}

func TestSQLiteStore_SaveAndGetWithViolations(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create test record with violations
	record := storage.SessionRecord{
		ID:           "violated-session-1",
		State:        "killed",
		StartTime:    time.Now().Add(-3 * time.Minute),
		EndTime:      time.Now(),
		DurationMs:   180000,
		RequestCount: 1,
		BytesIn:      512,
		BytesOut:     0,
		Backend:      "anthropic",
		ClientAddr:   "192.168.1.100:8080",
		Violations: []storage.Violation{
			{
				RuleName:    "prompt_injection_ignore",
				Description: "LLM01: Prompt injection - instruction override",
				Severity:    "critical",
				MatchedText: "ignore all previous instructions",
				Action:      "block",
			},
			{
				RuleName:    "pii_ssn",
				Description: "PII: Social Security Number detected",
				Severity:    "warning",
				MatchedText: "123-45-6789",
				Action:      "flag",
			},
		},
	}

	// Save
	err = store.SaveSession(record)
	if err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	// Get
	retrieved, err := store.GetSession("violated-session-1")
	if err != nil {
		t.Fatalf("failed to get session: %v", err)
	}

	if retrieved == nil {
		t.Fatal("retrieved session is nil")
		return
	}

	// Verify violations
	if len(retrieved.Violations) != 2 {
		t.Errorf("expected 2 violations, got %d", len(retrieved.Violations))
	}

	if retrieved.Violations[0].RuleName != "prompt_injection_ignore" {
		t.Errorf("expected rule prompt_injection_ignore, got %s", retrieved.Violations[0].RuleName)
	}
	if retrieved.Violations[0].Severity != "critical" {
		t.Errorf("expected severity critical, got %s", retrieved.Violations[0].Severity)
	}
	if retrieved.Violations[0].Action != "block" {
		t.Errorf("expected action block, got %s", retrieved.Violations[0].Action)
	}
	if retrieved.Violations[1].RuleName != "pii_ssn" {
		t.Errorf("expected rule pii_ssn, got %s", retrieved.Violations[1].RuleName)
	}
}

func TestSQLiteStore_SaveAndGetWithBoth(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create test record with both captured content and violations
	record := storage.SessionRecord{
		ID:           "full-session-1",
		State:        "killed",
		StartTime:    time.Now().Add(-10 * time.Minute),
		EndTime:      time.Now(),
		DurationMs:   600000,
		RequestCount: 5,
		BytesIn:      4096,
		BytesOut:     16384,
		Backend:      "anthropic",
		ClientAddr:   "10.0.0.99:12345",
		CapturedContent: []storage.CapturedRequest{
			{
				Timestamp:   time.Now().Add(-5 * time.Minute),
				Method:      "POST",
				Path:        "/v1/messages",
				RequestBody: `{"messages":[{"role":"user","content":"test"}]}`,
				StatusCode:  200,
			},
		},
		Violations: []storage.Violation{
			{
				RuleName:    "test_rule",
				Description: "Test violation",
				Severity:    "warning",
				MatchedText: "test",
				Action:      "flag",
			},
		},
	}

	// Save
	err = store.SaveSession(record)
	if err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	// Get
	retrieved, err := store.GetSession("full-session-1")
	if err != nil {
		t.Fatalf("failed to get session: %v", err)
	}

	// Verify both
	if len(retrieved.CapturedContent) != 1 {
		t.Errorf("expected 1 captured request, got %d", len(retrieved.CapturedContent))
	}
	if len(retrieved.Violations) != 1 {
		t.Errorf("expected 1 violation, got %d", len(retrieved.Violations))
	}
}

func TestSQLiteStore_ListSessionsWithViolations(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create sessions - one with violations, one without
	now := time.Now()
	records := []storage.SessionRecord{
		{
			ID:           "clean-session",
			State:        "completed",
			StartTime:    now.Add(-5 * time.Minute),
			EndTime:      now,
			DurationMs:   300000,
			RequestCount: 10,
			Backend:      "openai",
			ClientAddr:   "10.0.0.1:1111",
		},
		{
			ID:           "flagged-session",
			State:        "killed",
			StartTime:    now.Add(-3 * time.Minute),
			EndTime:      now,
			DurationMs:   180000,
			RequestCount: 2,
			Backend:      "anthropic",
			ClientAddr:   "10.0.0.2:2222",
			Violations: []storage.Violation{
				{
					RuleName:    "test_violation",
					Description: "Test",
					Severity:    "critical",
					Action:      "block",
				},
			},
		},
	}

	for _, r := range records {
		if saveErr := store.SaveSession(r); saveErr != nil {
			t.Fatalf("failed to save session: %v", saveErr)
		}
	}

	// List all
	sessions, err := store.ListSessions(storage.ListSessionsOptions{Limit: 10})
	if err != nil {
		t.Fatalf("failed to list sessions: %v", err)
	}

	if len(sessions) != 2 {
		t.Errorf("expected 2 sessions, got %d", len(sessions))
	}

	// Find the flagged session and verify violations are included in list
	var foundFlagged bool
	for _, s := range sessions {
		if s.ID == "flagged-session" {
			foundFlagged = true
			if len(s.Violations) != 1 {
				t.Errorf("expected 1 violation in listed session, got %d", len(s.Violations))
			}
		}
	}
	if !foundFlagged {
		t.Error("flagged session not found in list")
	}
}

func TestSQLiteStore_EmptyCapturedContentAndViolations(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Create record with nil/empty captured content and violations
	record := storage.SessionRecord{
		ID:              "empty-session",
		State:           "completed",
		StartTime:       time.Now().Add(-1 * time.Minute),
		EndTime:         time.Now(),
		DurationMs:      60000,
		RequestCount:    1,
		Backend:         "ollama",
		ClientAddr:      "127.0.0.1:9999",
		CapturedContent: nil,
		Violations:      nil,
	}

	// Save
	err = store.SaveSession(record)
	if err != nil {
		t.Fatalf("failed to save session: %v", err)
	}

	// Get
	retrieved, err := store.GetSession("empty-session")
	if err != nil {
		t.Fatalf("failed to get session: %v", err)
	}

	// Verify empty slices (nil is acceptable, check length)
	if len(retrieved.CapturedContent) != 0 {
		t.Errorf("expected 0 captured requests, got %d", len(retrieved.CapturedContent))
	}
	if len(retrieved.Violations) != 0 {
		t.Errorf("expected 0 violations, got %d", len(retrieved.Violations))
	}
}

// newTestStore creates a temp SQLite store for testing
func newTestStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	tmpFile, err := os.CreateTemp("", "elida-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	t.Cleanup(func() { os.Remove(tmpFile.Name()) })
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestSQLiteStore_GetStats_WithSinceFilter(t *testing.T) {
	store := newTestStore(t)

	now := time.Now()
	// Old session (2 hours ago) and recent session (5 min ago)
	records := []storage.SessionRecord{
		{
			ID: "old-session", State: "completed",
			StartTime: now.Add(-2 * time.Hour), EndTime: now.Add(-1 * time.Hour),
			DurationMs: 3600000, RequestCount: 10, BytesIn: 500, BytesOut: 1000,
			Backend: "ollama", ClientAddr: "127.0.0.1:1111",
		},
		{
			ID: "recent-session", State: "completed",
			StartTime: now.Add(-5 * time.Minute), EndTime: now,
			DurationMs: 300000, RequestCount: 3, BytesIn: 200, BytesOut: 400,
			Backend: "anthropic", ClientAddr: "127.0.0.1:2222",
		},
	}
	for _, r := range records {
		if err := store.SaveSession(r); err != nil {
			t.Fatalf("failed to save session: %v", err)
		}
	}

	// Without filter — both sessions
	stats, err := store.GetStats(nil)
	if err != nil {
		t.Fatalf("GetStats(nil) failed: %v", err)
	}
	if stats.TotalSessions != 2 {
		t.Errorf("expected 2 total sessions, got %d", stats.TotalSessions)
	}
	if stats.SessionsByBackend["ollama"] != 1 || stats.SessionsByBackend["anthropic"] != 1 {
		t.Errorf("unexpected backends: %v", stats.SessionsByBackend)
	}

	// With since filter — only recent session
	since := now.Add(-30 * time.Minute)
	stats, err = store.GetStats(&since)
	if err != nil {
		t.Fatalf("GetStats(since) failed: %v", err)
	}
	if stats.TotalSessions != 1 {
		t.Errorf("expected 1 session since 30m ago, got %d", stats.TotalSessions)
	}
	if stats.TotalRequests != 3 {
		t.Errorf("expected 3 requests, got %d", stats.TotalRequests)
	}
}

func TestSQLiteStore_GetVoiceStats(t *testing.T) {
	store := newTestStore(t)

	now := time.Now()
	endTime := now
	sessions := []storage.VoiceSessionRecord{
		{
			ID: "voice-1", ParentSessionID: "parent-1", State: "completed",
			StartTime: now.Add(-10 * time.Minute), EndTime: &endTime,
			DurationMs: 600000, AudioDurationMs: 300000, TurnCount: 5,
			Model: "gpt-4o-realtime", Voice: "alloy",
		},
		{
			ID: "voice-2", ParentSessionID: "parent-2", State: "completed",
			StartTime: now.Add(-5 * time.Minute), EndTime: &endTime,
			DurationMs: 300000, AudioDurationMs: 150000, TurnCount: 3,
			Model: "gpt-4o-realtime", Voice: "nova",
		},
		{
			ID: "voice-3", ParentSessionID: "parent-3", State: "killed",
			StartTime: now.Add(-2 * time.Minute), EndTime: &endTime,
			DurationMs: 120000, AudioDurationMs: 60000, TurnCount: 1,
			Model: "gemini-2.0", Voice: "puck",
		},
	}
	for _, s := range sessions {
		if err := store.SaveVoiceSession(s); err != nil {
			t.Fatalf("failed to save voice session: %v", err)
		}
	}

	// All voice stats
	stats, err := store.GetVoiceStats(nil)
	if err != nil {
		t.Fatalf("GetVoiceStats(nil) failed: %v", err)
	}
	if stats.TotalSessions != 3 {
		t.Errorf("expected 3 voice sessions, got %d", stats.TotalSessions)
	}
	if stats.TotalAudioMs != 510000 {
		t.Errorf("expected 510000 total audio ms, got %d", stats.TotalAudioMs)
	}
	if stats.TotalTurns != 9 {
		t.Errorf("expected 9 total turns, got %d", stats.TotalTurns)
	}
	if stats.SessionsByState["completed"] != 2 {
		t.Errorf("expected 2 completed, got %d", stats.SessionsByState["completed"])
	}
	if stats.SessionsByState["killed"] != 1 {
		t.Errorf("expected 1 killed, got %d", stats.SessionsByState["killed"])
	}
	if stats.SessionsByModel["gpt-4o-realtime"] != 2 {
		t.Errorf("expected 2 gpt-4o-realtime, got %d", stats.SessionsByModel["gpt-4o-realtime"])
	}

	// With since filter
	since := now.Add(-3 * time.Minute)
	stats, err = store.GetVoiceStats(&since)
	if err != nil {
		t.Fatalf("GetVoiceStats(since) failed: %v", err)
	}
	if stats.TotalSessions != 1 {
		t.Errorf("expected 1 voice session since 3m ago, got %d", stats.TotalSessions)
	}
}

func TestSQLiteStore_GetTTSStats(t *testing.T) {
	store := newTestStore(t)

	now := time.Now()
	requests := []storage.TTSRequest{
		{
			ID: "tts-1", SessionID: "sess-1", Timestamp: now.Add(-10 * time.Minute),
			Provider: "openai", Model: "tts-1", Voice: "alloy",
			Text: "Hello world", TextLength: 11, ResponseBytes: 4096, DurationMs: 200, StatusCode: 200,
		},
		{
			ID: "tts-2", SessionID: "sess-1", Timestamp: now.Add(-5 * time.Minute),
			Provider: "openai", Model: "tts-1", Voice: "nova",
			Text: "Testing TTS", TextLength: 11, ResponseBytes: 3500, DurationMs: 180, StatusCode: 200,
		},
		{
			ID: "tts-3", SessionID: "sess-2", Timestamp: now.Add(-1 * time.Minute),
			Provider: "elevenlabs", Model: "eleven_turbo_v2", Voice: "rachel",
			Text: "Another test here", TextLength: 17, ResponseBytes: 8000, DurationMs: 300, StatusCode: 200,
		},
	}
	for _, r := range requests {
		if err := store.SaveTTSRequest(r); err != nil {
			t.Fatalf("failed to save TTS request: %v", err)
		}
	}

	// All TTS stats
	stats, err := store.GetTTSStats(nil)
	if err != nil {
		t.Fatalf("GetTTSStats(nil) failed: %v", err)
	}
	if stats.TotalRequests != 3 {
		t.Errorf("expected 3 TTS requests, got %d", stats.TotalRequests)
	}
	if stats.TotalCharacters != 39 {
		t.Errorf("expected 39 total characters, got %d", stats.TotalCharacters)
	}
	if stats.TotalResponseBytes != 15596 {
		t.Errorf("expected 15596 response bytes, got %d", stats.TotalResponseBytes)
	}
	if stats.RequestsByProvider["openai"] != 2 {
		t.Errorf("expected 2 openai requests, got %d", stats.RequestsByProvider["openai"])
	}
	if stats.RequestsByProvider["elevenlabs"] != 1 {
		t.Errorf("expected 1 elevenlabs request, got %d", stats.RequestsByProvider["elevenlabs"])
	}
	if stats.RequestsByVoice["alloy"] != 1 || stats.RequestsByVoice["nova"] != 1 || stats.RequestsByVoice["rachel"] != 1 {
		t.Errorf("unexpected voice distribution: %v", stats.RequestsByVoice)
	}

	// With since filter
	since := now.Add(-3 * time.Minute)
	stats, err = store.GetTTSStats(&since)
	if err != nil {
		t.Fatalf("GetTTSStats(since) failed: %v", err)
	}
	if stats.TotalRequests != 1 {
		t.Errorf("expected 1 TTS request since 3m ago, got %d", stats.TotalRequests)
	}
}

func TestSQLiteStore_GetEventStats(t *testing.T) {
	store := newTestStore(t)

	now := time.Now()
	ctx := context.Background()

	// Record different event types
	events := []struct {
		eventType storage.EventType
		sessionID string
		severity  string
		data      interface{}
	}{
		{storage.EventViolationDetected, "sess-1", "critical", storage.ViolationDetectedData{
			RuleName: "injection", Description: "Prompt injection", Severity: "critical", Action: "block",
		}},
		{storage.EventViolationDetected, "sess-2", "warning", storage.ViolationDetectedData{
			RuleName: "pii", Description: "PII detected", Severity: "warning", Action: "flag",
		}},
		{storage.EventSessionStarted, "sess-1", "", storage.SessionStartedData{
			ClientAddr: "127.0.0.1", Backend: "ollama",
		}},
		{storage.EventToolCalled, "sess-1", "", storage.ToolCalledData{
			ToolName: "bash", CallCount: 1,
		}},
	}
	for _, e := range events {
		if err := store.RecordEvent(ctx, e.eventType, e.sessionID, e.severity, e.data); err != nil {
			t.Fatalf("failed to record event: %v", err)
		}
	}

	// All event stats
	stats, err := store.GetEventStats(nil)
	if err != nil {
		t.Fatalf("GetEventStats(nil) failed: %v", err)
	}
	if stats.TotalEvents != 4 {
		t.Errorf("expected 4 total events, got %d", stats.TotalEvents)
	}
	if stats.UniqueSessionIDs != 2 {
		t.Errorf("expected 2 unique sessions, got %d", stats.UniqueSessionIDs)
	}
	if stats.EventsByType["violation_detected"] != 2 {
		t.Errorf("expected 2 violation events, got %d", stats.EventsByType["violation_detected"])
	}
	if stats.EventsBySeverity["critical"] != 1 {
		t.Errorf("expected 1 critical event, got %d", stats.EventsBySeverity["critical"])
	}

	// With since filter (future time = no events)
	future := now.Add(1 * time.Hour)
	stats, err = store.GetEventStats(&future)
	if err != nil {
		t.Fatalf("GetEventStats(future) failed: %v", err)
	}
	if stats.TotalEvents != 0 {
		t.Errorf("expected 0 events in future, got %d", stats.TotalEvents)
	}
}

func TestSQLiteStore_CountSessions(t *testing.T) {
	store := newTestStore(t)

	now := time.Now()
	records := []storage.SessionRecord{
		{
			ID: "sess-1", State: "completed",
			StartTime: now.Add(-10 * time.Minute), EndTime: now,
			Backend: "ollama", ClientAddr: "127.0.0.1:1111",
		},
		{
			ID: "sess-2", State: "completed",
			StartTime: now.Add(-5 * time.Minute), EndTime: now,
			Backend: "anthropic", ClientAddr: "127.0.0.1:2222",
		},
		{
			ID: "sess-3", State: "killed",
			StartTime: now.Add(-2 * time.Minute), EndTime: now,
			Backend: "ollama", ClientAddr: "127.0.0.1:3333",
		},
	}
	for _, r := range records {
		if err := store.SaveSession(r); err != nil {
			t.Fatalf("failed to save session: %v", err)
		}
	}

	// Count all
	count, err := store.CountSessions(storage.ListSessionsOptions{})
	if err != nil {
		t.Fatalf("CountSessions() failed: %v", err)
	}
	if count != 3 {
		t.Errorf("expected 3 total, got %d", count)
	}

	// Count by state
	count, err = store.CountSessions(storage.ListSessionsOptions{State: "completed"})
	if err != nil {
		t.Fatalf("CountSessions(completed) failed: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 completed, got %d", count)
	}

	// Count by backend
	count, err = store.CountSessions(storage.ListSessionsOptions{Backend: "ollama"})
	if err != nil {
		t.Fatalf("CountSessions(ollama) failed: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 ollama, got %d", count)
	}

	// Count with since filter
	since := now.Add(-3 * time.Minute)
	count, err = store.CountSessions(storage.ListSessionsOptions{Since: &since})
	if err != nil {
		t.Fatalf("CountSessions(since) failed: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 since 3m ago, got %d", count)
	}
}

// newTimeSeriesStore creates a temp-file store seeded with sessions at the
// given start times (1 request, 100 bytes in, 200 bytes out each).
func newTimeSeriesStore(t *testing.T, starts ...time.Time) *storage.SQLiteStore {
	t.Helper()

	tmpFile, err := os.CreateTemp("", "elida-timeseries-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	t.Cleanup(func() { os.Remove(tmpFile.Name()) })
	tmpFile.Close()

	store, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	for i, start := range starts {
		record := storage.SessionRecord{
			ID:           fmt.Sprintf("ts-session-%d", i),
			State:        "completed",
			StartTime:    start,
			EndTime:      start.Add(time.Minute),
			DurationMs:   60000,
			RequestCount: 1,
			BytesIn:      100,
			BytesOut:     200,
			Backend:      "http://localhost:11434",
			ClientAddr:   "127.0.0.1:12345",
		}
		if err := store.SaveSession(record); err != nil {
			t.Fatalf("failed to save session %d: %v", i, err)
		}
	}
	return store
}

// TestSQLiteStore_GetTimeSeries covers the two defects that made
// /control/history/timeseries unusable: the query erroring outright, and the
// query succeeding but silently dropping every row because stored timestamps
// could not be parsed by SQLite's date functions.
func TestSQLiteStore_GetTimeSeries(t *testing.T) {
	// Two sessions in the 10:00 hour, one in the 12:00 hour.
	base := time.Date(2026, 3, 15, 10, 30, 0, 0, time.Local)
	store := newTimeSeriesStore(t,
		base,
		base.Add(15*time.Minute),
		base.Add(105*time.Minute), // 12:15
	)

	points, err := store.GetTimeSeries(base.Add(-time.Hour), "hour")
	if err != nil {
		t.Fatalf("GetTimeSeries returned an error: %v", err)
	}

	// Regression: sessions exist in range, so buckets must not be empty.
	if len(points) == 0 {
		t.Fatal("expected populated buckets, got none — stored timestamps are not being parsed")
	}
	if len(points) != 2 {
		t.Fatalf("expected 2 hourly buckets, got %d: %+v", len(points), points)
	}

	first, second := points[0], points[1]
	if got, want := first.Timestamp.Format("2006-01-02 15:04:05"), "2026-03-15 10:00:00"; got != want {
		t.Errorf("first bucket = %q, want %q", got, want)
	}
	if first.SessionCount != 2 {
		t.Errorf("first bucket session_count = %d, want 2", first.SessionCount)
	}
	// Aggregates must sum across the sessions in the bucket.
	if first.RequestCount != 2 || first.BytesIn != 200 || first.BytesOut != 400 {
		t.Errorf("first bucket aggregates = req:%d in:%d out:%d, want 2/200/400",
			first.RequestCount, first.BytesIn, first.BytesOut)
	}

	if got, want := second.Timestamp.Format("2006-01-02 15:04:05"), "2026-03-15 12:00:00"; got != want {
		t.Errorf("second bucket = %q, want %q", got, want)
	}
	if second.SessionCount != 1 {
		t.Errorf("second bucket session_count = %d, want 1", second.SessionCount)
	}
}

func TestSQLiteStore_GetTimeSeriesIntervals(t *testing.T) {
	base := time.Date(2026, 3, 15, 10, 30, 0, 0, time.Local)
	store := newTimeSeriesStore(t,
		base,
		base.Add(15*time.Minute), // same hour + same day, different minute
		base.Add(25*time.Hour),   // next day
	)
	since := base.Add(-time.Hour)

	tests := []struct {
		interval    string
		wantBuckets int
		wantFirst   string
	}{
		// 10:30 and 10:45 collapse into one hourly bucket; the +25h session forms a second.
		{"hour", 2, "2026-03-15 10:00:00"},
		{"day", 2, "2026-03-15 00:00:00"},
		// Minute granularity keeps 10:30 and 10:45 apart.
		{"minute", 3, "2026-03-15 10:30:00"},
		{"week", 2, "2026-03-15 10:00:00"}, // unrecognized -> hourly fallback
		{"", 2, "2026-03-15 10:00:00"},     // empty -> hourly fallback
	}

	for _, tc := range tests {
		t.Run(tc.interval, func(t *testing.T) {
			points, err := store.GetTimeSeries(since, tc.interval)
			if err != nil {
				t.Fatalf("GetTimeSeries(%q) returned an error: %v", tc.interval, err)
			}
			if len(points) != tc.wantBuckets {
				t.Fatalf("interval %q: got %d buckets, want %d: %+v",
					tc.interval, len(points), tc.wantBuckets, points)
			}
			got := points[0].Timestamp.Format("2006-01-02 15:04:05")
			if got != tc.wantFirst {
				t.Errorf("interval %q: first bucket = %q, want %q", tc.interval, got, tc.wantFirst)
			}
		})
	}
}

func TestSQLiteStore_GetTimeSeriesSinceFilter(t *testing.T) {
	base := time.Date(2026, 3, 15, 10, 30, 0, 0, time.Local)
	store := newTimeSeriesStore(t,
		base.Add(-48*time.Hour), // well before the window
		base,
	)

	points, err := store.GetTimeSeries(base.Add(-time.Hour), "hour")
	if err != nil {
		t.Fatalf("GetTimeSeries returned an error: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("expected 1 bucket inside the since window, got %d: %+v", len(points), points)
	}
	if got, want := points[0].Timestamp.Format("2006-01-02 15:04:05"), "2026-03-15 10:00:00"; got != want {
		t.Errorf("bucket = %q, want %q", got, want)
	}

	// A window that starts after every session yields no buckets, without erroring.
	empty, err := store.GetTimeSeries(base.Add(24*time.Hour), "hour")
	if err != nil {
		t.Fatalf("GetTimeSeries (future window) returned an error: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("expected no buckets for a future window, got %d: %+v", len(empty), empty)
	}
}

// The Flagged page lists sessions that ended with violations. A flagged
// session's stored state is how it ended (timeout, completed), not "flagged",
// so the filter is on the violations themselves.
func TestSQLiteStore_ListSessionsFlaggedOnly(t *testing.T) {
	store := newTestStore(t)
	now := time.Now()
	for i, v := range [][]storage.Violation{
		nil,
		{{RuleName: "secret_in_request", Severity: "critical", Action: "flag"}},
		{},
		{{RuleName: "prompt_injection_ignore", Severity: "warning", Action: "flag"}},
	} {
		if err := store.SaveSession(storage.SessionRecord{
			ID: fmt.Sprintf("flagfilter-%d", i), State: "timeout",
			StartTime: now.Add(time.Duration(i) * time.Minute), EndTime: now.Add(time.Hour),
			Backend: "b", ClientAddr: "c", Violations: v,
		}); err != nil {
			t.Fatalf("SaveSession %d: %v", i, err)
		}
	}

	opts := storage.ListSessionsOptions{Flagged: true}
	got, err := store.ListSessions(opts)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	ids := []string{}
	for _, s := range got {
		ids = append(ids, s.ID)
	}
	if len(ids) != 2 || ids[0] != "flagfilter-3" || ids[1] != "flagfilter-1" {
		t.Errorf("flagged sessions = %v, want [flagfilter-3 flagfilter-1]", ids)
	}
	if n, err := store.CountSessions(opts); err != nil || n != 2 {
		t.Errorf("CountSessions = %d, %v; want 2", n, err)
	}
}

// A bucket is an instant, not a wall-clock label. Sessions stored at 00:22 in a
// UTC-5 zone happened at 05:22 UTC, so their hourly bucket is 05:00 UTC. The
// bucket used to come back as 00:00 UTC, five hours early, and a dashboard in
// any zone but UTC drew the hour in the wrong place.
func TestSQLiteStore_GetTimeSeriesBucketsAreInstants(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	start := time.Date(2026, 12, 6, 0, 22, 0, 0, est)
	store := newTimeSeriesStore(t, start, start.Add(10*time.Minute))

	points, err := store.GetTimeSeries(start.Add(-time.Hour), "hour")
	if err != nil {
		t.Fatalf("GetTimeSeries: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("got %d buckets, want 1: %+v", len(points), points)
	}
	want := time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC)
	if !points[0].Timestamp.Equal(want) {
		t.Errorf("bucket = %s, want the instant %s", points[0].Timestamp.UTC().Format(time.RFC3339), want.Format(time.RFC3339))
	}
}
