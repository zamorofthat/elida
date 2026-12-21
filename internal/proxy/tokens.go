package proxy

import (
	"encoding/json"
	"net/http"
	"strings"

	"elida/internal/session"
)

// TokenUsage represents extracted token usage from an LLM API response
type TokenUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	// CachedTokens is the part of PromptTokens the provider served from its
	// prompt cache.
	CachedTokens  int64 `json:"cached_tokens,omitempty"`
	CacheReported bool  `json:"-"`
}

// ToolCallInfo represents extracted tool/function call information
type ToolCallInfo struct {
	Name      string `json:"name"`
	Type      string `json:"type"` // "function", "code_interpreter", etc.
	ID        string `json:"id"`
	Arguments string `json:"arguments"` // JSON-encoded arguments string
	// Definition marks a tool the request offers the model, not a call the
	// model made. Definitions are reported for visibility but never recorded
	// as calls.
	Definition bool `json:"definition,omitempty"`
}

// ExtractTokenUsage extracts token usage from an LLM API response body.
// Supports OpenAI, Anthropic, and other common formats.
func ExtractTokenUsage(body []byte) *TokenUsage {
	if len(body) == 0 {
		return nil
	}

	// Chat Completions and Responses use different field names even
	// when both include total_tokens. Anthropic separates cache reads.
	var reply struct {
		Usage struct {
			usageCounts
			TotalTokens int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &reply) == nil {
		u := reply.Usage
		in, out := u.prompt(), u.completion()
		if in > 0 || out > 0 || u.TotalTokens > 0 {
			total := u.TotalTokens
			if total <= 0 {
				total = in + out
			}
			cached, reported := u.cached()
			return &TokenUsage{PromptTokens: in, CompletionTokens: out, TotalTokens: total, CachedTokens: cached, CacheReported: reported}
		}
	}

	// Try Ollama format
	var ollamaResp struct {
		PromptEvalCount int64 `json:"prompt_eval_count"`
		EvalCount       int64 `json:"eval_count"`
	}
	if json.Unmarshal(body, &ollamaResp) == nil {
		if ollamaResp.PromptEvalCount > 0 || ollamaResp.EvalCount > 0 {
			return &TokenUsage{
				PromptTokens:     ollamaResp.PromptEvalCount,
				CompletionTokens: ollamaResp.EvalCount,
				TotalTokens:      ollamaResp.PromptEvalCount + ollamaResp.EvalCount,
			}
		}
	}

	return nil
}

// addTokenUsage adds one reply's usage to the session's totals. resp is the
// backend response the usage came from: the size of the request it answers,
// next to the prompt tokens counted for it, is what later requests of the
// session are sized by.
func addTokenUsage(sess *session.Session, u *TokenUsage, resp *http.Response, backend string) {
	if resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	var size int64
	if resp.Request != nil {
		size = resp.Request.ContentLength
		if cf, _ := resp.Request.Context().Value(crossFormatKey{}).(*crossFormat); cf != nil {
			// Translation can synthesize zeroes or omit usage entirely.
			u = cf.nativeUsage
			if cf.nativeStream != nil {
				u = cf.nativeStream.Usage()
			}
			if cf.clientBytes > 0 {
				size = cf.clientBytes
			}
		}
	}
	if u == nil {
		sess.RecordReply(backend, 0, 0, nil)
		return
	}
	var cached *int64
	if u.CacheReported {
		cached = &u.CachedTokens
	}
	if resp.Request != nil {
		if obs, _ := resp.Request.Context().Value(kvObservationKey{}).(*kvObservation); obs != nil {
			obs.turn.PromptTokens = u.PromptTokens
			obs.turn.CachedPromptTokens = cached
			obs.output = u.CompletionTokens
		}
	}
	sess.RecordReply(backend, u.PromptTokens, u.CompletionTokens, cached)
	if size > 0 {
		sess.SetPromptSample(u.PromptTokens, size)
	}
}

// ExtractToolCalls extracts tool/function calls from a request body.
// Supports OpenAI function calling and tool_calls format.
func ExtractToolCalls(body []byte) []ToolCallInfo {
	if len(body) == 0 {
		return nil
	}

	var result []ToolCallInfo

	// Try OpenAI messages format with tool_calls
	var openaiToolReq struct {
		Messages []struct {
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &openaiToolReq) == nil {
		for _, msg := range openaiToolReq.Messages {
			for _, tc := range msg.ToolCalls {
				if tc.Function.Name != "" {
					result = append(result, ToolCallInfo{
						Name:      tc.Function.Name,
						Type:      tc.Type,
						ID:        tc.ID,
						Arguments: tc.Function.Arguments,
					})
				}
			}
		}
		if len(result) > 0 {
			return result
		}
	}

	// Try OpenAI tools definition format (for tracking what tools are available)
	var openaiToolsDef struct {
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if json.Unmarshal(body, &openaiToolsDef) == nil {
		for _, tool := range openaiToolsDef.Tools {
			if tool.Function.Name != "" {
				result = append(result, ToolCallInfo{
					Name:       tool.Function.Name,
					Type:       tool.Type,
					Definition: true,
				})
			}
		}
		if len(result) > 0 {
			return result
		}
	}

	// Try Anthropic tool_use format
	var anthropicReq struct {
		Messages []struct {
			Content interface{} `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &anthropicReq) == nil {
		for _, msg := range anthropicReq.Messages {
			// Content can be array of content blocks
			if contentArr, ok := msg.Content.([]interface{}); ok {
				for _, block := range contentArr {
					if blockMap, ok := block.(map[string]interface{}); ok {
						if blockType, ok := blockMap["type"].(string); ok && blockType == "tool_use" {
							if name, ok := blockMap["name"].(string); ok {
								id, _ := blockMap["id"].(string)
								args := ""
								if input, ok := blockMap["input"]; ok && input != nil {
									if argBytes, err := json.Marshal(input); err == nil {
										args = string(argBytes)
									}
								}
								result = append(result, ToolCallInfo{
									Name:      name,
									Type:      "tool_use",
									ID:        id,
									Arguments: args,
								})
							}
						}
					}
				}
			}
		}
		if len(result) > 0 {
			return result
		}
	}

	// Try to find function calls in JSON using simple pattern matching
	// This catches cases where the format isn't exactly OpenAI or Anthropic
	bodyStr := string(body)
	if strings.Contains(bodyStr, `"function"`) || strings.Contains(bodyStr, `"tool_calls"`) {
		// Generic extraction for function names
		var generic map[string]interface{}
		if json.Unmarshal(body, &generic) == nil {
			extractToolsRecursive(generic, &result)
		}
	}

	return result
}

// extractToolsRecursive recursively searches for tool/function names in a JSON structure
func extractToolsRecursive(data interface{}, result *[]ToolCallInfo) {
	switch v := data.(type) {
	case map[string]interface{}:
		// Check if this is a function/tool definition with arguments
		if name, ok := v["name"].(string); ok {
			if _, hasFunction := v["function"]; hasFunction || strings.Contains(name, "_") {
				args := extractArgumentsFromMap(v)
				*result = append(*result, ToolCallInfo{
					Name:      name,
					Type:      "function",
					Arguments: args,
				})
			}
		}
		// consumed is set when this map's "function" child has been
		// extracted here; the recursion below must not extract it a second
		// time (a name with "_" would otherwise match the branch above when
		// the child itself is visited, turning one call into two).
		consumed := false
		if funcDef, ok := v["function"].(map[string]interface{}); ok {
			if name, ok := funcDef["name"].(string); ok {
				consumed = true
				args := ""
				if a, ok := funcDef["arguments"].(string); ok {
					args = a
				} else {
					args = extractArgumentsFromMap(funcDef)
				}
				*result = append(*result, ToolCallInfo{
					Name:      name,
					Type:      "function",
					Arguments: args,
				})
			}
		}
		// Recurse into children
		for k, child := range v {
			if consumed && k == "function" {
				continue
			}
			extractToolsRecursive(child, result)
		}
	case []interface{}:
		for _, item := range v {
			extractToolsRecursive(item, result)
		}
	}
}

// extractArgumentsFromMap tries to extract arguments/input from a map
func extractArgumentsFromMap(m map[string]interface{}) string {
	// Try "arguments" as string (OpenAI-style)
	if a, ok := m["arguments"].(string); ok {
		return a
	}
	// Try "arguments" as object
	if a, ok := m["arguments"]; ok && a != nil {
		if argBytes, err := json.Marshal(a); err == nil {
			return string(argBytes)
		}
	}
	// Try "input" as object (Anthropic-style)
	if input, ok := m["input"]; ok && input != nil {
		if argBytes, err := json.Marshal(input); err == nil {
			return string(argBytes)
		}
	}
	return ""
}

// ExtractToolCallsFromResponse extracts tool calls from an LLM response.
// This is for when the model decides to call tools.
func ExtractToolCallsFromResponse(body []byte) []ToolCallInfo {
	if len(body) == 0 {
		return nil
	}

	var result []ToolCallInfo

	// OpenAI response format with tool_calls
	var openaiResp struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &openaiResp) == nil {
		for _, choice := range openaiResp.Choices {
			for _, tc := range choice.Message.ToolCalls {
				if tc.Function.Name != "" {
					result = append(result, ToolCallInfo{
						Name:      tc.Function.Name,
						Type:      tc.Type,
						ID:        tc.ID,
						Arguments: tc.Function.Arguments,
					})
				}
			}
		}
		if len(result) > 0 {
			return result
		}
	}

	// Anthropic response format with tool_use
	var anthropicResp struct {
		Content []struct {
			Type  string      `json:"type"`
			ID    string      `json:"id"`
			Name  string      `json:"name"`
			Input interface{} `json:"input"`
		} `json:"content"`
	}
	if json.Unmarshal(body, &anthropicResp) == nil {
		for _, block := range anthropicResp.Content {
			if block.Type == "tool_use" && block.Name != "" {
				args := ""
				if block.Input != nil {
					if argBytes, err := json.Marshal(block.Input); err == nil {
						args = string(argBytes)
					}
				}
				result = append(result, ToolCallInfo{
					Name:      block.Name,
					Type:      "tool_use",
					ID:        block.ID,
					Arguments: args,
				})
			}
		}
	}

	if len(result) > 0 {
		return result
	}

	// Generic fallback for non-standard providers (llama.cpp, Ollama, LangChain, etc.)
	// that use tool_calls or function structures but don't match OpenAI/Anthropic exactly
	bodyStr := string(body)
	if strings.Contains(bodyStr, `"tool_calls"`) || strings.Contains(bodyStr, `"function"`) || strings.Contains(bodyStr, `"tool_use"`) {
		var generic map[string]interface{}
		if json.Unmarshal(body, &generic) == nil {
			extractToolsRecursive(generic, &result)
		}
	}

	return result
}
