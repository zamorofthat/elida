package unit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"elida/internal/control"
	"elida/internal/fingerprint"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/storage"
)

func newTestHandler() (*control.Handler, *session.Manager) {
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 5*time.Minute)
	handler := control.New(store, manager)
	return handler, manager
}

func TestHandler_Health(t *testing.T) {
	handler, _ := newTestHandler()

	req := httptest.NewRequest("GET", "/control/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var health map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if status, ok := health["status"]; !ok || status != "ok" {
		t.Errorf("expected status 'ok', got %v", status)
	}
	if _, ok := health["timestamp"]; !ok {
		t.Errorf("expected timestamp in health response")
	}
	// Verify sensitive fields are not exposed
	if _, ok := health["version"]; ok {
		t.Errorf("version should not be exposed in unauthenticated health response")
	}
	if _, ok := health["capture_mode"]; ok {
		t.Errorf("capture_mode should not be exposed in unauthenticated health response")
	}
}

func TestHandler_Health_MethodNotAllowed(t *testing.T) {
	handler, _ := newTestHandler()

	req := httptest.NewRequest("POST", "/control/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected status 405, got %d", w.Code)
	}
}

func TestHandler_Stats(t *testing.T) {
	handler, manager := newTestHandler()

	// Create some sessions
	manager.GetOrCreate("active-1", "http://backend", "127.0.0.1")
	manager.GetOrCreate("active-2", "http://backend", "127.0.0.1")
	manager.GetOrCreate("killed", "http://backend", "127.0.0.1")
	manager.Kill("killed")

	req := httptest.NewRequest("GET", "/control/stats", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var stats session.Stats
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if stats.Total != 3 {
		t.Errorf("expected total 3, got %d", stats.Total)
	}
	if stats.Active != 2 {
		t.Errorf("expected active 2, got %d", stats.Active)
	}
	if stats.Killed != 1 {
		t.Errorf("expected killed 1, got %d", stats.Killed)
	}
}

func TestHandler_Sessions_ListAll(t *testing.T) {
	handler, manager := newTestHandler()

	manager.GetOrCreate("sess-1", "http://backend", "127.0.0.1")
	manager.GetOrCreate("sess-2", "http://backend", "127.0.0.1")

	req := httptest.NewRequest("GET", "/control/sessions", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var sessResp control.SessionsResponse
	if err := json.NewDecoder(resp.Body).Decode(&sessResp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if sessResp.Total != 2 {
		t.Errorf("expected total 2, got %d", sessResp.Total)
	}
	if len(sessResp.Sessions) != 2 {
		t.Errorf("expected 2 sessions, got %d", len(sessResp.Sessions))
	}
}

func TestHandler_Sessions_ActiveOnly(t *testing.T) {
	handler, manager := newTestHandler()

	manager.GetOrCreate("active", "http://backend", "127.0.0.1")
	manager.GetOrCreate("killed", "http://backend", "127.0.0.1")
	manager.Kill("killed")

	req := httptest.NewRequest("GET", "/control/sessions?active=true", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	var sessResp control.SessionsResponse
	_ = json.NewDecoder(w.Result().Body).Decode(&sessResp)

	if sessResp.Total != 1 {
		t.Errorf("expected total 1, got %d", sessResp.Total)
	}
}

func TestHandler_Session_GetByID(t *testing.T) {
	handler, manager := newTestHandler()

	sess := manager.GetOrCreate("test-session", "http://backend", "127.0.0.1")
	sess.AddBytes(100, 200)

	req := httptest.NewRequest("GET", "/control/sessions/test-session", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	var sessInfo control.SessionInfo
	if err := json.NewDecoder(resp.Body).Decode(&sessInfo); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if sessInfo.ID != "test-session" {
		t.Errorf("expected ID 'test-session', got %s", sessInfo.ID)
	}
	if sessInfo.BytesIn != 100 {
		t.Errorf("expected BytesIn 100, got %d", sessInfo.BytesIn)
	}
	if sessInfo.BytesOut != 200 {
		t.Errorf("expected BytesOut 200, got %d", sessInfo.BytesOut)
	}
}

func TestHandler_Session_NotFound(t *testing.T) {
	handler, _ := newTestHandler()

	req := httptest.NewRequest("GET", "/control/sessions/nonexistent", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", w.Code)
	}
}

func TestHandler_Session_Kill(t *testing.T) {
	handler, manager := newTestHandler()

	manager.GetOrCreate("kill-me", "http://backend", "127.0.0.1")

	req := httptest.NewRequest("POST", "/control/sessions/kill-me/kill", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	// Verify session is killed
	sess, _ := manager.Get("kill-me")
	if sess.GetState() != session.Killed {
		t.Error("expected session to be killed")
	}

	var result map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if result["status"] != "killed" {
		t.Errorf("expected status 'killed', got %s", result["status"])
	}
}

func TestHandler_Session_Kill_NotFound(t *testing.T) {
	handler, _ := newTestHandler()

	req := httptest.NewRequest("POST", "/control/sessions/nonexistent/kill", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", w.Code)
	}
}

func TestHandler_Session_Kill_AlreadyKilled(t *testing.T) {
	handler, manager := newTestHandler()

	manager.GetOrCreate("already-killed", "http://backend", "127.0.0.1")
	manager.Kill("already-killed")

	req := httptest.NewRequest("POST", "/control/sessions/already-killed/kill", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404 for already killed session, got %d", w.Code)
	}
}

func TestHandler_Session_Delete(t *testing.T) {
	handler, manager := newTestHandler()

	manager.GetOrCreate("delete-me", "http://backend", "127.0.0.1")

	// DELETE should also kill
	req := httptest.NewRequest("DELETE", "/control/sessions/delete-me", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	sess, _ := manager.Get("delete-me")
	if sess.GetState() != session.Killed {
		t.Error("expected session to be killed via DELETE")
	}
}

func TestHandler_CORS(t *testing.T) {
	handler, _ := newTestHandler()

	t.Run("no origin header allows wildcard", func(t *testing.T) {
		req := httptest.NewRequest("OPTIONS", "/control/health", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("expected wildcard CORS for no-origin request, got %q", w.Header().Get("Access-Control-Allow-Origin"))
		}
		if w.Code != http.StatusOK {
			t.Errorf("expected status 200 for OPTIONS, got %d", w.Code)
		}
	})

	t.Run("same-origin allowed", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/control/health", nil)
		req.Host = "localhost:9090"
		req.Header.Set("Origin", "http://localhost:9090")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:9090" {
			t.Errorf("expected same-origin CORS, got %q", w.Header().Get("Access-Control-Allow-Origin"))
		}
	})

	t.Run("cross-origin blocked", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/control/health", nil)
		req.Host = "localhost:9090"
		req.Header.Set("Origin", "http://evil.com")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("expected no CORS header for cross-origin, got %q", w.Header().Get("Access-Control-Allow-Origin"))
		}
	})

	t.Run("subdomain trick blocked", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/control/health", nil)
		req.Host = "api.example.com"
		req.Header.Set("Origin", "https://evil-api.example.com.attacker.net")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("expected subdomain trick to be blocked, got %q", w.Header().Get("Access-Control-Allow-Origin"))
		}
	})
}

func TestHandler_VoiceSessions_NoWebSocketHandler(t *testing.T) {
	handler, _ := newTestHandler()

	// When WebSocket handler is not set, should return 503
	req := httptest.NewRequest("GET", "/control/voice", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503 when WebSocket handler not set, got %d", w.Code)
	}
}

func TestHandler_VoiceSession_NoWebSocketHandler(t *testing.T) {
	handler, _ := newTestHandler()

	// When WebSocket handler is not set, should return 503
	req := httptest.NewRequest("GET", "/control/voice/session-123", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503 when WebSocket handler not set, got %d", w.Code)
	}
}

func TestHandler_VoiceSession_Actions_NoWebSocketHandler(t *testing.T) {
	handler, _ := newTestHandler()

	// POST actions should also return 503 when WebSocket handler is not set
	tests := []struct {
		path string
	}{
		{"/control/voice/session-123/voice-1/bye"},
		{"/control/voice/session-123/voice-1/hold"},
		{"/control/voice/session-123/voice-1/resume"},
	}

	for _, tt := range tests {
		req := httptest.NewRequest("POST", tt.path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: expected status 503 when WebSocket handler not set, got %d", tt.path, w.Code)
		}
	}
}

// Auth tests
func newTestHandlerWithAuth(apiKey string) *control.Handler { //nolint:unparam // test helper with constant value
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 5*time.Minute)
	return control.New(store, manager, control.WithAuth(apiKey))
}

func TestHandler_Auth_Unauthorized(t *testing.T) {
	handler := newTestHandlerWithAuth("secret-key-123")

	// /control/health is exempt from auth (Feedback #5)
	req := httptest.NewRequest("GET", "/control/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected /control/health exempt from auth (200), got %d", w.Code)
	}

	// Other endpoints require auth
	req = httptest.NewRequest("GET", "/control/stats", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected /control/stats to require auth (401), got %d", w.Code)
	}

	// Check WWW-Authenticate header
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("expected WWW-Authenticate header")
	}
}

func TestHandler_Auth_WrongKey(t *testing.T) {
	handler := newTestHandlerWithAuth("secret-key-123")

	// Request with wrong key should return 401 on protected endpoints
	req := httptest.NewRequest("GET", "/control/stats", nil)
	req.Header.Set("Authorization", "Bearer wrong-key")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status 401, got %d", w.Code)
	}
}

func TestHandler_Auth_BearerToken(t *testing.T) {
	handler := newTestHandlerWithAuth("secret-key-123")

	// Request with correct Bearer token should succeed
	req := httptest.NewRequest("GET", "/control/health", nil)
	req.Header.Set("Authorization", "Bearer secret-key-123")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

func TestHandler_Auth_XAPIKey(t *testing.T) {
	handler := newTestHandlerWithAuth("secret-key-123")

	// Request with X-API-Key header should succeed
	req := httptest.NewRequest("GET", "/control/health", nil)
	req.Header.Set("X-API-Key", "secret-key-123")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

func TestHandler_Auth_DashboardNoAuth(t *testing.T) {
	handler := newTestHandlerWithAuth("secret-key-123")

	// Dashboard (root path) should NOT require auth
	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	// Should get 200 (dashboard) or 404, but NOT 401
	if w.Code == http.StatusUnauthorized {
		t.Error("dashboard should not require auth")
	}
}

func TestHandler_Auth_AllControlEndpoints(t *testing.T) {
	handler := newTestHandlerWithAuth("secret-key-123")

	// All /control/* endpoints except /control/health require auth
	protectedEndpoints := []string{
		"/control/stats",
		"/control/sessions",
		"/control/sessions/test-123",
		"/control/history",
		"/control/flagged",
		"/control/voice",
	}

	for _, ep := range protectedEndpoints {
		req := httptest.NewRequest("GET", ep, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected status 401 without auth, got %d", ep, w.Code)
		}
	}

	// /control/health is exempt from auth (Feedback #5: health probes can't carry credentials)
	req := httptest.NewRequest("GET", "/control/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("/control/health: expected status 200 without auth, got %d", w.Code)
	}
}

func TestHandler_History_Pagination(t *testing.T) {
	// Create a SQLite store with test data
	tmpFile, err := os.CreateTemp("", "elida-control-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	sqliteStore, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer sqliteStore.Close()

	// Insert test sessions
	now := time.Now()
	for i := 0; i < 5; i++ {
		record := storage.SessionRecord{
			ID:        "hist-sess-" + string(rune('a'+i)),
			State:     "completed",
			StartTime: now.Add(-time.Duration(i) * time.Minute),
			EndTime:   now,
			Backend:   "ollama",
		}
		if err := sqliteStore.SaveSession(record); err != nil {
			t.Fatalf("failed to save session: %v", err)
		}
	}

	memStore := session.NewMemoryStore()
	manager := session.NewManager(memStore, 5*time.Minute)
	handler := control.New(memStore, manager, control.WithHistory(sqliteStore))

	// Request first page with limit=2
	req := httptest.NewRequest("GET", "/control/history?limit=2&offset=0", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(w.Result().Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// Verify pagination fields
	getFloat := func(key string) float64 {
		v, ok := resp[key].(float64)
		if !ok {
			t.Fatalf("expected %s to be a number, got %T", key, resp[key])
		}
		return v
	}

	if int(getFloat("total_count")) != 5 {
		t.Errorf("expected total_count 5, got %v", resp["total_count"])
	}
	if int(getFloat("count")) != 2 {
		t.Errorf("expected count 2, got %v", resp["count"])
	}
	if int(getFloat("offset")) != 0 {
		t.Errorf("expected offset 0, got %v", resp["offset"])
	}
	if int(getFloat("limit")) != 2 {
		t.Errorf("expected limit 2, got %v", resp["limit"])
	}

	sessions, ok := resp["sessions"].([]interface{})
	if !ok {
		t.Fatalf("expected sessions to be an array, got %T", resp["sessions"])
	}
	if len(sessions) != 2 {
		t.Errorf("expected 2 sessions in page, got %d", len(sessions))
	}
}

func TestHandler_WithPolicyOption(t *testing.T) {
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 5*time.Minute)

	// WithPolicy should not panic and handler should work
	handler := control.New(store, manager, control.WithPolicy(nil))
	req := httptest.NewRequest("GET", "/control/health", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func newTestHandlerWithPolicy() (*control.Handler, *session.Manager, *policy.Engine) {
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 5*time.Minute)
	engine := policy.NewEngine(policy.Config{
		Enabled: true,
		Mode:    "enforce",
		Rules: []policy.Rule{
			{
				Name:        "test_rule",
				Type:        "content_match",
				Target:      "request",
				Patterns:    []string{"bad_pattern"},
				Severity:    "critical",
				Description: "Test rule",
				Action:      "flag",
			},
		},
	})
	handler := control.New(store, manager, control.WithPolicy(engine))
	return handler, manager, engine
}

func TestHandler_SessionTurns(t *testing.T) {
	handler, manager, _ := newTestHandlerWithPolicy()

	sess := manager.GetOrCreate("test-sess", "http://backend", "127.0.0.1")
	sess.RecordMessage("user", "hello world", "backend-a")
	sess.RecordMessage("assistant", "hi there", "backend-a")
	sess.RecordToolCall("Read", "function", "req-1", "")

	req := httptest.NewRequest("GET", "/control/sessions/"+sess.ID+"/turns", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		SessionID string `json:"session_id"`
		Total     int    `json:"total"`
		Turns     []struct {
			Type     string `json:"type"`
			Role     string `json:"role,omitempty"`
			ToolName string `json:"tool_name,omitempty"`
		} `json:"turns"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if resp.Total != 3 {
		t.Errorf("expected 3 turns, got %d", resp.Total)
	}

	// Verify turn types
	typeCount := map[string]int{}
	for _, turn := range resp.Turns {
		typeCount[turn.Type]++
	}
	if typeCount["message"] != 2 {
		t.Errorf("expected 2 message turns, got %d", typeCount["message"])
	}
	if typeCount["tool_call"] != 1 {
		t.Errorf("expected 1 tool_call turn, got %d", typeCount["tool_call"])
	}
}

func TestHandler_SessionTurns_NotFound(t *testing.T) {
	handler, _, _ := newTestHandlerWithPolicy()

	req := httptest.NewRequest("GET", "/control/sessions/nonexistent/turns", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", w.Code)
	}
}

func TestHandler_SessionTurns_Truncation(t *testing.T) {
	handler, manager, _ := newTestHandlerWithPolicy()

	sess := manager.GetOrCreate("test-sess", "http://backend", "127.0.0.1")
	for i := 0; i < 100; i++ {
		sess.RecordMessage("user", "message", "backend")
	}
	sess.RecordToolCall("Read", "function", "req", "")

	// Without full=true, should truncate
	req := httptest.NewRequest("GET", "/control/sessions/"+sess.ID+"/turns", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	var resp struct {
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if resp.Total != 101 {
		t.Errorf("expected total 101, got %d", resp.Total)
	}
	if !resp.Truncated {
		t.Error("expected truncated=true for 101 turns")
	}

	// With full=true, should return all
	req2 := httptest.NewRequest("GET", "/control/sessions/"+sess.ID+"/turns?full=true", nil)
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)

	var resp2 struct {
		Turns []json.RawMessage `json:"turns"`
	}
	if err := json.NewDecoder(w2.Body).Decode(&resp2); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp2.Turns) != 101 {
		t.Errorf("expected 101 turns with full=true, got %d", len(resp2.Turns))
	}
}

func TestHandler_SessionBehavior(t *testing.T) {
	handler, manager, _ := newTestHandlerWithPolicy()

	sess := manager.GetOrCreate("test-sess", "http://backend", "127.0.0.1")
	sess.Touch()
	sess.AddTokens(1000, 2000)
	sess.RecordToolCall("Read", "function", "req-1", "")
	sess.RecordToolCall("Bash", "function", "req-2", "")
	sess.RecordMessage("user", "hello", "backend")

	req := httptest.NewRequest("GET", "/control/sessions/"+sess.ID+"/behavior", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		SessionID string `json:"session_id"`
		Class     string `json:"class"`
		Features  []struct {
			Name  string  `json:"name"`
			Value float64 `json:"value"`
		} `json:"features"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if len(resp.Features) != 7 {
		t.Errorf("expected 7 features, got %d", len(resp.Features))
	}

	// Verify feature names
	expectedNames := map[string]bool{
		"turn_count": true, "tool_call_ratio": true, "tool_call_entropy": true,
		"cadence_median": true, "cadence_cv": true, "token_ratio": true,
		"backend_continuity": true,
	}
	for _, f := range resp.Features {
		if !expectedNames[f.Name] {
			t.Errorf("unexpected feature name: %s", f.Name)
		}
	}
}

func TestHandler_SessionBehavior_NotFound(t *testing.T) {
	handler, _, _ := newTestHandlerWithPolicy()

	req := httptest.NewRequest("GET", "/control/sessions/nonexistent/behavior", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", w.Code)
	}
}

type stubFingerprintProvider struct {
	shadow    bool
	baselines []fingerprint.BaselineInfo
}

func (s *stubFingerprintProvider) BaselineInfos() []fingerprint.BaselineInfo {
	return s.baselines
}

func (s *stubFingerprintProvider) IsShadow() bool {
	return s.shadow
}

func TestHandler_FingerprintBaselines(t *testing.T) {
	handler, _ := newTestHandler()

	stub := &stubFingerprintProvider{
		shadow: true,
		baselines: []fingerprint.BaselineInfo{
			{Class: "backend-a", Count: 5, Warm: false, UpdatedAt: time.Now()},
			{Class: "backend-b", Count: 120, Warm: true, UpdatedAt: time.Now()},
		},
	}
	handler.SetFingerprinter(stub)

	req := httptest.NewRequest("GET", "/control/fingerprint/baselines", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Shadow    bool                       `json:"shadow"`
		Baselines []fingerprint.BaselineInfo `json:"baselines"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if !resp.Shadow {
		t.Error("expected shadow=true")
	}
	if len(resp.Baselines) != 2 {
		t.Fatalf("expected 2 baselines, got %d", len(resp.Baselines))
	}
	if resp.Baselines[0].Class != "backend-a" || resp.Baselines[0].Count != 5 || resp.Baselines[0].Warm {
		t.Errorf("unexpected baseline[0]: %+v", resp.Baselines[0])
	}
	if resp.Baselines[1].Class != "backend-b" || resp.Baselines[1].Count != 120 || !resp.Baselines[1].Warm {
		t.Errorf("unexpected baseline[1]: %+v", resp.Baselines[1])
	}
}

func TestHandler_FingerprintBaselines_Disabled(t *testing.T) {
	handler, _ := newTestHandler()

	req := httptest.NewRequest("GET", "/control/fingerprint/baselines", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", w.Code)
	}

	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp["error"] != "fingerprinting disabled" {
		t.Errorf("expected error 'fingerprinting disabled', got %q", resp["error"])
	}
}

func TestHandler_RiskCurve(t *testing.T) {
	handler, manager, engine := newTestHandlerWithPolicy()

	sess := manager.GetOrCreate("test-sess", "http://backend", "127.0.0.1")

	// Trigger real violations to generate ViolationEvents
	engine.EvaluateRequestContent(sess.ID, `{"messages":[{"role":"user","content":"bad_pattern here"}]}`)
	time.Sleep(10 * time.Millisecond)
	engine.EvaluateRequestContent(sess.ID, `{"messages":[{"role":"user","content":"another bad_pattern"}]}`)

	req := httptest.NewRequest("GET", "/control/sessions/"+sess.ID+"/risk-curve", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		SessionID string `json:"session_id"`
		Points    []struct {
			Timestamp string  `json:"timestamp"`
			Score     float64 `json:"score"`
			Action    string  `json:"action"`
		} `json:"points"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if len(resp.Points) == 0 {
		t.Error("expected risk curve points, got empty")
	}

	// Last point should have a positive score
	if len(resp.Points) > 0 {
		last := resp.Points[len(resp.Points)-1]
		if last.Score <= 0 {
			t.Errorf("expected positive score at last point, got %f", last.Score)
		}
	}
}

func TestHandler_RiskCurve_NoViolations(t *testing.T) {
	handler, manager, _ := newTestHandlerWithPolicy()

	sess := manager.GetOrCreate("test-sess", "http://backend", "127.0.0.1")
	_ = sess

	req := httptest.NewRequest("GET", "/control/sessions/"+sess.ID+"/risk-curve", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Points []json.RawMessage `json:"points"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Points) != 0 {
		t.Errorf("expected empty points for session without violations, got %d", len(resp.Points))
	}
}

func TestHandler_Policy(t *testing.T) {
	handler, _, _ := newTestHandlerWithPolicy()

	req := httptest.NewRequest("GET", "/control/policy", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Enabled bool   `json:"enabled"`
		Mode    string `json:"mode"`
		Rules   []struct {
			Name     string `json:"name"`
			Severity string `json:"severity"`
		} `json:"rules"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if !resp.Enabled {
		t.Error("expected policy enabled=true")
	}
	if resp.Mode != "enforce" {
		t.Errorf("expected mode=enforce, got %s", resp.Mode)
	}
	if len(resp.Rules) != 1 {
		t.Errorf("expected 1 rule, got %d", len(resp.Rules))
	}
	if resp.Rules[0].Name != "test_rule" {
		t.Errorf("expected rule name=test_rule, got %s", resp.Rules[0].Name)
	}
}

func TestHandler_Policy_NoPolicyEngine(t *testing.T) {
	handler, _ := newTestHandler()

	req := httptest.NewRequest("GET", "/control/policy", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 without policy engine, got %d", w.Code)
	}
}

func TestHandler_ListSessions_RiskFieldsMatchFlaggedSession(t *testing.T) {
	handler, manager, engine := newTestHandlerWithPolicy()

	flagged := manager.GetOrCreate("sess-flagged", "http://backend", "127.0.0.1")
	plain := manager.GetOrCreate("sess-plain", "http://backend", "127.0.0.1")
	engine.AddExternalRiskPoints(flagged.ID, 10, "test_risk", nil)
	want := engine.GetFlaggedSession(flagged.ID)
	if want == nil || want.RiskScore <= 0 {
		t.Fatalf("fixture: the session must be flagged with a score: %+v", want)
	}

	req := httptest.NewRequest("GET", "/control/sessions", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}
	rows := map[string]map[string]any{}
	for _, row := range resp.Sessions {
		id, _ := row["id"].(string)
		rows[id] = row
	}
	f, ok := rows[flagged.ID]
	if !ok {
		t.Fatalf("flagged session missing from listing: %v", resp.Sessions)
	}
	// current_action is omitempty: absent decodes as "", which must equal
	// the flagged session's action exactly as before.
	gotAction, _ := f["current_action"].(string)
	if f["risk_score"] != want.RiskScore || gotAction != want.CurrentAction {
		t.Fatalf("flagged row risk_score/current_action = %v/%v, want %v/%v",
			f["risk_score"], f["current_action"], want.RiskScore, want.CurrentAction)
	}
	p, ok := rows[plain.ID]
	if !ok {
		t.Fatalf("plain session missing from listing: %v", resp.Sessions)
	}
	if _, has := p["risk_score"]; has {
		t.Fatalf("an unflagged session must omit risk_score, got %v", p["risk_score"])
	}
	if _, has := p["current_action"]; has {
		t.Fatalf("an unflagged session must omit current_action, got %v", p["current_action"])
	}
}

func TestHandler_BuildSessionInfo_WithPolicy(t *testing.T) {
	handler, manager, engine := newTestHandlerWithPolicy()

	sess := manager.GetOrCreate("test-sess", "http://backend", "127.0.0.1")
	sess.Touch()
	sess.RecordToolCall("Read", "function", "req-1", "")
	sess.AddTokens(500, 1000)

	// Add external risk points to generate risk score
	engine.AddExternalRiskPoints(sess.ID, 10, "test_risk", nil)

	req := httptest.NewRequest("GET", "/control/sessions/"+sess.ID, nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var info struct {
		ToolCalls    int     `json:"tool_calls"`
		TokensIn     int64   `json:"tokens_in"`
		TokensOut    int64   `json:"tokens_out"`
		RiskScore    float64 `json:"risk_score"`
		MessageCount int     `json:"message_count"`
	}
	if err := json.NewDecoder(w.Body).Decode(&info); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if info.ToolCalls != 1 {
		t.Errorf("expected tool_calls=1, got %d", info.ToolCalls)
	}
	if info.TokensIn != 500 {
		t.Errorf("expected tokens_in=500, got %d", info.TokensIn)
	}
	if info.TokensOut != 1000 {
		t.Errorf("expected tokens_out=1000, got %d", info.TokensOut)
	}
	if info.RiskScore <= 0 {
		t.Error("expected positive risk_score from policy engine")
	}
}

// GET /control/history?flagged=true lists only sessions that ended with
// violations, so the Flagged page can show flags whose sessions have ended.
func TestHandler_History_FlaggedFilter(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "elida-control-test-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()
	sqliteStore, err := storage.NewSQLiteStore(tmpFile.Name())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer sqliteStore.Close()

	now := time.Now()
	for i, v := range [][]storage.Violation{nil, {{RuleName: "secret_in_request", Severity: "critical", Action: "flag"}}} {
		if err := sqliteStore.SaveSession(storage.SessionRecord{
			ID: "hist-flag-" + string(rune('a'+i)), State: "timeout",
			StartTime: now.Add(-time.Duration(i) * time.Minute), EndTime: now, Backend: "anthropic", Violations: v,
			CapturedContent: []storage.CapturedRequest{{Method: "POST", Path: "/v1/messages", RequestBody: "CAPTURED-BODY"}},
		}); err != nil {
			t.Fatalf("failed to save session: %v", err)
		}
	}
	memStore := session.NewMemoryStore()
	handler := control.New(memStore, session.NewManager(memStore, 5*time.Minute), control.WithHistory(sqliteStore))

	req := httptest.NewRequest("GET", "/control/history?flagged=true", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	// The Flagged page polls this listing; captured request and response
	// bodies are served by /control/history/{id} only.
	if strings.Contains(w.Body.String(), "CAPTURED-BODY") {
		t.Error("flagged history listing carries captured content")
	}
	var resp struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
		TotalCount int `json:"total_count"`
	}
	if err := json.NewDecoder(w.Result().Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Sessions) != 1 || resp.Sessions[0].ID != "hist-flag-b" || resp.TotalCount != 1 {
		t.Errorf("flagged history = %+v, want only hist-flag-b", resp)
	}
}

// A session that failed over is pinned to its fallback; the unpin call sends
// it back through normal routing.
func TestHandler_UnpinSession(t *testing.T) {
	handler, manager := newTestHandler()
	sess := manager.GetOrCreate("pinned-1", "http://primary", "127.0.0.1:1")
	sess.SetPinnedBackend("fallback")

	post := func(id string) (int, map[string]string) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("POST", "/control/sessions/"+id+"/unpin", nil))
		var body map[string]string
		_ = json.NewDecoder(w.Body).Decode(&body)
		return w.Code, body
	}

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/control/sessions/pinned-1", nil))
	var info map[string]any
	if err := json.NewDecoder(w.Body).Decode(&info); err != nil || info["pinned_backend"] != "fallback" {
		t.Errorf("session detail pinned_backend = %v (%v), want fallback", info["pinned_backend"], err)
	}

	if code, body := post("pinned-1"); code != http.StatusOK || body["status"] != "unpinned" {
		t.Errorf("unpin = %d %v, want 200 unpinned", code, body)
	}
	if got := sess.GetPinnedBackend(); got != "" {
		t.Errorf("pinned backend after unpin = %q, want none", got)
	}
	if code, body := post("pinned-1"); code != http.StatusOK || body["status"] != "not_pinned" {
		t.Errorf("second unpin = %d %v, want 200 not_pinned", code, body)
	}
	if code, _ := post("no-such-session"); code != http.StatusNotFound {
		t.Errorf("unpin of an unknown session = %d, want 404", code)
	}
}
