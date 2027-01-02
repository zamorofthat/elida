// Package pdp consults an external policy decision point using the OPA data API.
package pdp

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config enables an optional remote policy check. TokenEnv names a variable
// containing a bearer token. The token itself is never part of the config.
type Config struct {
	Enabled  bool          `yaml:"enabled" json:"enabled"`
	Endpoint string        `yaml:"endpoint" json:"endpoint"`
	TokenEnv string        `yaml:"token_env,omitempty" json:"token_env,omitempty"`
	Timeout  time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

var (
	envName    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	tokenValue = regexp.MustCompile(`^[!-~]+$`)
)

// Validate checks configuration without resolving credentials.
func (cfg Config) Validate() error {
	if !cfg.Enabled {
		return nil
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(cfg.Endpoint, "?#") {
		return errors.New("pdp: endpoint must be an absolute URL without credentials, query or fragment")
	}
	loopback := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return errors.New("pdp: endpoint requires HTTPS except on loopback")
	}
	if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return errors.New("pdp: invalid endpoint port")
		}
	}
	if cfg.Timeout < 0 || cfg.Timeout > 30*time.Second {
		return errors.New("pdp: timeout must be between 0 and 30s")
	}
	if cfg.TokenEnv != "" && !envName.MatchString(cfg.TokenEnv) {
		return errors.New("pdp: token_env must name an environment variable")
	}
	return nil
}

// ValidateAndResolveToken validates the configuration and returns the optional
// bearer token for credential comparisons or client initialization.
func (cfg Config) ValidateAndResolveToken() (string, error) {
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	if !cfg.Enabled || cfg.TokenEnv == "" {
		return "", nil
	}
	token := os.Getenv(cfg.TokenEnv)
	if !tokenValue.MatchString(token) {
		return "", errors.New("pdp: token_env refers to a missing or invalid bearer token")
	}
	return token, nil
}

// Client can be shared by concurrent request handlers.
type Client struct {
	endpoint string
	token    string
	http     *http.Client
}

// New returns a nil client when disabled. Enabled clients resolve their token
// once at startup and default to a two-second deadline.
func New(cfg Config) (*Client, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	token, err := cfg.ValidateAndResolveToken()
	if err != nil {
		return nil, err
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	return &Client{
		endpoint: cfg.Endpoint,
		token:    token,
		http: &http.Client{
			Timeout:       cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				MaxResponseHeaderBytes: 16 << 10,
				IdleConnTimeout:        90 * time.Second,
				DisableCompression:     true,
			},
		},
	}, nil
}
