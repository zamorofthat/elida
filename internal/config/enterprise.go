package config

import (
	"errors"
	"os"

	"elida/internal/pdp"
)

// GovernsInference selects the strict HTTP admission path. Control-only
// deployments retain the existing proxy transports.
func (c *Config) GovernsInference() bool {
	return c.Fleet.IsAgent() || c.ExternalPolicy.Enabled || c.Approvals.Requires("inference")
}

func (c *Config) ValidateEnterprise() error {
	auth := c.Control.Auth
	oidc := auth.OIDC
	if err := oidc.Validate(); err != nil {
		return err
	}
	if err := c.Approvals.Validate(); err != nil {
		return err
	}
	if err := c.Fleet.Validate(); err != nil {
		return err
	}
	if _, err := pdp.New(c.ExternalPolicy); err != nil {
		return err
	}
	if oidc.Enabled || c.Approvals.Enabled || c.Fleet.IsManager() {
		if !c.Control.Enabled || !auth.Enabled || (!oidc.Enabled && auth.APIKey == "") {
			return errors.New("OIDC, approvals and fleet management require an enabled, authenticated control API")
		}
	}
	if c.Approvals.Enabled {
		reviewer := false
		for _, role := range oidc.SubjectRoles {
			reviewer = reviewer || role == "approver"
		}
		for _, role := range oidc.GroupRoles {
			reviewer = reviewer || role == "approver"
		}
		if !oidc.Enabled || !reviewer {
			return errors.New("approvals require a dedicated OIDC approver mapping")
		}
		if len(c.Approvals.Actions) == 0 && !c.ExternalPolicy.Enabled {
			return errors.New("approvals require actions or external policy")
		}
		if c.Approvals.Requires("fleet.write") && !c.Fleet.IsManager() {
			return errors.New("fleet.write requires a fleet manager")
		}
	}
	if c.GovernsInference() {
		a := c.Proxy.Auth
		if !a.Enabled || len(a.Keys) == 0 || len(validateProxyAuthKeys(a)) != 0 || len(a.TrustedNetworks) > 0 || a.APIKey != "" {
			return errors.New("governed inference requires named proxy keys only, without trusted network bypass")
		}
		if c.WebSocket.Enabled || c.Failover.Enabled {
			return errors.New("governed inference requires WebSocket and model failover disabled")
		}
		for _, k := range a.Keys {
			if !usableCredential(k.Key) {
				return errors.New("governed inference requires resolved proxy keys")
			}
		}
	}
	if !oidc.Enabled && !c.GovernsInference() && !c.Fleet.IsManager() {
		return nil
	}
	if auth.Enabled && auth.APIKey != "" && !usableCredential(auth.APIKey) {
		return errors.New("control API key must be resolved")
	}
	// Never let a policy service, fleet agent or named client hold a credential
	// accepted for another trust boundary on this instance.
	keys := []string{auth.APIKey, c.Proxy.Auth.APIKey}
	for _, k := range c.Proxy.Auth.Keys {
		keys = append(keys, k.Key)
	}
	for _, reporter := range c.Control.OutcomeReporters {
		keys = append(keys, reporter.Key, reporter.ReviewerKey)
	}
	if c.ExternalPolicy.Enabled && c.ExternalPolicy.TokenEnv != "" {
		keys = append(keys, os.Getenv(c.ExternalPolicy.TokenEnv))
	}
	seen := map[string]bool{}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if seen[key] {
			return errors.New("governance credentials must be distinct")
		}
		seen[key] = true
		if err := c.Fleet.ValidateAdminToken(key); err != nil {
			return err
		}
	}
	return nil
}
