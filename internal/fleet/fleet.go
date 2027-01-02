package fleet

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	adminPath  = "/control/fleet"
	syncPath   = adminPath + "/sync"
	maxMessage = 16 << 10
)

// Fleet holds a single role. A disabled fleet has no effect on admission.
type Fleet struct {
	manager *manager
	agent   *agent
}

// New resolves credentials once, without placing them in Config or disk state.
func New(cfg Config) (*Fleet, error) {
	tokens, err := cfg.credentials()
	if err != nil {
		return nil, err
	}
	f := &Fleet{}
	switch {
	case cfg.IsManager():
		f.manager, err = loadManager(cfg, tokens)
		if err != nil {
			return nil, err
		}
	case cfg.IsAgent():
		cfg.defaults()
		f.agent = &agent{
			id: cfg.ID, token: tokens[cfg.ID],
			endpoint: strings.TrimSuffix(cfg.ManagerURL, "/") + syncPath,
			interval: cfg.PollInterval, maxStale: cfg.MaxStale,
			client: &http.Client{
				Timeout: 5 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			},
		}
	}
	return f, nil
}

// Require explicit suspended and allowed_models in all three places that
// accept policy: admin updates, manager state and agent responses. Omitting a
// field must never silently lift a restriction.
type policy struct {
	ID            string   `json:"id"`
	Revision      uint64   `json:"revision"`
	Suspended     *bool    `json:"suspended"`
	AllowedModels []string `json:"allowed_models"`
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)

func (p policy) valid() bool {
	if !idPattern.MatchString(p.ID) || p.Revision == 0 || p.Suspended == nil ||
		p.AllowedModels == nil || len(p.AllowedModels) > 64 {
		return false
	}
	seen := make(map[string]bool, len(p.AllowedModels))
	for _, m := range p.AllowedModels {
		if !modelPattern.MatchString(m) || seen[m] {
			return false
		}
		seen[m] = true
	}
	return true
}

type heartbeat struct {
	ID              string  `json:"id"`
	AppliedRevision *uint64 `json:"applied_revision"`
}

// Decode one bounded JSON value. Reject duplicate, miscased and unknown fields.
func decode(r io.Reader, limit int64, dst any) bool {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	return err == nil && int64(len(data)) <= limit && json.Unmarshal(data, dst, json.RejectUnknownMembers(true)) == nil
}
