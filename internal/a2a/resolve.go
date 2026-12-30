package a2a

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// CatalogTarget contains only the operator-selected interface. Do not log it.
type CatalogTarget struct {
	Binding, Endpoint string
	Streaming         bool
}

func (route CatalogRoute) MatchesPolicy(body []byte) bool {
	return len(body) > 0 && len(body) <= maxPolicyBytes && route.PolicySHA256 == fmt.Sprintf("%x", sha256.Sum256(body))
}

// Resolve checks the local pin before any discovery request. No field from
// the card can select a network destination, including on a retry.
func (route CatalogRoute) Resolve(ctx context.Context, body []byte, roots *x509.CertPool) (CatalogTarget, error) {
	invalid := errors.New("A2A catalog review unavailable")
	until, ok := route.Deadline()
	if !ok || !time.Now().Before(until) || !route.MatchesPolicy(body) {
		return CatalogTarget{}, invalid
	}
	var p policy
	if json.Unmarshal(body, &p, json.RejectUnknownMembers(true)) != nil || p.Profile != catalogProfile || p.AgentID != route.AgentID || !p.ExpiresAt.Equal(until) {
		return CatalogTarget{}, invalid
	}
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 32 << 10,
	}
	match, err := check(ctx, bytes.NewReader(body), func(ctx context.Context, binding, endpoint string) (Inventory, error) {
		return discover(ctx, tr, binding, endpoint)
	})
	if err != nil || match.CatalogRoute != route {
		return CatalogTarget{}, invalid
	}
	return CatalogTarget{Binding: p.Inventory.Binding, Endpoint: p.Endpoint, Streaming: p.Inventory.Streaming}, nil
}
