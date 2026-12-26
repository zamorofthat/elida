package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

// safeIDValue matches derived values usable verbatim in a session ID.
var safeIDValue = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// ClaudeCodeSessionHeader is the header Claude Code sends to identify a
// conversation; its subagents share it.
const ClaudeCodeSessionHeader = "X-Claude-Code-Session-Id"

type clientIdentityKey struct{}
type clientIdentity struct {
	client, id string
	kv         bool
}

// WithClientIdentity passes the locally resolved identity across the upgrade.
// Keep it off the wire so a header cannot supply or overwrite the client.
func WithClientIdentity(ctx context.Context, client, id string, kv bool) context.Context {
	return context.WithValue(ctx, clientIdentityKey{}, clientIdentity{client: client, id: id, kv: kv})
}

// ClientIdentity returns an empty client for requests without a named key.
func ClientIdentity(ctx context.Context) (client, id string, kv bool) {
	identity, _ := ctx.Value(clientIdentityKey{}).(clientIdentity)
	return identity.client, identity.id, identity.kv
}

// NamedSessionID scopes HTTP and WebSocket sessions to the same client.
func NamedSessionID(client, id, backend string) string {
	if id == "" {
		id = "default-" + backend
	}
	return client + ":" + id
}

// SafeID reports whether v can be used verbatim as a session ID.
func SafeID(v string) bool {
	return safeIDValue.MatchString(v)
}

// DeriveIDFromBody derives a session ID from a JSON request body.
// Precedence: bodyPaths (explicit config, tried in order, first non-empty
// string wins) over the OpenAI "user" field. Empty path entries are skipped.
// Returns "" when nothing derivable — callers fall back to IP-hash sessions.
// Derived IDs deliberately contain no backend component, so one conversation
// keeps one session across backend failover (integration feedback #4).
func DeriveIDFromBody(body []byte, openaiUser bool, bodyPaths ...string) string {
	hasPath := false
	for _, p := range bodyPaths {
		if p != "" {
			hasPath = true
			break
		}
	}
	if len(body) == 0 || (!openaiUser && !hasPath) {
		return ""
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return ""
	}
	for _, p := range bodyPaths {
		if p == "" {
			continue
		}
		if v := lookupPath(data, p); v != "" {
			return formatDerivedID(v)
		}
	}
	if openaiUser {
		if u, ok := data["user"].(string); ok && u != "" {
			return formatDerivedID(u)
		}
	}
	return ""
}

// lookupPath walks a dot-separated key path and returns the string leaf, or "".
func lookupPath(data map[string]any, path string) string {
	cur := any(data)
	for _, key := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = obj[key]
		if !ok {
			return ""
		}
	}
	s, _ := cur.(string)
	return s
}

// formatDerivedID returns "user-<value>" for safe values, or a bounded
// stable hash form for long/unsafe ones.
func formatDerivedID(v string) string {
	if SafeID(v) {
		return "user-" + v
	}
	sum := sha256.Sum256([]byte(v))
	return "user-" + hex.EncodeToString(sum[:8])
}
