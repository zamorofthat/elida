package websocket

import (
	"net/url"
	"testing"
)

// A WebSocket backend configured with a base path must be dialled under it.
func TestBuildBackendURLKeepsTheBackendBasePath(t *testing.T) {
	base, _ := url.Parse("wss://voice.example.com/realtime")
	orig, _ := url.Parse("/v1/stream?model=x")
	if got, want := buildBackendURL(base, orig).String(), "wss://voice.example.com/realtime/v1/stream?model=x"; got != want {
		t.Errorf("backend URL = %q, want %q", got, want)
	}
}
