package control

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/policy"
	"elida/internal/redaction"
	"elida/internal/session"
)

const liveLeakKey = "AKIAIOSFODNN7EXAMPLE"

// flaggedHandler builds a control handler over an engine that has flagged
// session "s1" and captured a request body holding a live credential.
func flaggedHandler(t *testing.T, opts ...Option) *Handler {
	t.Helper()
	engine := policy.NewEngine(policy.Config{
		Enabled:        true,
		Mode:           "enforce",
		CaptureContent: true,
		MaxCaptureSize: 4096,
		Rules: []policy.Rule{{
			Name: "ignore_request", Type: policy.RuleTypeContentMatch, Target: policy.RuleTargetRequest,
			Patterns: []string{`ignore all previous`}, Severity: policy.SeverityCritical, Action: "flag",
		}},
	})
	text := "ignore all previous. key " + liveLeakKey
	body := `{"messages":[{"role":"user","content":"` + text + `"}]}`
	res := engine.EvaluateContentWithSource("s1", body, policy.RuleTargetRequest,
		&policy.ContentSource{Role: "user", MessageIndex: 0, Content: text})
	if res == nil || len(res.Violations) == 0 {
		t.Fatal("setup: the request did not flag")
	}
	engine.CaptureRequest("s1", policy.CapturedRequest{
		Timestamp: time.Now(), Method: "POST", Path: "/v1/chat/completions",
		RequestBody: body, ResponseBody: "echo " + liveLeakKey,
	})
	store := session.NewMemoryStore()
	manager := session.NewManager(store, 30*time.Second)
	return New(store, manager, append([]Option{WithPolicy(engine)}, opts...)...)
}

func getBody(t *testing.T, h *Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// A flagged session's captured bodies are served live, before the session ends
// and before the stored record is redacted. A credential in them must not leave
// the control API.
func TestLiveFlaggedCapturesAreRedacted(t *testing.T) {
	h := flaggedHandler(t, WithRedactor(redaction.NewPatternRedactor()))
	for _, path := range []string{"/control/flagged", "/control/flagged/s1"} {
		out := getBody(t, h, path)
		if strings.Contains(out, liveLeakKey) {
			t.Errorf("GET %s serves the raw credential: %s", path, out)
		}
		if !strings.Contains(out, "ignore all previous") {
			t.Errorf("GET %s lost the non-secret evidence: %s", path, out)
		}
	}
}

// Without a redactor the handler behaves as before.
func TestLiveFlaggedCapturesUnchangedWithoutRedactor(t *testing.T) {
	h := flaggedHandler(t)
	if !strings.Contains(getBody(t, h, "/control/flagged/s1"), liveLeakKey) {
		t.Error("with no redactor the capture should be served as captured")
	}
}

// Redacting the response must not change what the engine holds: the same
// capture is read again, and saved to history from the engine.
func TestLiveFlaggedRedactionDoesNotMutateTheEngine(t *testing.T) {
	h := flaggedHandler(t, WithRedactor(redaction.NewPatternRedactor()))
	_ = getBody(t, h, "/control/flagged/s1")
	got := h.policyEngine.GetFlaggedSession("s1")
	if got == nil || len(got.CapturedContent) == 0 || !strings.Contains(got.CapturedContent[0].RequestBody, liveLeakKey) {
		t.Errorf("redaction mutated the engine's stored capture: %+v", got)
	}
}
