package a2a

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// CatalogRoute pins a trusted operator's reviewed catalog policy. It carries
// no endpoint, task payload, credentials or permission to dispatch.
type CatalogRoute struct {
	AgentID      string `json:"agent_id" yaml:"agent_id"`
	PolicySHA256 string `json:"policy_sha256" yaml:"policy_sha256"`
	ExpiresAt    string `json:"expires_at" yaml:"expires_at"`
}

const catalogProfile = "catalog.read/v1"

// Skill media modes override the defaults. This pilot accepts only a JSON
// exchange with one skill and no declared agent or skill authentication.
func (c *agentCard) supportsCatalog() bool {
	if len(c.Skills) != 1 || c.Skills[0].ID != "catalog.read" {
		return false
	}
	skill := c.Skills[0]
	return noRequirements(c.Security) && noRequirements(skill.Security) &&
		jsonOnly(c.Input, skill.Input) && jsonOnly(c.Output, skill.Output)
}

func noRequirements(raw jsontext.Value) bool {
	if raw == nil {
		return true
	}
	var requirements []jsontext.Value
	return raw.Kind() == '[' && json.Unmarshal(raw, &requirements) == nil && len(requirements) == 0
}

func jsonOnly(defaults []string, override jsontext.Value) bool {
	var modes []string
	if override == nil {
		modes = defaults
	} else {
		if json.Unmarshal(override, &modes) != nil {
			return false
		}
	}
	return len(modes) == 1 && modes[0] == "application/json"
}
