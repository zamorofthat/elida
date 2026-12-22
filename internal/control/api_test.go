package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/panel"
	"elida/internal/session"
)

// testControlAPIKey is the API key newTestAPIWithAuth configures.
const testControlAPIKey = "control-key"

// newTestAPIWithAuth creates a test Handler with auth enabled
func newTestAPIWithAuth(_ *testing.T) *Handler {
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 30*time.Second)
	return New(store, manager, WithAuth(testControlAPIKey))
}

// TestHealthExemptFromControlAuth verifies that /control/health is accessible
// without credentials while other /control/* paths remain protected.
// Feedback #5: liveness/readiness probes can't carry credentials — the
// health endpoint must answer without auth while every other /control/*
// path stays locked. Health response must not disclose version/capture_mode
// (use authenticated endpoints for that).
func TestHealthExemptFromControlAuth(t *testing.T) {
	h := newTestAPIWithAuth(t)

	// Health: no credentials -> 200 with minimal payload.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/control/health", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/control/health without auth = %d, want 200", rec.Code)
	}

	// Verify minimal payload (status, timestamp only; no version/capture_mode).
	var healthResp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &healthResp); err != nil {
		t.Fatalf("failed to unmarshal health response: %v", err)
	}
	if status, ok := healthResp["status"]; !ok || status != "ok" {
		t.Errorf("health response missing status=ok")
	}
	if _, ok := healthResp["timestamp"]; !ok {
		t.Errorf("health response missing timestamp")
	}
	if _, ok := healthResp["version"]; ok {
		t.Errorf("health response should not include version (use authenticated endpoint)")
	}
	if _, ok := healthResp["capture_mode"]; ok {
		t.Errorf("health response should not include capture_mode (use authenticated endpoint)")
	}

	// Any other control path: still 401 without credentials.
	for _, path := range []string{"/control/sessions", "/control/flagged", "/control/healthz-lookalike"} {
		protectedRec := httptest.NewRecorder()
		h.ServeHTTP(protectedRec, httptest.NewRequest("GET", path, nil))
		if protectedRec.Code != http.StatusUnauthorized {
			t.Errorf("%s without auth = %d, want 401", path, protectedRec.Code)
		}
	}

	// Prefix tricks don't widen the hole.
	pathTraversalRec := httptest.NewRecorder()
	h.ServeHTTP(pathTraversalRec, httptest.NewRequest("GET", "/control/health/../sessions", nil))
	if pathTraversalRec.Code == http.StatusOK && strings.Contains(pathTraversalRec.Body.String(), "sessions") {
		t.Error("path traversal past the health exemption")
	}
}

// stubPanel is a minimal PanelProvider for testing handlePanel.
type stubPanel struct{ members []panel.MemberInfo }

func (s stubPanel) Members() []panel.MemberInfo { return s.members }

// TestHandlePanel_RequiresAuth verifies GET /control/panel is auth-gated like
// every other /control/* endpoint (except /control/health).
func TestHandlePanel_RequiresAuth(t *testing.T) {
	h := newTestAPIWithAuth(t)

	req := httptest.NewRequest(http.MethodGet, "/control/panel", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 without auth", rec.Code)
	}
}

// TestHandlePanel_ReturnsMembers verifies GET /control/panel returns the
// seated panel members as JSON when authenticated.
func TestHandlePanel_ReturnsMembers(t *testing.T) {
	h := newTestAPIWithAuth(t)
	h.SetPanel(stubPanel{members: []panel.MemberInfo{{Name: "m3-lite", Version: "1", Shadow: false, Weight: 1}}})

	req := httptest.NewRequest(http.MethodGet, "/control/panel", nil)
	req.Header.Set("Authorization", "Bearer control-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var body struct {
		Members []struct {
			Name    string  `json:"name"`
			Version string  `json:"version"`
			Shadow  bool    `json:"shadow"`
			Weight  float64 `json:"weight"`
		} `json:"members"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if len(body.Members) != 1 || body.Members[0].Name != "m3-lite" {
		t.Fatalf("members = %+v, want one m3-lite", body.Members)
	}
}

// TestHandlePanel_NilProviderReturnsEmpty verifies the endpoint degrades
// gracefully to an empty roster when no panel has been wired in.
func TestHandlePanel_NilProviderReturnsEmpty(t *testing.T) {
	h := newTestAPIWithAuth(t)

	req := httptest.NewRequest(http.MethodGet, "/control/panel", nil)
	req.Header.Set("Authorization", "Bearer control-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var body struct {
		Members []struct{} `json:"members"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if len(body.Members) != 0 {
		t.Fatalf("members = %+v, want empty", body.Members)
	}
}

// TestHandlePanel_MethodNotAllowed verifies non-GET requests are rejected.
func TestHandlePanel_MethodNotAllowed(t *testing.T) {
	h := newTestAPIWithAuth(t)

	req := httptest.NewRequest(http.MethodPost, "/control/panel", nil)
	req.Header.Set("Authorization", "Bearer control-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

// TestHandlePanel_EmitsRollingStats verifies the four stats keys are emitted
// per roster entry, including zeros (no omitempty).
func TestHandlePanel_EmitsRollingStats(t *testing.T) {
	h := newTestAPIWithAuth(t)
	h.SetPanel(stubPanel{members: []panel.MemberInfo{
		{Name: "busy", Version: "1", Weight: 1, Stats: panel.MemberStats{SessionsScored: 7, MeanAnomaly: 0.25, P95Anomaly: 0.9, VetoCount: 2}},
		{Name: "idle", Version: "1", Weight: 1},
	}})

	req := httptest.NewRequest(http.MethodGet, "/control/panel", nil)
	req.Header.Set("Authorization", "Bearer control-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var body struct {
		Members []map[string]any `json:"members"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if len(body.Members) != 2 {
		t.Fatalf("members = %+v, want 2", body.Members)
	}
	want := []map[string]float64{
		{"sessions_scored": 7, "mean_anomaly": 0.25, "p95_anomaly": 0.9, "veto_count": 2},
		{"sessions_scored": 0, "mean_anomaly": 0, "p95_anomaly": 0, "veto_count": 0},
	}
	for i, w := range want {
		for k, v := range w {
			got, ok := body.Members[i][k]
			if !ok {
				t.Errorf("member %d: key %q missing (zeros must not be omitted)", i, k)
				continue
			}
			if f, isNum := got.(float64); !isNum || f != v {
				t.Errorf("member %d: %s = %v, want %v", i, k, got, v)
			}
		}
	}
}

func TestKVEventStatsRequireControlAuth(t *testing.T) {
	h := newTestAPIWithAuth(t)
	h.SetKVEventCounts(func() map[string]map[string]uint64 { return map[string]map[string]uint64{"a": {"BlockRemoved": 2}} })
	for _, auth := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/control/stats", nil)
		if auth {
			req.Header.Set("X-API-Key", testControlAPIKey)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if !auth {
			if w.Code != 401 || strings.Contains(w.Body.String(), "BlockRemoved") {
				t.Fatal("event counts leaked")
			}
			continue
		}
		var stats statsResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &stats) != nil || stats.KVEvents["a"]["BlockRemoved"] != 2 {
			t.Fatal(w.Body.String())
		}
	}
}

func TestStatsReportRuntimeBehindControlAuth(t *testing.T) {
	h := newTestAPIWithAuth(t)
	for _, auth := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/control/stats?runtime=1", nil)
		if auth {
			req.Header.Set("X-API-Key", testControlAPIKey)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if !auth {
			if w.Code != 401 || strings.Contains(w.Body.String(), "heap_live_bytes") {
				t.Fatal("runtime counters leaked")
			}
			continue
		}
		var got struct {
			Heap       *uint64 `json:"heap_live_bytes"`
			Goroutines int     `json:"goroutines"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Heap == nil || got.Goroutines <= 0 {
			t.Fatalf("missing runtime counters: %s", w.Body.String())
		}
	}
}
