package translate

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// OpenAIResponseToAnthropic turns a Chat Completions reply into a Messages
// reply, and counts what the reply carried that a Messages reply cannot.
func OpenAIResponseToAnthropic(body []byte, opts ResponseOptions) ([]byte, Dropped, error) {
	var in struct {
		ID      string `json:"id"`
		Choices []struct {
			Message      openAIMessage `json:"message"`
			FinishReason string        `json:"finish_reason"`
		} `json:"choices"`
		Usage *openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, nil, fmt.Errorf("translate: reading the OpenAI reply: %w", err)
	}
	if len(in.Choices) == 0 {
		return nil, nil, errors.New("translate: the OpenAI reply has no choices")
	}
	// The reasoning fields some servers add are read here only, to count
	// them: a Messages reply has no place for reasoning it cannot sign.
	var reasoning struct {
		Choices []struct {
			Message struct {
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				Reasoning        json.RawMessage `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal(body, &reasoning)
	d := Dropped{}
	if m := reasoning.Choices[0].Message; present(m.ReasoningContent) || present(m.Reasoning) {
		d["reasoning"]++
	}
	choice := in.Choices[0]
	id := anthropicMessageID(in.ID)
	content, err := assistantToAnthropic(choice.Message, strings.TrimPrefix(id, "msg_"), nil, d)
	if err != nil {
		return nil, nil, fmt.Errorf("translate: reading the OpenAI reply: %w", err)
	}
	if content == nil {
		content = []map[string]any{}
	}
	calledTools := false
	for _, block := range content {
		calledTools = calledTools || block["type"] == "tool_use"
	}
	return marshal(map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         opts.Model,
		"content":       content,
		"stop_reason":   stopReason(choice.FinishReason, calledTools),
		"stop_sequence": nil,
		"usage":         usageToAnthropic(in.Usage),
	}), d, nil
}

// AnthropicResponseToOpenAI turns a Messages reply into a Chat Completions
// reply, and counts the blocks a Chat Completions reply cannot carry.
func AnthropicResponseToOpenAI(body []byte, opts ResponseOptions) ([]byte, Dropped, error) {
	var in struct {
		Type       string           `json:"type"`
		ID         string           `json:"id"`
		Content    []anthropicBlock `json:"content"`
		StopReason string           `json:"stop_reason"`
		Usage      *anthropicUsage  `json:"usage"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, nil, fmt.Errorf("translate: reading the Anthropic reply: %w", err)
	}
	if in.Type == "error" {
		return nil, nil, errors.New("translate: the Anthropic reply is an error")
	}
	d := Dropped{}
	var text strings.Builder
	var calls []any
	for _, b := range in.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			calls = append(calls, map[string]any{
				"id":       b.ID,
				"type":     "function",
				"function": map[string]any{"name": b.Name, "arguments": compactJSON(b.Input)},
			})
		case "thinking", "redacted_thinking":
			d["thinking"]++
		default:
			d[b.Type]++
		}
	}
	message := map[string]any{"role": "assistant", "content": nil}
	if text.Len() > 0 {
		message["content"] = text.String()
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
	}
	out := map[string]any{
		"id":      openAICompletionID(in.ID),
		"object":  "chat.completion",
		"created": opts.Created,
		"model":   opts.Model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finishReason(in.StopReason)}},
	}
	if in.Usage != nil {
		out["usage"] = usageToOpenAI(*in.Usage)
	}
	return marshal(out), d, nil
}

// anthropicMessageID is an OpenAI completion ID in the form of an Anthropic
// message ID. A reply that carries no ID is given a random one, so two
// replies never share an ID or the tool-call IDs made from it.
func anthropicMessageID(id string) string {
	id = strings.TrimPrefix(id, "chatcmpl-")
	if id == "" {
		id = randomID()
	}
	if strings.HasPrefix(id, "msg_") {
		return id
	}
	return "msg_" + id
}

// openAICompletionID is an Anthropic message ID in the form of an OpenAI
// completion ID.
func openAICompletionID(id string) string {
	id = strings.TrimPrefix(id, "msg_")
	if id == "" {
		id = randomID()
	}
	return "chatcmpl-" + id
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// madeUpToolID is the ID given to the nth tool call of a reply when the
// backend sent none. reply is the reply's own ID, which keeps the made-up
// IDs of different replies apart.
func madeUpToolID(reply string, n int) string {
	return ToolIDsAnthropic.Map(fmt.Sprintf("toolu_%s_%d", reply, n))
}

// stopReason is an OpenAI finish_reason as an Anthropic stop_reason. Whether
// a reply stops for tool use is decided by whether it calls a tool, not by
// what the server called it: some OpenAI-compatible servers report "stop"
// for a tool call, and a "tool_calls" reply with no usable call would leave
// the client waiting to run nothing.
func stopReason(finish string, calledTools bool) string {
	switch {
	case finish == "length":
		return "max_tokens"
	case finish == "content_filter":
		return "refusal"
	case calledTools:
		return "tool_use"
	}
	return "end_turn"
}

// finishReason is an Anthropic stop_reason as an OpenAI finish_reason.
func finishReason(stop string) string {
	switch stop {
	case "tool_use":
		return "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}

// usageToAnthropic is OpenAI usage in Anthropic's terms. Anthropic's
// input_tokens leaves out what was read from the cache; OpenAI's
// prompt_tokens includes it.
func usageToAnthropic(u *openAIUsage) map[string]any {
	var in, out, cached int64
	if u != nil {
		in, out = u.PromptTokens, u.CompletionTokens
		if u.PromptTokensDetails != nil {
			cached = min(u.PromptTokensDetails.CachedTokens, in)
		}
	}
	return map[string]any{
		"input_tokens":                in - cached,
		"output_tokens":               out,
		"cache_read_input_tokens":     cached,
		"cache_creation_input_tokens": 0,
	}
}

// usageToOpenAI is Anthropic usage in OpenAI's terms: cache reads and writes
// are prompt tokens, and the reads are reported as cached.
func usageToOpenAI(u anthropicUsage) map[string]any {
	prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	out := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      prompt + u.OutputTokens,
	}
	if u.CacheReadInputTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadInputTokens}
	}
	return out
}
