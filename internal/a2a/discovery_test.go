package a2a

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const card = `{
  "name":"Researcher", "version":"4.2", "description":"private description",
  "supportedInterfaces":[
    {"url":"example.org:443","protocolBinding":"GRPC","protocolVersion":"1.0"},
    {"url":"ENDPOINT","protocolBinding":"JSONRPC","protocolVersion":"1.0"},
    {"url":"ENDPOINT","protocolBinding":"HTTP+JSON","protocolVersion":"1.0"}
  ],
  "capabilities":{"streaming":true,"extendedAgentCard":true},
  "defaultInputModes":["text/plain"],"defaultOutputModes":["text/plain"],
  "skills":[{"id":"catalog.read","name":"Read","description":"Look up a package","tags":["lookup"]}]
}`

func TestCatalogTransport(t *testing.T) {
	for _, roots := range []*x509.CertPool{nil, x509.NewCertPool()} {
		tr, other := NewTransport(roots), NewTransport(roots)
		if tr == other || tr.TLSClientConfig == nil || tr.TLSClientConfig == other.TLSClientConfig {
			t.Fatal("shared connection or TLS configuration")
		}
		cfg := tr.TLSClientConfig
		if cfg.MinVersion < tls.VersionTLS12 || cfg.RootCAs != roots || cfg.InsecureSkipVerify || cfg.ServerName != "" {
			t.Fatal("changed trust settings")
		}
		if tr.Proxy != nil || !tr.DisableCompression || !tr.DisableKeepAlives || tr.MaxResponseHeaderBytes != 32<<10 {
			t.Fatal("unexpected A2A network settings")
		}
	}
}

func TestDiscover(t *testing.T) {
	var requests, forbidden atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		forbidden.Add(1)
	}))
	defer other.Close()
	body := strings.Replace(card, "example.org:443", other.URL, 1)
	body = strings.Replace(body, `"name":"Researcher"`, `"iconUrl":"`+other.URL+`","name":"Researcher"`, 1)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "GET" || r.RequestURI != "/.well-known/agent-card.json" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, strings.ReplaceAll(body, "ENDPOINT", "https://"+r.Host+"/agent"))
	}))
	defer server.Close()
	endpoint := server.URL + "/agent"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ReplaceAll(body, "ENDPOINT", endpoint))))
	for _, binding := range []string{"HTTP+JSON", "JSONRPC"} {
		got, err := discover(t.Context(), server.Client().Transport, binding, endpoint)
		if err != nil || got.CardSHA256 != digest || got.Binding != binding || got.ProtocolVersion != "1.0" ||
			!got.Streaming || !got.ExtendedAgentCard || got.PushNotifications || !slices.Equal(got.SkillIDs, []string{"catalog.read"}) {
			t.Fatalf("%s inventory %+v, error %v", binding, got, err)
		}
	}
	if requests.Load() != 2 || forbidden.Load() != 0 {
		t.Fatalf("card requests %d, forbidden requests %d", requests.Load(), forbidden.Load())
	}
}

func TestDiscoveryRequiresTrustedTLS(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer server.Close()
	if _, err := Discover(t.Context(), "HTTP+JSON", server.URL); err == nil || hits.Load() != 0 {
		t.Fatal("contacted agent without trusting its certificate")
	}
}

func TestDiscoveryResponseBoundary(t *testing.T) {
	var redirects atomic.Int32
	for name, test := range map[string]struct {
		status      int
		media, body string
	}{
		"redirect":    {302, "application/json", card},
		"status":      {403, "application/json", card},
		"media type":  {200, "text/html", card},
		"over limit":  {200, "application/json", card + strings.Repeat(" ", maxCardBytes)},
		"broken json": {200, "application/json", `{"private":`},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/.well-known/agent-card.json" {
					redirects.Add(1)
					return
				}
				w.Header().Set("Location", "/private")
				w.Header().Set("Content-Type", test.media)
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, strings.ReplaceAll(test.body, "ENDPOINT", "https://"+r.Host))
			}))
			defer server.Close()
			got, err := discover(t.Context(), server.Client().Transport, "JSONRPC", server.URL)
			if err == nil || strings.Contains(err.Error(), "private") || got.CardSHA256 != "" {
				t.Fatalf("got %+v and %v", got, err)
			}
		})
	}
	if redirects.Load() != 0 {
		t.Fatal("followed a redirect")
	}
}

func TestDiscoverySelection(t *testing.T) {
	const endpoint = "https://example.org/agent"
	body := strings.ReplaceAll(card, "ENDPOINT", endpoint)
	for name, pair := range map[string][2]string{
		"wrong endpoint":         {endpoint, endpoint + "2"},
		"wrong version":          {`"1.0"`, `"0.3"`},
		"wrong binding":          {`"JSONRPC"`, `"GRPC"`},
		"duplicate interface":    {`"HTTP+JSON"`, `"JSONRPC"`},
		"tenant":                 {`"JSONRPC"`, `"JSONRPC","tenant":"private"`},
		"required extension":     {`"streaming":true`, `"extensions":[{"uri":"urn:private","required":true}]`},
		"duplicate field":        {`"streaming":true`, `"streaming":true,"streaming":false`},
		"wrong type":             {`"streaming":true`, `"streaming":"yes"`},
		"missing capability set": {`"capabilities"`, `"unused"`},
		"empty name":             {`"Researcher"`, `" "`},
		"invalid mode":           {`"text/plain"`, `"bad mode"`},
		"duplicate skill":        {`"skills":[`, `"skills":[{"id":"catalog.read","name":"S","description":"D","tags":[]},`},
		"unsafe id":              {`"catalog.read"`, `"catalog\nread"`},
		"missing tags":           {`"tags"`, `"unknown"`},
		"trailing document":      {"}]\n}", "}]\n} {}"},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.ReplaceAll(body, pair[0], pair[1])
			if changed == body {
				t.Fatal("fixture unchanged")
			}
			got, err := inspect([]byte(changed), "JSONRPC", endpoint)
			if err == nil || strings.Contains(err.Error(), "private") || got.CardSHA256 != "" {
				t.Fatalf("got %+v and %v", got, err)
			}
		})
	}
}

func TestDiscoveryRejectsUnsafeTargets(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	for _, endpoint := range []string{"", "https://", "http://127.0.0.1", strings.Replace(server.URL, "//", "//private@", 1), server.URL + "?private", server.URL + "#private", server.URL + "//", server.URL + "/a/../b", server.URL + "/%2e%2e/agent"} {
		if _, err := discover(t.Context(), server.Client().Transport, "JSONRPC", endpoint); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("unexpected error %v", err)
		}
	}
	if _, err := discover(t.Context(), server.Client().Transport, "GRPC", server.URL); err == nil {
		t.Fatal("accepted gRPC")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Discover(ctx, "JSONRPC", server.URL); err == nil {
		t.Fatal("ignored cancellation")
	}
	if hits.Load() != 0 {
		t.Fatal("contacted an invalid target")
	}
}
