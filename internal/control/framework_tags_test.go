package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

// tagFixture serves the settings API over an engine whose one startup rule,
// rate_limit_high, is tagged owasp-llm-2026:LLM06. put saves the merged
// settings with the given policy fields and returns the response.
func tagFixture(t *testing.T) (*policy.Engine, func(map[string]any) *httptest.ResponseRecorder) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Policy.Enabled = true
	cfg.Policy.Rules = []config.PolicyRule{{Name: "rate_limit_high", Type: "requests_per_minute", Threshold: 60,
		Severity: "critical", Action: "block", Frameworks: []string{"owasp-llm-2026:LLM06"}}}
	engine := policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{
		{Name: "rate_limit_high", Type: policy.RuleTypeRequestsPerMin, Threshold: 60,
			Severity: policy.SeverityCritical, Action: "block", Frameworks: []string{"owasp-llm-2026:LLM06"}},
	}})
	store, err := config.NewSettingsStoreFromConfig(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := New(session.NewMemoryStore(), session.NewManager(session.NewMemoryStore(), time.Minute), WithPolicy(engine))
	h.SetSettingsStore(store)
	put := func(fields map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		get := httptest.NewRecorder()
		h.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/control/settings", nil))
		var body map[string]any
		if err := json.Unmarshal(get.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		settings, _ := body["merged"].(map[string]any)
		if settings == nil {
			settings = body
		}
		pol, _ := settings["policy"].(map[string]any)
		if pol == nil {
			pol = map[string]any{}
			settings["policy"] = pol
		}
		for k, v := range fields {
			pol[k] = v
		}
		raw, _ := json.Marshal(settings)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/control/settings", strings.NewReader(string(raw))))
		return rec
	}
	return engine, put
}

func TestSavingACustomRuleWithAnUnknownTagIsRefused(t *testing.T) {
	_, put := tagFixture(t)
	rec := put(map[string]any{"custom_rules": []map[string]any{
		{"name": "mine", "type": "content_match", "target": "request", "patterns": []string{"zzz"},
			"severity": "warning", "action": "flag", "frameworks": []string{"owasp-llm-2026:LLM42"}},
	}})
	var resp struct {
		Problems []string `json:"problems"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	problem := strings.Join(resp.Problems, "\n")
	if rec.Code != http.StatusBadRequest || !strings.Contains(problem, "policy.custom_rules") ||
		!strings.Contains(problem, `"mine"`) || !strings.Contains(problem, "LLM42") {
		t.Fatalf("got %d %s; want 400 naming policy.custom_rules, the rule and the tag", rec.Code, rec.Body.String())
	}
}

func TestCustomRuleOverridingAPresetReplacesItsTags(t *testing.T) {
	engine, put := tagFixture(t)
	rec := put(map[string]any{"custom_rules": []map[string]any{
		{"name": "rate_limit_high", "type": "requests_per_minute", "threshold": 5, "severity": "critical",
			"action": "block", "frameworks": []string{"owasp-agentic-2026:ASI02"}},
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings: %d %s", rec.Code, rec.Body.String())
	}
	if got := engine.RuleFrameworks("rate_limit_high"); !slices.Equal(got, []string{"owasp-agentic-2026:ASI02"}) {
		t.Fatalf("tags = %v; the custom rule's tags must replace the preset's", got)
	}
}
