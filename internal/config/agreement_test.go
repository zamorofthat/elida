package config

import "testing"

func TestAgreementModes(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		legacy bool
		want   string
	}{
		{"", false, "disabled"}, {"", true, "audit"}, {"audit", false, "audit"}, {"disabled", true, "disabled"}, {"enforce", false, "enforce"},
	} {
		cfg := AgreementConfig{Mode: tc.mode, Observe: tc.legacy}
		if got := cfg.EffectiveMode(); got != tc.want {
			t.Errorf("%+v got %s", tc, got)
		}
	}
	c := DefaultConfig()
	c.Session.Agreement.Mode = "invalid"
	if c.Validate().Valid {
		t.Fatal("accepted invalid mode")
	}
	c.Session.Agreement.Mode = "enforce"
	c.Policy.Mode = "enforce"
	c.Proxy.Auth.Enabled = false
	if c.Validate().Valid {
		t.Fatal("accepted enforce without named keys")
	}
	c.Proxy.Auth.Enabled = true
	c.Proxy.Auth.Keys = []ProxyAuthKey{{Name: "a", Key: "a-key"}}
	c.Session.Store = "redis"
	if c.Validate().Valid {
		t.Fatal("accepted enforce across replicas")
	}
}
