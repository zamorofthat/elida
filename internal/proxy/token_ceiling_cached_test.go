package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

// Token ceilings limit the tokens a session makes the provider process
// anew. An agent re-sends its whole prompt on every request and the provider
// serves most of it from its cache, so cached tokens do not count toward a
// ceiling; they still show in the session's totals.
func TestTokenCeilingsIgnoreCachedPromptTokens(t *testing.T) {
	cases := map[string]struct {
		usage       string
		wantFlagged bool
	}{
		"mostly cached prompt stays under the ceiling": {`{"input_tokens":12,"cache_read_input_tokens":3000,"output_tokens":5}`, false},
		"uncached prompt over the ceiling is flagged":  {`{"input_tokens":600,"cache_read_input_tokens":3000,"output_tokens":5}`, true},
		"cache writes are processed anew and count":    {`{"input_tokens":12,"cache_creation_input_tokens":600,"output_tokens":5}`, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			backend, _ := recordingBackend(t, http.StatusOK, `{"type":"message","content":[],"usage":`+tc.usage+`}`)
			store := session.NewMemoryStore()
			cfg := &config.Config{
				Backend: backend.URL,
				Session: config.SessionConfig{Timeout: 5 * time.Minute, Header: "X-Session-ID", GenerateIfMissing: true},
			}
			engine := policy.NewEngine(policy.Config{Enabled: true, Rules: []policy.Rule{
				{Name: "in_ceiling", Type: policy.RuleTypeTokensIn, Threshold: 500, Severity: "warning", Action: "flag"},
				{Name: "total_ceiling", Type: policy.RuleTypeTokensTotal, Threshold: 500, Severity: "warning", Action: "flag"},
			}})
			p, err := New(cfg, store, session.NewManager(store, 5*time.Minute), WithPolicyEngine(engine))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-x","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("X-Session-ID", "ceiling")
			w := httptest.NewRecorder()
			p.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			flushEngine(t, engine)
			if got := engine.IsFlagged("ceiling"); got != tc.wantFlagged {
				t.Errorf("flagged = %v, want %v", got, tc.wantFlagged)
			}
			if in, _ := p.manager.ListAll()[0].GetTokens(); in < 600 {
				t.Errorf("session input tokens = %d, want the full prompt including cached tokens", in)
			}
		})
	}
}
