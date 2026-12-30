package a2a

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"time"
)

// CatalogRoute pins a trusted operator's reviewed catalog policy. It carries
// no endpoint, task payload, credentials or permission to dispatch.
type CatalogRoute struct {
	AgentID      string `json:"agent_id" yaml:"agent_id"`
	PolicySHA256 string `json:"policy_sha256" yaml:"policy_sha256"`
	ExpiresAt    string `json:"expires_at" yaml:"expires_at"`
}

func (r CatalogRoute) IsZero() bool { return r == (CatalogRoute{}) }

// Deadline validates the canonical route produced by Check. The job registry
// additionally checks liveness against its clock and the authenticated job.
func (r CatalogRoute) Deadline() (time.Time, bool) {
	expiry, err := time.Parse(time.RFC3339Nano, r.ExpiresAt)
	return expiry, err == nil && r.ExpiresAt == expiry.UTC().Format(time.RFC3339Nano) && skillID.MatchString(r.AgentID) && digestPattern.MatchString(r.PolicySHA256)
}

func (r CatalogRoute) Valid() bool {
	_, ok := r.Deadline()
	return ok
}

// Only omission means the turn has no A2A destination.
func (r *CatalogRoute) UnmarshalJSON(data []byte) error {
	type wire CatalogRoute
	var v wire
	if json.Unmarshal(data, &v, json.RejectUnknownMembers(true)) != nil || !CatalogRoute(v).Valid() {
		return errors.New("invalid A2A catalog route")
	}
	*r = CatalogRoute(v)
	return nil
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
