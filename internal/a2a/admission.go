package a2a

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"time"
)

// MaxPolicyBytes bounds the trusted policy snapshot at admission and dispatch.
const MaxPolicyBytes = 16 << 10

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type policy struct {
	Profile   string    `json:"profile"`
	AgentID   string    `json:"agent_id"`
	Endpoint  string    `json:"endpoint"`
	Enabled   bool      `json:"enabled"`
	ExpiresAt time.Time `json:"expires_at"`
	Inventory Inventory `json:"inventory"`
}

// Match reports one successful comparison. It grants no permission to invoke an agent.
type Match struct {
	CatalogRoute CatalogRoute `json:"catalog_route,omitzero"`
	AgentID      string       `json:"agent_id"`
	CardSHA256   string       `json:"card_sha256"`
	ExpiresAt    time.Time    `json:"expires_at"`
}

// Check takes a trusted operator policy. Only that policy selects the destination.
// A cached inventory or a previously successful match cannot replace a fresh lookup.
func Check(ctx context.Context, r io.Reader) (Match, error) {
	return check(ctx, r, Discover)
}

func check(ctx context.Context, r io.Reader, fetch func(context.Context, string, string) (Inventory, error)) (Match, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxPolicyBytes+1))
	var p policy
	if err != nil || len(body) > MaxPolicyBytes || json.Unmarshal(body, &p, json.RejectUnknownMembers(true)) != nil || !p.valid() {
		return Match{}, errors.New("invalid Agent Card policy")
	}
	if ctx.Err() != nil || !p.Enabled || !time.Now().Before(p.ExpiresAt) {
		return Match{}, errors.New("agent review is inactive")
	}
	current, err := fetch(ctx, p.Inventory.Binding, p.Endpoint)
	if err != nil {
		return Match{}, errors.New("could not validate the reviewed Agent Card")
	}
	if !p.matches(current) {
		return Match{}, errors.New("agent card or advertised scope differs from the review")
	}
	if ctx.Err() != nil || !time.Now().Before(p.ExpiresAt) {
		return Match{}, errors.New("agent review expired or check canceled during discovery")
	}
	match := Match{AgentID: p.AgentID, CardSHA256: current.CardSHA256, ExpiresAt: p.ExpiresAt}
	if p.Profile == catalogProfile {
		if !current.supportsCatalog {
			return Match{}, errors.New("agent card does not support the catalog profile")
		}
		match.CatalogRoute = CatalogRoute{
			AgentID:      p.AgentID,
			PolicySHA256: fmt.Sprintf("%x", sha256.Sum256(body)),
			ExpiresAt:    p.ExpiresAt.UTC().Format(time.RFC3339Nano),
		}
	}
	return match, nil
}

func (p policy) valid() bool {
	v := p.Inventory
	if p.Profile != "" && (p.Profile != catalogProfile || len(v.SkillIDs) != 1 || v.SkillIDs[0] != "catalog.read") {
		return false
	}
	if !skillID.MatchString(p.AgentID) || !digestPattern.MatchString(v.CardSHA256) ||
		v.ProtocolVersion != protocolVersion || len(v.SkillIDs) == 0 {
		return false
	}
	seen := make(map[string]bool, len(v.SkillIDs))
	for _, id := range v.SkillIDs {
		if !skillID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// Skills are compared as a set. The digest still covers their original order.
func (p policy) matches(got Inventory) bool {
	want := p.Inventory
	return got.CardSHA256 == want.CardSHA256 && got.Binding == want.Binding && got.ProtocolVersion == want.ProtocolVersion &&
		got.Streaming == want.Streaming && got.PushNotifications == want.PushNotifications && got.ExtendedAgentCard == want.ExtendedAgentCard &&
		slices.Equal(slices.Sorted(slices.Values(got.SkillIDs)), slices.Sorted(slices.Values(want.SkillIDs)))
}
