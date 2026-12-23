package config

import (
	"fmt"
	"strings"
)

// OutcomeReporter grants access only to the named client's outcomes and experiments for
// this evaluator. Keys are independent of proxy and control credentials.
type OutcomeReporter struct {
	Reviewer    string `yaml:"reviewer,omitempty"`
	ReviewerKey string `yaml:"reviewer_key,omitempty" json:"-"`
	Client      string `yaml:"client"`
	Name        string `yaml:"name"`
	Key         string `yaml:"key" json:"-"`
}

func (c *Config) validateOutcomeReporters() error {
	if len(c.Control.OutcomeReporters) == 0 {
		return nil
	}
	if !c.Control.Enabled || !c.Control.Auth.Enabled || !usableCredential(c.Control.Auth.APIKey) || !c.Storage.Enabled {
		return fmt.Errorf("outcome reporters require an authenticated control API and SQLite history")
	}
	auth := c.Proxy.Auth
	if !auth.Enabled || len(validateProxyAuthKeys(auth)) > 0 {
		return fmt.Errorf("outcome reporters require valid named proxy keys")
	}
	keys := map[string]bool{c.Control.Auth.APIKey: true, auth.APIKey: true}
	clients := map[string]bool{}
	for _, k := range auth.Keys {
		clients[k.Name] = usableCredential(k.Key)
		keys[k.Key] = true
	}
	seen := map[string]bool{}
	for i, r := range c.Control.OutcomeReporters {
		if !clients[r.Client] || !proxyClientName.MatchString(r.Name) {
			return fmt.Errorf("outcome reporter %d needs a configured proxy client and a valid evaluator name", i)
		}
		identity := r.Client + ":" + r.Name
		if seen[identity] || !usableCredential(r.Key) || keys[r.Key] {
			return fmt.Errorf("outcome reporter %d requires a unique client/evaluator pair and a distinct resolved key", i)
		}
		seen[identity], keys[r.Key] = true, true
		if r.Reviewer != "" || r.ReviewerKey != "" {
			if !proxyClientName.MatchString(r.Reviewer) || !usableCredential(r.ReviewerKey) || keys[r.ReviewerKey] {
				return fmt.Errorf("outcome reporter %d requires a reviewer name and a separate resolved reviewer key", i)
			}
			keys[r.ReviewerKey] = true
		}
	}
	return nil
}

func usableCredential(key string) bool {
	return key != "" && !strings.Contains(key, "${") && !strings.ContainsAny(key, " \t\r\n")
}
