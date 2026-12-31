package a2a

import (
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCatalogResolve(t *testing.T) {
	var requests atomic.Int32
	var drift atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "GET" || r.RequestURI != "/.well-known/agent-card.json" {
			t.Error("unexpected network access")
		}
		w.Header().Set("Content-Type", "application/json")
		body := jsonCatalogCard("https://" + r.Host + "/catalog")
		if drift.Load() {
			body += " "
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	target := srv.URL + "/catalog"
	body := jsonCatalogCard(target)
	raw := catalogPolicy(target, body)
	match, matchErr := matchCard(t, raw, body)
	if matchErr != nil {
		t.Fatal(matchErr)
	}
	route := match.CatalogRoute
	for _, bad := range []string{"", raw + " ", strings.Repeat("a", MaxPolicyBytes+1)} {
		if _, err := route.Resolve(t.Context(), []byte(bad), roots); err == nil {
			t.Fatal("accepted changed policy")
		}
	}
	other := route
	other.AgentID = "not-approved"
	if _, err := other.Resolve(t.Context(), []byte(raw), roots); err == nil || requests.Load() != 0 {
		t.Fatal("unapproved discovery")
	}
	got, err := route.Resolve(t.Context(), []byte(raw), roots)
	if err != nil || got.Binding != "JSONRPC" || got.Endpoint != target || requests.Load() != 1 {
		t.Fatal("reviewed interface unavailable", err)
	}
	drift.Store(true)
	if dst, err := route.Resolve(t.Context(), []byte(raw), roots); err == nil || dst != (CatalogTarget{}) || requests.Load() != 2 {
		t.Fatal("drift accepted")
	}
}

func jsonCatalogCard(endpoint string) string {
	return strings.NewReplacer("ENDPOINT", endpoint, "text/plain", "application/json").Replace(card)
}
