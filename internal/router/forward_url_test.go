package router

import (
	"net/url"
	"testing"
)

// A backend URL may carry a base path (OpenCode Zen at https://opencode.ai/zen,
// OpenRouter at https://openrouter.ai/api). The client's path is appended to
// it; replacing it sent every request to the wrong upstream URL.
func TestForwardURLKeepsTheBackendBasePath(t *testing.T) {
	cases := []struct{ base, req, want string }{
		{"https://opencode.ai/zen", "/v1/chat/completions?x=1", "https://opencode.ai/zen/v1/chat/completions?x=1"},
		{"https://opencode.ai/zen/", "/v1/chat/completions", "https://opencode.ai/zen/v1/chat/completions"},
		{"https://api.anthropic.com", "/v1/messages?beta=true", "https://api.anthropic.com/v1/messages?beta=true"},
		{"https://api.anthropic.com/", "/v1/messages", "https://api.anthropic.com/v1/messages"},
		{"http://localhost:11434", "/api/chat", "http://localhost:11434/api/chat"},
		{"https://h/base", "/a%2Fb/c", "https://h/base/a%2Fb/c"},
	}
	for _, c := range cases {
		base, _ := url.Parse(c.base)
		req, _ := url.Parse(c.req)
		if got := ForwardURL(base, req).String(); got != c.want {
			t.Errorf("ForwardURL(%q, %q) = %q, want %q", c.base, c.req, got, c.want)
		}
	}
}

// ForwardURL must not modify the backend's URL, which is shared by every request.
func TestForwardURLLeavesTheBaseUntouched(t *testing.T) {
	base, _ := url.Parse("https://opencode.ai/zen")
	req, _ := url.Parse("/v1/models")
	ForwardURL(base, req)
	if base.String() != "https://opencode.ai/zen" {
		t.Errorf("base changed to %q", base.String())
	}
}
