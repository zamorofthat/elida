package router

import (
	"net/url"
	"strings"
)

// ForwardURL returns the upstream URL for a client request: the backend's
// scheme, host and base path, with the request's path and query appended.
// A backend URL may carry a base path (https://opencode.ai/zen,
// https://openrouter.ai/api), so the request path is joined onto it, never
// substituted for it. base is not modified.
func ForwardURL(base, req *url.URL) *url.URL {
	out := *base
	out.Path = joinPath(base.Path, req.Path)
	if req.RawPath != "" || base.RawPath != "" {
		out.RawPath = joinPath(base.EscapedPath(), req.EscapedPath())
	} else {
		out.RawPath = ""
	}
	out.RawQuery = req.RawQuery
	out.Fragment = req.Fragment
	return &out
}

func joinPath(base, p string) string {
	base = strings.TrimSuffix(base, "/")
	if p == "" {
		if base == "" {
			return ""
		}
		return base
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return base + p
}
