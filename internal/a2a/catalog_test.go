package a2a

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"
)

func catalogPolicy(endpoint, body string) string {
	return strings.Replace(reviewed(endpoint, body), `"enabled":true`, `"enabled":true,"profile":"catalog.read/v1"`, 1)
}

func matchCard(t *testing.T, policy, body string) (Match, error) {
	t.Helper()
	return check(t.Context(), strings.NewReader(policy), func(_ context.Context, binding, url string) (Inventory, error) {
		return inspect([]byte(body), binding, url)
	})
}

func TestCatalogRouteWire(t *testing.T) {
	route := CatalogRoute{AgentID: "stock", PolicySHA256: strings.Repeat("a", 64), ExpiresAt: "2030-01-01T00:00:00.123Z"}
	raw, err := json.Marshal(route)
	var got CatalogRoute
	if err != nil || json.Unmarshal(raw, &got) != nil || got != route {
		t.Fatal("canonical destination rejected", err)
	}
	for _, bad := range []string{
		"null", "{}",
		strings.Replace(string(raw), "stock", "other agent", 1),
		strings.Replace(string(raw), route.PolicySHA256, strings.ToUpper(route.PolicySHA256), 1),
		strings.Replace(string(raw), route.ExpiresAt, "tomorrow", 1),
		strings.Replace(string(raw), "Z", "+00:00", 1),
		strings.Replace(string(raw), ".123Z", ".1230Z", 1),
	} {
		if json.Unmarshal([]byte(bad), &got) == nil {
			t.Fatal("accepted invalid destination", bad)
		}
	}
}

func TestCatalogRoute(t *testing.T) {
	const endpoint = "https://agent.example/lookup"
	body := strings.NewReplacer("ENDPOINT", endpoint, "text/plain", "application/json").Replace(card)
	pin := catalogPolicy(endpoint, body)
	ordinary := strings.Replace(pin, `,"profile":"catalog.read/v1"`, "", 1)
	m, err := matchCard(t, ordinary, body)
	if err != nil || m.CatalogRoute != (CatalogRoute{}) {
		t.Fatalf("ordinary check produced route %+v, %v", m, err)
	}
	data, err := json.Marshal(m)
	if err != nil || strings.Contains(string(data), "catalog_route") {
		t.Fatal("changed ordinary check output")
	}
	for _, binding := range []string{"JSONRPC", "HTTP+JSON"} {
		t.Run(binding, func(t *testing.T) {
			policy := strings.Replace(pin, "JSONRPC", binding, 1)
			match, err := matchCard(t, policy, body)
			route := match.CatalogRoute
			if err != nil || route.AgentID != "catalog-agent" || route.ExpiresAt != match.ExpiresAt.UTC().Format(time.RFC3339Nano) ||
				route.PolicySHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(policy))) {
				t.Fatalf("unexpected route %+v err %v", route, err)
			}
			raw, err := json.Marshal(route)
			if err != nil || strings.Contains(string(raw), endpoint) || strings.Contains(string(raw), "private") {
				t.Fatal("unexpected route metadata")
			}
			again, err := matchCard(t, policy, body)
			if err != nil || again.CatalogRoute != route {
				t.Fatal("changed route for identical review")
			}
			for _, change := range []string{policy + " ", strings.Replace(policy, "catalog-agent", "other-agent", 1)} {
				other, err := matchCard(t, change, body)
				if err != nil || other.CatalogRoute.PolicySHA256 == route.PolicySHA256 {
					t.Fatal("reused a different policy's route")
				}
			}
		})
	}
}

func TestCatalogProfileScope(t *testing.T) {
	const endpoint = "https://agent.example/lookup"
	base := strings.NewReplacer("ENDPOINT", endpoint, "text/plain", "application/json").Replace(card)
	for name, tc := range map[string]struct {
		from, to string
		ok       bool
	}{
		"skill JSON override":  {`"skills":[{`, `"skills":[{"inputModes":["application/json"],"outputModes":["application/json"],`, true},
		"wrong default":        {`"application/json"`, `"text/plain"`, false},
		"input override":       {`"skills":[{`, `"skills":[{"inputModes":["text/plain"],`, false},
		"output override":      {`"skills":[{`, `"skills":[{"outputModes":["image/png"],`, false},
		"empty override":       {`"skills":[{`, `"skills":[{"outputModes":[],`, false},
		"null override":        {`"skills":[{`, `"skills":[{"inputModes":null,`, false},
		"bad override":         {`"skills":[{`, `"skills":[{"inputModes":true,`, false},
		"agent authentication": {`"capabilities":{`, `"securityRequirements":[{"schemes":{"auth":{}}}],"capabilities":{`, false},
		"skill authentication": {`"skills":[{`, `"skills":[{"securityRequirements":[{}],`, false},
		"empty requirements":   {`"skills":[{`, `"skills":[{"securityRequirements":[],`, true},
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(base, tc.from, tc.to, 1)
			if body == base {
				t.Fatal("fixture unchanged")
			}
			policy := catalogPolicy(endpoint, body)
			m, err := matchCard(t, policy, body)
			if tc.ok != (err == nil) || tc.ok != (m.CatalogRoute != (CatalogRoute{})) {
				t.Fatalf("match %+v err %v", m, err)
			}
			if _, err := matchCard(t, reviewed(endpoint, body), body); err != nil {
				t.Fatalf("ordinary discovery affected: %v", err)
			}
		})
	}
}

func TestCatalogOverridesTakePrecedence(t *testing.T) {
	const endpoint = "https://agent.example/lookup"
	body := strings.ReplaceAll(card, "ENDPOINT", endpoint)
	body = strings.Replace(body, `"skills":[{`, `"skills":[{"inputModes":["application/json"],"outputModes":["application/json"],`, 1)
	if got, err := matchCard(t, catalogPolicy(endpoint, body), body); err != nil || got.CatalogRoute == (CatalogRoute{}) {
		t.Fatalf("skill overrides should supersede text defaults: %v", err)
	}
}

func TestCatalogProfileRejectsBroaderPolicyBeforeLookup(t *testing.T) {
	pin := catalogPolicy("https://agent.example/lookup", card)
	for _, pair := range [][2]string{{"catalog.read/v1", "other/v1"}, {`"catalog.read"`, `"catalog.write"`}, {`"catalog.read"`, `"catalog.read","catalog.write"`}} {
		policy := strings.Replace(pin, pair[0], pair[1], 1)
		if policy == pin {
			t.Fatal("fixture unchanged")
		}
		got, err := check(t.Context(), strings.NewReader(policy), func(context.Context, string, string) (Inventory, error) {
			t.Fatal("contacted unapproved profile")
			return Inventory{}, nil
		})
		if err == nil || got != (Match{}) {
			t.Fatal("unexpected access")
		}
	}
}

func TestCatalogRouteBindsOneEndpointOnSharedCard(t *testing.T) {
	const first = "https://agent.example/first"
	const second = "https://agent.example/second"
	body := strings.NewReplacer("ENDPOINT", first, "text/plain", "application/json").Replace(card)
	body = strings.Replace(body, `"supportedInterfaces":[`, `"supportedInterfaces":[{"url":"`+second+`","protocolBinding":"JSONRPC","protocolVersion":"1.0"},`, 1)
	a := catalogPolicy(first, body)
	b := strings.Replace(a, first, second, 1)
	firstMatch, err := matchCard(t, a, body)
	if err != nil {
		t.Fatal(err)
	}
	secondMatch, err := matchCard(t, b, body)
	if err != nil {
		t.Fatal(err)
	}
	if firstMatch.CardSHA256 != secondMatch.CardSHA256 || firstMatch.CatalogRoute.PolicySHA256 == secondMatch.CatalogRoute.PolicySHA256 {
		t.Fatal("different selected endpoints on one card must have distinct routes")
	}
}
