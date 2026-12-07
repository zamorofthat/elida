package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// anthropicOptionsKept are the Anthropic request fields that reach an
// OpenAI-format request in some form.
var anthropicOptionsKept = map[string]bool{
	"model": true, "system": true, "messages": true, "max_tokens": true, "stop_sequences": true,
	"stream": true, "temperature": true, "top_p": true, "tools": true, "tool_choice": true,
}

// AnthropicRequestToOpenAI turns an Anthropic Messages request into an
// OpenAI Chat Completions request for opts.Model.
func AnthropicRequestToOpenAI(body []byte, opts RequestOptions) (*Request, error) {
	var in anthropicRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("translate: reading the Anthropic request: %w", err)
	}
	d := Dropped{}
	dropOptions(body, anthropicOptionsKept, d)

	system, err := anthropicBlocks(in.System)
	if err != nil {
		return nil, fmt.Errorf("translate: reading system: %w", err)
	}
	// System text goes into one leading system message, wherever it was
	// said: not every OpenAI-compatible server accepts one mid-conversation.
	// A system message can also add tools to the conversation.
	var systemTexts []string
	tools := in.Tools
	takeSystem := func(blocks []anthropicBlock) {
		for _, b := range blocks {
			countCacheControl(b, d)
			switch {
			case b.Type == "text":
				if b.Text != "" {
					systemTexts = append(systemTexts, b.Text)
				}
			case b.Type == "tool_addition" && b.Tool != nil:
				tools = append(tools, b.Tool.Definition)
			default:
				d[b.Type]++
			}
		}
	}
	takeSystem(system)
	var conversation []any
	for i, m := range in.Messages {
		blocks, err := anthropicBlocks(m.Content)
		if err != nil {
			return nil, fmt.Errorf("translate: reading message %d: %w", i, err)
		}
		switch m.Role {
		case "system":
			takeSystem(blocks)
		case "assistant":
			conversation = append(conversation, assistantToOpenAI(blocks, opts.ToolIDs, d)...)
		default:
			conversation = append(conversation, userToOpenAI(blocks, opts.ToolIDs, d)...)
		}
	}
	messages := []any{}
	if len(systemTexts) > 0 {
		messages = append(messages, map[string]any{"role": "system", "content": strings.Join(systemTexts, "\n\n")})
	}
	messages = append(messages, conversation...)

	out := map[string]any{"model": opts.Model, "messages": messages}
	if in.MaxTokens != nil {
		field := opts.MaxTokensField
		if field == "" {
			field = "max_tokens"
		}
		out[field] = capTokens(*in.MaxTokens, opts.MaxTokens)
	}
	if len(in.StopSequences) > 0 {
		out["stop"] = in.StopSequences
	}
	if in.Temperature != nil {
		out["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		out["top_p"] = *in.TopP
	}
	if in.Stream {
		out["stream"] = true
		// Without this an OpenAI-format stream reports no token usage.
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	if tools := toolsToOpenAI(tools, d); len(tools) > 0 {
		out["tools"] = tools
		if in.ToolChoice != nil {
			if choice := toolChoiceToOpenAI(*in.ToolChoice); choice != nil {
				out["tool_choice"] = choice
			}
			if in.ToolChoice.DisableParallelToolUse {
				out["parallel_tool_calls"] = false
			}
		}
	}
	return &Request{Body: marshal(out), Model: in.Model, Stream: in.Stream, Dropped: d}, nil
}

func countCacheControl(b anthropicBlock, d Dropped) {
	if present(b.CacheControl) {
		d["cache_control"]++
	}
}

// userToOpenAI turns one Anthropic user turn into OpenAI messages: a tool
// message per tool_result, which OpenAI wants directly after the call, then
// one user message with the rest.
func userToOpenAI(blocks []anthropicBlock, ids ToolIDStyle, d Dropped) []any {
	var out, parts, toolImages []any
	for _, b := range blocks {
		countCacheControl(b, d)
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": b.Text})
			}
		case "image":
			if part := imagePart(b.Source); part != nil {
				parts = append(parts, part)
			} else {
				d["image"]++
			}
		case "tool_result":
			text, images := toolResult(b, d)
			toolImages = append(toolImages, images...)
			out = append(out, map[string]any{
				"role":         "tool",
				"tool_call_id": ids.Map(b.ToolUseID),
				"content":      text,
			})
		default:
			d[b.Type]++
		}
	}
	// A tool message carries text only, so an image a tool returned goes at
	// the head of the user message that follows the results.
	parts = append(toolImages, parts...)
	textOnly := true
	for _, p := range parts {
		part, _ := p.(map[string]any)
		textOnly = textOnly && part["type"] == "text"
	}
	if len(parts) == 0 {
		return out
	}
	if !textOnly {
		return append(out, map[string]any{"role": "user", "content": parts})
	}
	// Plain text goes as one string: not every OpenAI-compatible server
	// reads the list form.
	texts := make([]string, len(parts))
	for i, p := range parts {
		texts[i], _ = p.(map[string]any)["text"].(string)
	}
	return append(out, map[string]any{"role": "user", "content": strings.Join(texts, "\n\n")})
}

// imageAttached is the text of a tool message whose result was only an
// image, which follows in the next user message.
const imageAttached = "[image attached below]"

// toolResult is a tool_result as the text of a tool message, plus the
// images it returned. A failed call is marked in the text, since a tool
// message has no error flag.
func toolResult(b anthropicBlock, d Dropped) (text string, images []any) {
	inner, err := anthropicBlocks(b.Content)
	if err != nil {
		d["tool_result_content"]++
	}
	var texts []string
	for _, c := range inner {
		switch c.Type {
		case "text":
			texts = append(texts, c.Text)
		case "image":
			if part := imagePart(c.Source); part != nil {
				images = append(images, part)
			} else {
				d["tool_result_image"]++
			}
		default:
			d["tool_result_"+c.Type]++
		}
	}
	text = strings.Join(texts, "\n")
	if text == "" && len(images) > 0 {
		text = imageAttached
	}
	if b.IsError {
		text = "Error: " + text
	}
	return text, images
}

// imagePart is an Anthropic image source as an OpenAI image_url part, or
// nil when the source is of a kind OpenAI has no form for.
func imagePart(raw json.RawMessage) any {
	var src anthropicSource
	if !present(raw) || json.Unmarshal(raw, &src) != nil {
		return nil
	}
	var url string
	switch {
	case src.Type == "base64" && src.Data != "":
		url = "data:" + src.MediaType + ";base64," + src.Data
	case src.Type == "url":
		url = src.URL
	}
	if url == "" {
		return nil
	}
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
}

// assistantToOpenAI turns one Anthropic assistant turn into at most one
// OpenAI assistant message. A turn with nothing left after thinking is
// dropped is left out.
func assistantToOpenAI(blocks []anthropicBlock, ids ToolIDStyle, d Dropped) []any {
	var text strings.Builder
	var calls []any
	for _, b := range blocks {
		countCacheControl(b, d)
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			calls = append(calls, map[string]any{
				"id":   ids.Map(b.ID),
				"type": "function",
				"function": map[string]any{
					"name":      b.Name,
					"arguments": compactJSON(b.Input),
				},
			})
		case "thinking", "redacted_thinking":
			d["thinking"]++
		default:
			d[b.Type]++
		}
	}
	if text.Len() == 0 && len(calls) == 0 {
		return nil
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	return []any{msg}
}

// compactJSON is a tool's input as the JSON string OpenAI carries it in.
func compactJSON(raw json.RawMessage) string {
	if !present(raw) {
		return "{}"
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return "{}"
	}
	return buf.String()
}

func toolsToOpenAI(tools []anthropicTool, d Dropped) []any {
	var out []any
	named := map[string]bool{}
	for _, t := range tools {
		// Anything but a plain ("custom") tool runs on Anthropic's servers.
		if t.Type != "" && t.Type != "custom" {
			d["server_tool"]++
			continue
		}
		// A tool can be listed and added again later; the first one stands.
		if named[t.Name] {
			continue
		}
		named[t.Name] = true
		if present(t.CacheControl) {
			d["cache_control"]++
		}
		fn := map[string]any{"name": t.Name, "parameters": emptySchema}
		if present(t.InputSchema) {
			fn["parameters"] = t.InputSchema
		}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out
}

// emptySchema is the schema of a tool that takes no arguments.
var emptySchema = json.RawMessage(`{"type":"object","properties":{}}`)

func toolChoiceToOpenAI(c anthropicToolChoice) any {
	switch c.Type {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		return map[string]any{"type": "function", "function": map[string]any{"name": c.Name}}
	}
	return nil
}
