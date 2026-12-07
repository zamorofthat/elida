package translate

import (
	"crypto/sha256"
	"encoding/hex"
)

// ToolIDStyle is the form of tool-call ID a backend accepts. An ID the
// backend would reject is replaced by one derived from it, the same way
// every time, so a tool result still matches its call and no table of
// rewritten IDs has to be kept for the session.
type ToolIDStyle int

const (
	// ToolIDsAny passes IDs through unchanged.
	ToolIDsAny ToolIDStyle = iota
	// ToolIDsMistral is exactly nine letters and digits.
	ToolIDsMistral
	// ToolIDsAnthropic is one or more letters, digits, "_" and "-".
	ToolIDsAnthropic
)

const (
	mistralIDLength = 9
	alphanumeric    = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// Map returns id in the form the style accepts: id itself when it already
// fits, otherwise an ID derived from it.
func (s ToolIDStyle) Map(id string) string {
	switch s {
	case ToolIDsMistral:
		if len(id) == mistralIDLength && only(id, isAlphanumeric) {
			return id
		}
		sum := sha256.Sum256([]byte(id))
		out := make([]byte, mistralIDLength)
		for i := range out {
			out[i] = alphanumeric[int(sum[i])%len(alphanumeric)]
		}
		return string(out)
	case ToolIDsAnthropic:
		if id != "" && only(id, func(c byte) bool { return isAlphanumeric(c) || c == '_' || c == '-' }) {
			return id
		}
		sum := sha256.Sum256([]byte(id))
		return "toolu_" + hex.EncodeToString(sum[:12])
	default:
		return id
	}
}

func isAlphanumeric(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func only(s string, ok func(byte) bool) bool {
	for i := 0; i < len(s); i++ {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}
