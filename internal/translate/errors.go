package translate

import (
	"encoding/json"
	"net/http"
	"strings"
)

// statusOverloaded is Anthropic's "overloaded" status, which net/http has no
// name for.
const statusOverloaded = 529

// maxErrorText bounds the text taken from an error body that is not JSON.
const maxErrorText = 2000

// OpenAIErrorToAnthropic turns an OpenAI-format error reply into an
// Anthropic one, with a status an Anthropic client reads the same way.
func OpenAIErrorToAnthropic(status int, body []byte) (int, []byte) {
	kind := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		kind = "authentication_error"
	case status == http.StatusForbidden:
		kind = "permission_error"
	case status == http.StatusNotFound:
		kind = "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		kind = "request_too_large"
	case status == http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case status == http.StatusServiceUnavailable || status == statusOverloaded:
		kind, status = "overloaded_error", statusOverloaded
	case status >= 500:
		kind = "api_error"
	case status == http.StatusRequestTimeout || status == http.StatusConflict:
		// Clients retry these two; they keep their status.
		kind = "api_error"
	default:
		status = http.StatusBadRequest
	}
	return status, AnthropicError(kind, errorMessage(status, body))
}

// AnthropicError is an error reply in Anthropic's format.
func AnthropicError(kind, message string) []byte {
	return marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": kind, "message": message},
	})
}

// AnthropicErrorToOpenAI turns an Anthropic error reply into an
// OpenAI-format one, with a status an OpenAI client reads the same way.
func AnthropicErrorToOpenAI(status int, body []byte) (int, []byte) {
	var in struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &in)
	kind, code := openAIErrorKind(in.Error.Type, status)
	if status == statusOverloaded {
		status = http.StatusServiceUnavailable
	}
	return status, OpenAIError(kind, code, errorMessage(status, body))
}

// openAIErrorKind is the OpenAI error type and code for an Anthropic error
// type, or for the status alone when the reply named none.
func openAIErrorKind(anthropicType string, status int) (kind, code string) {
	switch anthropicType {
	case "authentication_error":
		return "authentication_error", "invalid_api_key"
	case "permission_error":
		return "permission_error", ""
	case "rate_limit_error":
		return "rate_limit_error", "rate_limit_exceeded"
	case "not_found_error":
		return "invalid_request_error", "model_not_found"
	case "invalid_request_error", "request_too_large":
		return "invalid_request_error", ""
	case "":
		if status < 500 {
			return "invalid_request_error", ""
		}
	}
	return "server_error", ""
}

// OpenAIError is an error reply in OpenAI's format. An empty code is sent as
// null.
func OpenAIError(kind, code, message string) []byte {
	var codeValue any
	if code != "" {
		codeValue = code
	}
	return marshal(map[string]any{
		"error": map[string]any{"message": message, "type": kind, "param": nil, "code": codeValue},
	})
}

// errorMessage finds the message in an error reply of either format, or of
// neither: {"error":{"message":…}}, {"error":"…"}, {"message":…}, plain
// text, or nothing at all.
func errorMessage(status int, body []byte) string {
	var in struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &in) == nil {
		var nested struct {
			Message string `json:"message"`
		}
		if s, ok := asString(in.Error); ok && s != "" {
			return s
		}
		if json.Unmarshal(in.Error, &nested) == nil && nested.Message != "" {
			return nested.Message
		}
		if in.Message != "" {
			return in.Message
		}
	}
	if text := strings.TrimSpace(string(body)); text != "" {
		if len(text) > maxErrorText {
			text = text[:maxErrorText]
		}
		return text
	}
	return http.StatusText(status)
}
