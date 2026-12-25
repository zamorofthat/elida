package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

func testConfig(issuer string) Config {
	return Config{
		Enabled: true, Issuer: issuer, ClientID: "elida-control",
		SubjectRoles: map[string]string{"user-123": "admin"},
		GroupRoles:   map[string]string{"audit": "viewer", "review": "approver", "ops": "operator"},
	}
}

func TestConfig(t *testing.T) {
	if err := (Config{}).Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), Config{}); err == nil {
		t.Fatal("disabled OIDC created a verifier")
	}
	for _, issuer := range []string{"", "http://id.example.com", "https://user:secret@id.example.com", "https://id.example.com?tenant=1", "https://id.example.com#fragment", "https:///one", "https://:443", "https://id.example.com/${TENANT}"} {
		if err := testConfig(issuer).Validate(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("unexpected validation result for %q: %v", issuer, err)
		}
	}
	for name, mutate := range map[string]func(*Config){
		"client":     func(c *Config) { c.ClientID = " " },
		"no mapping": func(c *Config) { c.SubjectRoles = nil; c.GroupRoles = nil },
		"subject":    func(c *Config) { c.SubjectRoles["\t"] = "viewer" },
		"group":      func(c *Config) { c.GroupRoles[""] = "operator" },
		"role":       func(c *Config) { c.GroupRoles["ops"] = "superuser" },
		"case":       func(c *Config) { c.SubjectRoles["user-123"] = "Admin" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig("https://id.example.com/tenant")
			mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func testKey(t *testing.T) jose.JSONWebKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return jose.JSONWebKey{Key: key, Algorithm: "EdDSA", Use: "sig"}
}

func sign(t *testing.T, key jose.JSONWebKey, typ jose.ContentType, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key.Key}, (&jose.SignerOptions{}).WithType(typ))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signer.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	result, err := signed.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func testClaims(issuer string) map[string]any {
	now := time.Now()
	return map[string]any{"iss": issuer, "sub": "user-123", "aud": "elida-control", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}
}

const discoveryPath = "/tenant/.well-known/openid-configuration"

func serveIssuer(t *testing.T, keys http.HandlerFunc) (*Verifier, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(discoveryPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                "https://" + r.Host + "/tenant",
			"jwks_uri":                              "https://" + r.Host + "/keys",
			"id_token_signing_alg_values_supported": []string{"EdDSA"},
		}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("/keys", keys)
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	cfg := testConfig(server.URL + "/tenant")
	verifier, err := newVerifier(t.Context(), cfg, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	// Replacing live config must not mutate an existing verifier.
	clear(cfg.SubjectRoles)
	clear(cfg.GroupRoles)
	return verifier, cfg.Issuer
}

func TestVerify(t *testing.T) {
	key := testKey(t)
	v, issuer := serveIssuer(t, func(w http.ResponseWriter, _ *http.Request) {
		if err := json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key.Public()}}); err != nil {
			t.Error(err)
		}
	})
	expiry := time.Now().Add(time.Minute).Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		changes map[string]any
		want    Principal
		wantErr error
	}{
		{"subject", nil, Principal{"user-123", "admin", expiry}, nil},
		{"group", map[string]any{"sub": "other", "groups": []string{"unknown", "ops", "ops"}, "aud": []string{"elida-control"}, "azp": "elida-control"}, Principal{"other", "operator", expiry}, nil},
		{"case sensitive groups", map[string]any{"sub": "other", "groups": []string{"Ops"}}, Principal{}, ErrNoRole},
		{"custom group claim", map[string]any{"sub": "other", "Groups": []string{"ops"}}, Principal{}, ErrNoRole},
		{"implicit role forbidden", map[string]any{"sub": "other", "role": "admin", "email": "user-123"}, Principal{}, ErrNoRole},
		{"conflicting groups", map[string]any{"sub": "other", "groups": []string{"audit", "review"}}, Principal{}, ErrNoRole},
		{"subject conflicts with group", map[string]any{"groups": []string{"review"}}, Principal{}, ErrNoRole},
		{"bad groups", map[string]any{"groups": "ops"}, Principal{}, ErrInvalidToken},
		{"bad group element", map[string]any{"groups": []any{nil}}, Principal{}, ErrInvalidToken},
		{"empty subject", map[string]any{"sub": "", "groups": []string{"ops"}}, Principal{}, ErrInvalidToken},
		{"missing subject", map[string]any{"sub": nil, "groups": []string{"ops"}}, Principal{}, ErrInvalidToken},
		{"control character", map[string]any{"sub": "bad\nsubject", "groups": []string{"ops"}}, Principal{}, ErrInvalidToken},
		{"issuer", map[string]any{"iss": issuer + "/"}, Principal{}, ErrInvalidToken},
		{"audience", map[string]any{"aud": "other"}, Principal{}, ErrInvalidToken},
		{"extra audience", map[string]any{"aud": []string{"elida-control", "other"}, "azp": "elida-control"}, Principal{}, ErrInvalidToken},
		{"wrong party", map[string]any{"azp": "sensitive-claim"}, Principal{}, ErrInvalidToken},
		{"empty party", map[string]any{"azp": ""}, Principal{}, ErrInvalidToken},
		{"null party", map[string]any{"azp": nil}, Principal{}, ErrInvalidToken},
		{"access token", map[string]any{"token_use": "access"}, Principal{}, ErrInvalidToken},
		{"expired", map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}, Principal{}, ErrInvalidToken},
		{"issued in future", map[string]any{"iat": time.Now().Add(30 * time.Second).Unix()}, Principal{}, ErrInvalidToken},
		{"not yet valid", map[string]any{"nbf": time.Now().Add(30 * time.Second).Unix()}, Principal{}, ErrInvalidToken},
		{"logout token", map[string]any{"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": struct{}{}}}, Principal{}, ErrInvalidToken},
		{"invalid issue date type", map[string]any{"iat": "1710000000"}, Principal{}, ErrInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := testClaims(issuer)
			claims["exp"] = expiry.Unix()
			for k, value := range tc.changes {
				claims[k] = value
			}
			got, err := v.Verify(t.Context(), sign(t, key, "JWT", claims))
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %+v, %v; want %+v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
	for _, missing := range []string{"exp", "iat", "aud", "iss", "sub"} {
		claims := testClaims(issuer)
		// Similar names from custom claims cannot stand in for a required claim.
		claims[strings.ToUpper(missing)] = claims[missing]
		delete(claims, missing)
		if got, err := v.Verify(t.Context(), sign(t, key, "JWT", claims)); got != (Principal{}) || !errors.Is(err, ErrInvalidToken) {
			t.Errorf("missing %s: %+v %v", missing, got, err)
		}
	}
	for _, token := range []string{"sensitive-value", "eyJhbGciOiJub25lIn0.e30.", sign(t, testKey(t), "JWT", testClaims(issuer)), sign(t, key, "at+jwt", testClaims(issuer))} {
		if got, err := v.Verify(t.Context(), token); got != (Principal{}) || err != ErrInvalidToken {
			t.Errorf("invalid token: %+v, %v", got, err)
		}
	}
}

func TestSigningKeyCacheAndRotation(t *testing.T) {
	first, second := testKey(t), testKey(t)
	var calls atomic.Int32
	v, issuer := serveIssuer(t, func(w http.ResponseWriter, _ *http.Request) {
		pub := first.Public()
		if calls.Add(1) > 1 {
			pub = second.Public()
		}
		if err := json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{pub}}); err != nil {
			t.Error(err)
		}
	})
	for _, key := range []jose.JSONWebKey{first, first, second} {
		if _, err := v.Verify(t.Context(), sign(t, key, "JWT", testClaims(issuer))); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("got %d key requests, want 2", got)
	}
}

func TestDiscoveryRejectsUnsafeEndpoints(t *testing.T) {
	for _, endpoint := range []string{"", "http://example.com/keys", "https://user:secret@example.com/keys", "/keys", "https://example.com/keys#fragment", "wrong issuer", "redirect", "oversized"} {
		t.Run(endpoint, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != discoveryPath {
					t.Error("discovery followed redirect")
					return
				}
				issuer := "https://" + r.Host + "/tenant"
				keys := endpoint
				switch endpoint {
				case "redirect":
					http.Redirect(w, r, "/untrusted", http.StatusFound)
					return
				case "wrong issuer":
					issuer = "https://secret.example.com"
					keys = "https://example.com/keys"
				case "oversized":
					keys = "https://example.com/keys"
					_, _ = w.Write([]byte(strings.Repeat(" ", 1<<20)))
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": keys})
			}))
			defer srv.Close()
			if _, err := newVerifier(t.Context(), testConfig(srv.URL+"/tenant"), srv.Client().Transport); err == nil || strings.Contains(err.Error(), "secret") {
				t.Errorf("unsafe discovery result: %v", err)
			}
		})
	}
}

func TestSigningKeyRedirectRejected(t *testing.T) {
	v, issuer := serveIssuer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Error("signing key request followed redirect")
			return
		}
		http.Redirect(w, r, "/keys?redirected=true", http.StatusFound)
	})
	if got, err := v.Verify(t.Context(), sign(t, testKey(t), "JWT", testClaims(issuer))); got != (Principal{}) || err != ErrInvalidToken {
		t.Errorf("key redirect: %+v, %v", got, err)
	}
}
