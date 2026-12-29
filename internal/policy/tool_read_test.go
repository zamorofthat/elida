package policy

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestToolReadPolicy(t *testing.T) {
	for _, mode := range []string{"allow", "flag", "blocked", "args", "parent", "worker", "audit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{Mode: "enforce", Enabled: true, RiskLadder: RiskLadderConfig{Enabled: true}}
			rule := Rule{Name: "test", Type: RuleTypeToolBlocked, Patterns: []string{"catalog_*"}, Action: "block"}
			switch mode {
			case "flag":
				rule.Action = "flag"
				cfg.Rules = []Rule{rule}
			case "blocked":
				cfg.Rules = []Rule{rule}
			case "args":
				rule.Type = RuleTypeToolArgumentPattern
				rule.Patterns = []string{"dependency-01"}
				rule.Action = "terminate"
				cfg.Rules = []Rule{rule}
			case "audit":
				cfg.Mode = "audit"
			}
			engine := NewEngine(cfg)
			if mode == "parent" || mode == "worker" {
				engine.AddExternalRiskPoints(mode, 100, "late finding", nil)
			}
			var allowed bool
			err := engine.WithAgentToolPolicy([]string{"worker", "parent"}, "catalog_read", `{"id":"dependency-01"}`, func(epoch, revision uint64) error {
				allowed = epoch != 0
				return nil
			})
			if err != nil || allowed != (mode == "flag" || mode == "allow") {
				t.Fatal("unexpected gate", allowed, err)
			}
			if mode == "flag" && engine.IsFlagged("worker") {
				t.Fatal("recheck duplicated the model response finding")
			}
		})
	}
}

func TestToolPolicyMetadataOnly(t *testing.T) {
	cfg := Config{Enabled: true, Mode: "enforce", CaptureContent: true, Rules: []Rule{
		{Name: "inspect", Type: RuleTypeToolArgumentPattern, Patterns: []string{"private-marker"}, Action: "block"},
	}}
	engine := NewEngine(cfg)
	engine.SetMetadataOnlySessions(func(id string) bool { return id == "worker" })
	engine.ReloadConfig(cfg)
	for _, id := range []string{"worker", "ordinary"} {
		result := engine.EvaluateToolCalls(id, []ToolCall{{Name: "catalog_read", Arguments: "private-marker"}})
		if result == nil || !result.ShouldBlock || len(result.Violations) != 1 {
			t.Fatal("lost detection", id)
		}
		if (result.Violations[0].MatchedText == "private-marker") != (id == "ordinary") {
			t.Fatal("match exposure", id)
		}
		engine.CaptureRequest(id, CapturedRequest{RequestBody: "private-marker"})
		engine.UpdateLastCaptureWithResponseAndStatus(id, "private-marker", 200)
		flagged := engine.GetFlaggedSession(id)
		if flagged == nil || (len(flagged.CapturedContent) > 0) != (id == "ordinary") {
			t.Fatal("unexpected capture", id)
		}
	}
}

func TestToolPolicyPrivateMetadata(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	engine := NewEngine(Config{Enabled: true, Mode: "enforce", Rules: []Rule{
		{Name: "blocked", Type: RuleTypeToolBlocked, Patterns: []string{"untrusted*"}, Action: "block"},
		{Name: "argument", Type: RuleTypeToolArgumentPattern, Patterns: []string{"example"}, Action: "block"},
	}})
	engine.SetMetadataOnlySessions(func(id string) bool { return id == "worker" })
	for _, id := range []string{"worker", "ordinary"} {
		logs.Reset()
		result := engine.EvaluateToolCalls(id, []ToolCall{{Name: "untrusted private-marker", Arguments: "example"}})
		if result == nil || !result.ShouldBlock || len(result.Violations) != 2 {
			t.Fatal("missing policy findings")
		}
		if (strings.Contains(logs.String(), "private-marker") || strings.Contains(result.Violations[0].MatchedText, "private-marker")) != (id == "ordinary") {
			t.Fatal("wrong tool name exposure", id)
		}
	}
}
