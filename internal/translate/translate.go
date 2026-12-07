// Package translate converts between the Anthropic Messages API and the
// OpenAI Chat Completions API: requests, replies, reply streams and errors,
// in both directions. It is pure: no network, no clock, no state beyond one
// stream's converter.
//
// What one API can say and the other cannot is left out and counted in a
// Dropped report, never silently: thinking blocks (their signatures cannot be
// produced or checked by another provider), cache_control, server-side tools,
// and request options the other API has no field for.
package translate

import (
	"bytes"
	"encoding/json"
)

// DefaultMaxTokens is the max_tokens given to an Anthropic backend when the
// OpenAI request names none: Anthropic requires the field.
const DefaultMaxTokens = 4096

// Dropped counts what a translation left out, by kind: "thinking",
// "cache_control", "server_tool", "option:top_k" and so on.
type Dropped map[string]int

// RequestOptions say how a request is addressed to the backend it is
// translated for.
type RequestOptions struct {
	// Model is the backend's model. It replaces the one the client asked for.
	Model string
	// MaxTokens caps the reply length the request asks for; 0 = no cap.
	MaxTokens int
	// DefaultMaxTokens is used for an Anthropic backend when the request
	// names no limit; 0 = DefaultMaxTokens.
	DefaultMaxTokens int
	// MaxTokensField is the field an OpenAI-format backend reads the reply
	// limit from: "max_tokens" (the default) or "max_completion_tokens".
	MaxTokensField string
	// ToolIDs is the form of tool-call ID an OpenAI-format backend accepts.
	ToolIDs ToolIDStyle
}

// Request is a translated request.
type Request struct {
	// Body is the request in the backend's format.
	Body []byte
	// Model is the model the client asked for.
	Model string
	// Stream reports whether the client asked for a streamed reply.
	Stream bool
	// IncludeUsage reports whether an OpenAI client asked for the usage
	// chunk at the end of its stream.
	IncludeUsage bool
	// Dropped is what the backend's format had no place for.
	Dropped Dropped
}

// ResponseOptions say how a reply is presented to the client.
type ResponseOptions struct {
	// Model is the model the client asked for. Replies carry it, not the
	// backend's own.
	Model string
	// Created is the Unix time an OpenAI-format reply reports.
	Created int64
	// IncludeUsage adds the usage chunk to an OpenAI-format stream.
	IncludeUsage bool
}

// marshal encodes v as compact JSON without escaping HTML characters.
func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
