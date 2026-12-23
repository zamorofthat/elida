package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"elida/internal/config"
)

func randomClientKey() (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(secret[:]), nil
}

func evalKey(cfg *config.Config, client string) string {
	for _, r := range cfg.Control.OutcomeReporters {
		if r.Client == client && r.Name == "eval" {
			return r.Key
		}
	}
	return ""
}

// Add local evaluators to the same unexpanded document as the proxy keys.
// The caller validates and atomically replaces the file only after both steps.
func setupEvaluators(doc *yaml.Node, cfg *config.Config) (bool, error) {
	if !cfg.Storage.Enabled || !cfg.Control.Enabled || !config.IsLoopback(cfg.Control.Listen) {
		return false, errors.New("evaluation setup requires enabled storage and a loopback control listener")
	}
	control, err := childNode(doc, "control", yaml.MappingNode)
	if err != nil {
		return false, err
	}
	auth, err := childNode(control, "auth", yaml.MappingNode)
	if err != nil {
		return false, err
	}
	enabled, err := childNode(auth, "enabled", yaml.ScalarNode)
	if err != nil {
		return false, err
	}
	changed := enabled.Value != "true"
	if err = enabled.Encode(true); err != nil {
		return false, err
	}
	admin, err := childNode(auth, "api_key", yaml.ScalarNode)
	if err != nil {
		return false, err
	}
	if admin.Value == "" {
		if cfg.Control.Auth.APIKey != "" {
			return false, errors.New("configure the existing control key by reference in control.auth.api_key before evaluation setup")
		}
		key, keyErr := randomClientKey()
		if keyErr != nil {
			return false, keyErr
		}
		if err = admin.Encode(key); err != nil {
			return false, err
		}
		changed = true
	} else if cfg.Control.Auth.APIKey == "" || strings.Contains(cfg.Control.Auth.APIKey, "${") {
		return false, errors.New("check the control key reference before evaluation setup")
	}
	reporters, err := childNode(control, "outcome_reporters", yaml.SequenceNode)
	if err != nil {
		return false, err
	}
	for _, name := range []string{"claude-code", "codex"} {
		if evalKey(cfg, name) != "" {
			continue
		}
		key, keyErr := randomClientKey()
		if keyErr != nil {
			return false, keyErr
		}
		var entry yaml.Node
		if err = entry.Encode(config.OutcomeReporter{Client: name, Name: "eval", Key: key}); err != nil {
			return false, err
		}
		reporters.Content = append(reporters.Content, &entry)
		changed = true
	}
	return changed, nil
}

// Do not pass a reporting or review credential to the agent or verifier.
// Also remove environment aliases for credentials resolved from config.
func evalEnv(cfg *config.Config, verifier bool) []string {
	private := map[string]bool{}
	for _, name := range []string{"ELIDA_CI_REPORTER_KEY", "ELIDA_CONTROL_API_KEY", "ELIDA_REVIEWER_KEY"} {
		private[os.Getenv(name)] = true
	}
	if cfg != nil {
		private[cfg.Control.Auth.APIKey] = true
		for _, r := range cfg.Control.OutcomeReporters {
			private[r.Key] = true
			private[r.ReviewerKey] = true
		}
		if verifier {
			private[cfg.Proxy.Auth.APIKey] = true
			for _, k := range cfg.Proxy.Auth.Keys {
				private[k.Key] = true
			}
		}
	}
	if verifier {
		for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY"} {
			private[os.Getenv(name)] = true
		}
	}
	env := make([]string, 0)
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		name = strings.ToUpper(name)
		if value != "" && private[value] || name == "ELIDA_CI_REPORTER_KEY" || name == "ELIDA_REVIEWER_KEY" || name == "ELIDA_CONTROL_API_KEY" {
			continue
		}
		if verifier && (strings.HasPrefix(name, "ELIDA_") || strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "OPENAI_")) {
			continue
		}
		env = append(env, kv)
	}
	return env
}
