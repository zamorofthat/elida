package policy

import "testing"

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
				engine.AddExternalRiskPoints(mode, 100, "late finding")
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
