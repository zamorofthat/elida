// Package a2a inspects public Agent Cards without registering agents or sending tasks.
package a2a

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	maxCardBytes    = 256 << 10
	protocolVersion = "1.0"
)

// Inventory contains untrusted claims about one explicitly selected interface.
// CardSHA256 covers the original bytes, including fields omitted from the inventory.
type Inventory struct {
	supportsCatalog   bool
	CardSHA256        string   `json:"card_sha256"`
	ProtocolVersion   string   `json:"protocol_version"`
	Binding           string   `json:"binding"`
	SkillIDs          []string `json:"skill_ids"`
	Streaming         bool     `json:"streaming"`
	PushNotifications bool     `json:"push_notifications"`
	ExtendedAgentCard bool     `json:"extended_agent_card"`
}

// NewTransport uses fresh connections for card lookups and messages.
// Leave Proxy nil so environment settings cannot reroute them.
func NewTransport(roots *x509.CertPool) *http.Transport {
	return &http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 << 10,
	}
}

// Discover fetches the well-known card on the operator-supplied origin.
func Discover(ctx context.Context, binding, endpoint string) (Inventory, error) {
	return discover(ctx, NewTransport(nil), binding, endpoint)
}

func discover(ctx context.Context, transport http.RoundTripper, binding, endpoint string) (Inventory, error) {
	if binding != "JSONRPC" && binding != "HTTP+JSON" {
		return Inventory{}, errors.New("select JSONRPC or HTTP+JSON")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(endpoint, "?#%") ||
		u.String() != endpoint || !plainPath(u.Path) {
		return Inventory{}, errors.New("expected a plain HTTPS interface URL without credentials, query or fragment")
	}
	u.Path = "/.well-known/agent-card.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Inventory{}, errors.New("invalid discovery URL")
	}
	req.Header.Set("Accept", "application/json")
	client := http.Client{
		Transport:     transport,
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return Inventory{}, errors.New("could not retrieve Agent Card over HTTPS")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Inventory{}, fmt.Errorf("agent card returned HTTP %d", resp.StatusCode)
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || resp.Header.Get("Content-Encoding") != "" {
		return Inventory{}, errors.New("expected an uncompressed application/json Agent Card")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCardBytes+1))
	if err != nil || len(body) > maxCardBytes {
		return Inventory{}, errors.New("unreadable Agent Card or size exceeds 256 KiB")
	}
	return inspect(body, binding, endpoint)
}

func plainPath(p string) bool {
	if p == "" || p == "/" {
		return true
	}
	return !strings.Contains(p, "//") && path.Clean(p) == strings.TrimSuffix(p, "/")
}

type agentCard struct {
	Security    jsontext.Value `json:"securityRequirements"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Version     string         `json:"version"`
	Interfaces  []struct {
		URL     string `json:"url"`
		Binding string `json:"protocolBinding"`
		Version string `json:"protocolVersion"`
		Tenant  string `json:"tenant"`
	} `json:"supportedInterfaces"`
	Capabilities *struct {
		Streaming  bool `json:"streaming"`
		Push       bool `json:"pushNotifications"`
		Extended   bool `json:"extendedAgentCard"`
		Extensions []struct {
			Required bool `json:"required"`
		} `json:"extensions"`
	} `json:"capabilities"`
	Input  []string `json:"defaultInputModes"`
	Output []string `json:"defaultOutputModes"`
	Skills []struct {
		Security    jsontext.Value `json:"securityRequirements"`
		Input       jsontext.Value `json:"inputModes"`
		Output      jsontext.Value `json:"outputModes"`
		ID          string         `json:"id"`
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Tags        []string       `json:"tags"`
	} `json:"skills"`
}

var skillID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func inspect(body []byte, binding, endpoint string) (Inventory, error) {
	var c agentCard
	if json.Unmarshal(body, &c) != nil || strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Description) == "" ||
		strings.TrimSpace(c.Version) == "" || c.Capabilities == nil || len(c.Skills) == 0 || !validModes(c.Input) || !validModes(c.Output) {
		return Inventory{}, errors.New("invalid Agent Card or missing required fields")
	}
	matches := 0
	for _, i := range c.Interfaces {
		if i.URL == endpoint && i.Binding == binding && i.Version == protocolVersion {
			if i.Tenant != "" {
				return Inventory{}, errors.New("tenant-specific interfaces are unsupported")
			}
			matches++
		}
	}
	if matches != 1 {
		return Inventory{}, errors.New("expected one matching A2A 1.0 interface")
	}
	for _, ext := range c.Capabilities.Extensions {
		if ext.Required {
			return Inventory{}, errors.New("required Agent Card extension is unsupported")
		}
	}
	seen := make(map[string]bool, len(c.Skills))
	ids := make([]string, 0, len(c.Skills))
	for _, s := range c.Skills {
		if !skillID.MatchString(s.ID) || seen[s.ID] || strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Description) == "" || s.Tags == nil {
			return Inventory{}, errors.New("invalid or duplicate Agent Card skill")
		}
		seen[s.ID] = true
		ids = append(ids, s.ID)
	}
	return Inventory{
		supportsCatalog:   c.supportsCatalog(),
		CardSHA256:        fmt.Sprintf("%x", sha256.Sum256(body)),
		ProtocolVersion:   protocolVersion,
		Binding:           binding,
		SkillIDs:          ids,
		Streaming:         c.Capabilities.Streaming,
		PushNotifications: c.Capabilities.Push,
		ExtendedAgentCard: c.Capabilities.Extended,
	}, nil
}

func validModes(modes []string) bool {
	for _, m := range modes {
		media, _, err := mime.ParseMediaType(m)
		if err != nil || !strings.Contains(media, "/") {
			return false
		}
	}
	return len(modes) > 0
}
