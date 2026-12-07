package proxy

import (
	"net/http/httptest"
	"net/url"
	"testing"

	"elida/internal/router"
)

// A backend configured with a base path must receive requests under it.
func TestCreateBackendRequestKeepsTheBackendBasePath(t *testing.T) {
	base, _ := url.Parse("https://opencode.ai/zen")
	r := httptest.NewRequest("POST", "/v1/chat/completions?stream=1", nil)
	req := (&Proxy{}).createBackendRequest(r, nil, &router.Backend{Name: "zen", URL: base})
	if got, want := req.URL.String(), "https://opencode.ai/zen/v1/chat/completions?stream=1"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
}
