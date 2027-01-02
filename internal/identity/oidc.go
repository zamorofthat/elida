// Package identity verifies OIDC ID tokens for the ELIDA control API.
package identity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Config binds a single issuer and client to exact subject and group names.
type Config struct {
	Enabled      bool              `yaml:"enabled" json:"enabled"`
	Issuer       string            `yaml:"issuer" json:"issuer"`
	ClientID     string            `yaml:"client_id" json:"client_id"`
	SubjectRoles map[string]string `yaml:"subject_roles,omitempty" json:"subject_roles,omitempty"`
	GroupRoles   map[string]string `yaml:"group_roles,omitempty" json:"group_roles,omitempty"`
}

func ValidRole(role string) bool {
	switch role {
	case "viewer", "operator", "approver", "admin":
		return true
	}
	return false
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if !validEndpoint(c.Issuer) || strings.Contains(c.Issuer, "?") {
		return errors.New("OIDC issuer must be an HTTPS URL without credentials, query or fragment")
	}
	if !validName(c.ClientID) {
		return errors.New("OIDC requires a client_id")
	}
	if len(c.SubjectRoles) == 0 && len(c.GroupRoles) == 0 {
		return errors.New("OIDC requires at least one subject_roles or group_roles mapping")
	}
	for subject, role := range c.SubjectRoles {
		if !validSubject(subject) || !ValidRole(role) {
			return errors.New("invalid OIDC subject_roles mapping")
		}
	}
	for group, role := range c.GroupRoles {
		if !validName(group) || !ValidRole(role) {
			return errors.New("invalid OIDC group_roles mapping")
		}
	}
	return nil
}

func validName(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.Contains(s, "${") &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

// OIDC Core section 2 limits subject identifiers to 255 ASCII characters.
func validSubject(s string) bool {
	return validName(s) && len(s) <= 255 && strings.IndexFunc(s, func(r rune) bool { return r > unicode.MaxASCII }) < 0
}

func validEndpoint(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		validName(s) && !strings.ContainsAny(s, "# ")
}

// Principal binds a verified subject to one configured role until its ID token expires.
type Principal struct {
	Subject   string
	Role      string
	ExpiresAt time.Time
}

var (
	ErrInvalidToken = errors.New("invalid OIDC ID token")
	ErrNoRole       = errors.New("OIDC identity has no unambiguous role")
)

type Verifier struct {
	cfg    Config
	tokens *oidc.IDTokenVerifier
}

// New discovers the issuer once. Reuse the verifier so go-oidc can cache
// signing keys and refresh them on key rotation.
func New(ctx context.Context, cfg Config) (*Verifier, error) {
	return newVerifier(ctx, cfg, http.DefaultTransport)
}

func newVerifier(ctx context.Context, cfg Config, transport http.RoundTripper) (*Verifier, error) {
	if !cfg.Enabled {
		return nil, errors.New("OIDC is disabled")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport:     boundedTransport{transport},
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), cfg.Issuer)
	if err != nil {
		// Discovery and verification errors can include raw remote responses or claims.
		return nil, errors.New("OIDC issuer discovery failed")
	}
	var metadata oidc.ProviderConfig
	if err := provider.Claims(&metadata); err != nil || metadata.IssuerURL != cfg.Issuer || !validEndpoint(metadata.JWKSURL) {
		return nil, errors.New("invalid OIDC issuer or HTTPS jwks_uri in discovery")
	}
	cfg.SubjectRoles = maps.Clone(cfg.SubjectRoles)
	cfg.GroupRoles = maps.Clone(cfg.GroupRoles)
	return &Verifier{cfg: cfg, tokens: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})}, nil
}

// Both discovery and key refresh read entire documents into memory.
type boundedTransport struct{ http.RoundTripper }

func (t boundedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, 1<<20)
	return resp, nil
}

// Verify authenticates an ID token intended solely for this control client.
// Roles supplied directly by a token are never trusted.
func (v *Verifier) Verify(ctx context.Context, rawIDToken string) (Principal, error) {
	token, err := v.tokens.Verify(ctx, rawIDToken)
	if err != nil || !idTokenHeader(rawIDToken) {
		return Principal{}, ErrInvalidToken
	}
	// Exact keys avoid granting permissions through a similarly named custom
	// claim ("Groups") or treating a null authorized party as absent.
	var claims map[string]any
	if token.Claims(&claims) != nil || !v.validClaims(token, claims) {
		return Principal{}, ErrInvalidToken
	}
	role, err := v.cfg.mappedRole(token.Subject, claims)
	if err != nil {
		return Principal{}, err
	}
	return Principal{Subject: token.Subject, Role: role, ExpiresAt: token.Expiry}, nil
}

func (v *Verifier) validClaims(token *oidc.IDToken, claims map[string]any) bool {
	// go-oidc allows an issuer alias for Google and additional audiences.
	// ELIDA trusts only the configured issuer and one dedicated client.
	if token.Issuer != v.cfg.Issuer || claims["iss"] != token.Issuer ||
		len(token.Audience) != 1 ||
		!validSubject(token.Subject) || claims["sub"] != token.Subject {
		return false
	}
	audience := claims["aud"]
	if list, ok := audience.([]any); ok {
		if len(list) != 1 {
			return false
		}
		audience = list[0]
	}
	if audience != v.cfg.ClientID {
		return false
	}
	if azp, present := claims["azp"]; present && azp != v.cfg.ClientID {
		return false
	}
	if use, present := claims["token_use"]; present && use != "id" {
		return false
	}
	if _, present := claims["events"]; present { // e.g. a back-channel logout token
		return false
	}

	// Require numeric dates and enforce nbf without go-oidc's five-minute leeway.
	issued, issuedOK := claims["iat"].(float64)
	expires, expiresOK := claims["exp"].(float64)
	now := time.Now()
	if !issuedOK || !expiresOK || int64(issued) != token.IssuedAt.Unix() || int64(expires) != token.Expiry.Unix() ||
		token.IssuedAt.After(now) || !now.Before(token.Expiry) {
		return false
	}
	if raw, present := claims["nbf"]; present {
		nbf, ok := raw.(float64)
		if !ok || nbf > float64(now.Unix()) {
			return false
		}
	}
	return true
}

func (c Config) mappedRole(subject string, claims map[string]any) (string, error) {
	role := c.SubjectRoles[subject]
	raw, present := claims["groups"]
	groups, ok := raw.([]any)
	if present && !ok {
		return "", ErrInvalidToken
	}
	for _, value := range groups {
		group, ok := value.(string)
		if !ok {
			return "", ErrInvalidToken
		}
		match := c.GroupRoles[group]
		if match == "" {
			continue
		}
		if role != "" && role != match {
			return "", ErrNoRole
		}
		role = match
	}
	if role == "" {
		return "", ErrNoRole
	}
	return role, nil
}

// go-oidc checks the signature but does not expose the protected typ header.
// Reject explicitly typed access tokens, even from the same client and issuer.
func idTokenHeader(raw string) bool {
	header, _, _ := strings.Cut(raw, ".")
	b, err := base64.RawURLEncoding.DecodeString(header)
	var h struct {
		Type string `json:"typ"`
	}
	if err != nil || json.Unmarshal(b, &h) != nil {
		return false
	}
	return h.Type == "" || strings.EqualFold(h.Type, "JWT") || strings.EqualFold(h.Type, "application/jwt")
}
