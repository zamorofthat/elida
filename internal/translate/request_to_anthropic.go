package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// openAIOptionsKept are the OpenAI request fields that reach an Anthropic
// request in some form, or that only shape the reply (stream_options).
var openAIOptionsKept = map[string]bool{
	"model": true, "messages": true, "max_tokens": true, "max_completion_tokens": true, "stop": true,
	"stream": true, "stream_options": true, "temperature": true, "top_p": true, "tools": true,
	"tool_choice": true, "parallel_tool_calls": true,
}

// openingUserText stands in for the user turn Anthropic requires a
// conversation to start with, when the OpenAI conversation starts with the
// assistant.
const openingUserText = "(conversation continues)"

// turn is one Anthropic message being assembled.
type turn struct {
	role   string
	blocks []map[string]any
}

// OpenAIRequestToAnthropic turns an OpenAI Chat Completions request into an
// Anthropic Messages request for opts.Model.
func OpenAIRequestToAnthropic(body []byte, opts RequestOptions) (*Request, error) {
	var in openAIRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("translate: reading the OpenAI request: %w", err)
	}
	d := Dropped{}
	dropOptions(body, openAIOptionsKept, d)

	var system []string
	var turns []*turn
	// add appends blocks to the conversation. Anthropic wants user and
	// assistant turns to alternate, so consecutive messages of one role
	// become one turn.
	add := func(role string, blocks ...map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(turns); n > 0 && turns[n-1].role == role {
			turns[n-1].blocks = append(turns[n-1].blocks, blocks...)
			return
		}
		turns = append(turns, &turn{role: role, blocks: blocks})
	}
	// unanswered holds the IDs made up for tool calls that came without
	// one, so results that came without one can be matched to them in order.
	var unanswered []string
	for i, m := range in.Messages {
		switch m.Role {
		case "system", "developer":
			text, err := openAIText(m.Content, "\n\n")
			if err != nil {
				return nil, fmt.Errorf("translate: reading message %d: %w", i, err)
			}
			if text != "" {
				system = append(system, text)
			}
		case "assistant":
			// Results answer the calls of the turn before them.
			unanswered = nil
			blocks, err := assistantToAnthropic(m, fmt.Sprintf("request_%d", i), &unanswered, d)
			if err != nil {
				return nil, fmt.Errorf("translate: reading message %d: %w", i, err)
			}
			add("assistant", blocks...)
		case "tool":
			text, err := openAIText(m.Content, "\n")
			if err != nil {
				return nil, fmt.Errorf("translate: reading message %d: %w", i, err)
			}
			if parts, _ := openAIParts(m.Content); len(parts) > 0 {
				for _, part := range parts {
					if part.Type != "text" {
						// A tool_result built here carries text only.
						d["tool_result_image"]++
					}
				}
			}
			id := ToolIDsAnthropic.Map(m.ToolCallID)
			if m.ToolCallID == "" && len(unanswered) > 0 {
				id, unanswered = unanswered[0], unanswered[1:]
			}
			add("user", map[string]any{"type": "tool_result", "tool_use_id": id, "content": text})
		case "user":
			blocks, err := userToAnthropic(m, d)
			if err != nil {
				return nil, fmt.Errorf("translate: reading message %d: %w", i, err)
			}
			add("user", blocks...)
		default:
			d["message:"+m.Role]++
		}
	}
	// Anthropic rejects a conversation whose last assistant turn ends in
	// whitespace.
	if n := len(turns); n > 0 && turns[n-1].role == "assistant" {
		last := turns[n-1]
		if block := last.blocks[len(last.blocks)-1]; block["type"] == "text" {
			text, _ := block["text"].(string)
			block["text"] = strings.TrimRightFunc(text, unicode.IsSpace)
		}
	}
	if len(turns) > 0 && turns[0].role != "user" {
		opening := &turn{role: "user", blocks: []map[string]any{{"type": "text", "text": openingUserText}}}
		turns = append([]*turn{opening}, turns...)
	}
	messages := make([]any, len(turns))
	for i, t := range turns {
		if t.role == "user" {
			// Anthropic wants a turn's tool results before its text.
			sort.SliceStable(t.blocks, func(a, b int) bool {
				return t.blocks[a]["type"] == "tool_result" && t.blocks[b]["type"] != "tool_result"
			})
		}
		messages[i] = map[string]any{"role": t.role, "content": t.blocks}
	}

	out := map[string]any{"model": opts.Model, "messages": messages}
	if len(system) > 0 {
		out["system"] = strings.Join(system, "\n\n")
	}
	maxTokens := opts.DefaultMaxTokens
	if maxTokens == 0 {
		maxTokens = DefaultMaxTokens
	}
	if in.MaxCompletionTokens != nil {
		maxTokens = *in.MaxCompletionTokens
	} else if in.MaxTokens != nil {
		maxTokens = *in.MaxTokens
	}
	out["max_tokens"] = capTokens(maxTokens, opts.MaxTokens)
	if stops := stopSequences(in.Stop); len(stops) > 0 {
		out["stop_sequences"] = stops
	}
	if in.Temperature != nil {
		// OpenAI allows up to 2, Anthropic up to 1.
		out["temperature"] = min(*in.Temperature, 1)
	}
	switch {
	case in.TopP != nil && in.Temperature != nil:
		// Newer Claude models reject a request that sets both.
		d["option:top_p"]++
	case in.TopP != nil:
		out["top_p"] = *in.TopP
	}
	if in.Stream {
		out["stream"] = true
	}
	if tools := toolsToAnthropic(in.Tools, d); len(tools) > 0 {
		out["tools"] = tools
		if choice := toolChoiceToAnthropic(in.ToolChoice, in.ParallelToolCalls); choice != nil {
			out["tool_choice"] = choice
		}
	}
	return &Request{
		Body:         marshal(out),
		Model:        in.Model,
		Stream:       in.Stream,
		IncludeUsage: in.StreamOptions != nil && in.StreamOptions.IncludeUsage,
		Dropped:      d,
	}, nil
}

func userToAnthropic(m openAIMessage, d Dropped) ([]map[string]any, error) {
	parts, err := openAIParts(m.Content)
	if err != nil {
		return nil, err
	}
	var blocks []map[string]any
	for _, p := range parts {
		switch {
		case p.Type == "text":
			// Anthropic rejects a text block with nothing but whitespace.
			if strings.TrimSpace(p.Text) != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
			}
		case p.Type == "image_url" && p.ImageURL != nil:
			blocks = append(blocks, map[string]any{"type": "image", "source": imageSource(p.ImageURL.URL)})
		default:
			d[p.Type]++
		}
	}
	return blocks, nil
}

// imageSource is an OpenAI image URL as an Anthropic image source: inline
// data when it is a base64 data URL, otherwise the URL itself.
func imageSource(url string) map[string]any {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		if mediaType, data, ok := strings.Cut(rest, ";base64,"); ok {
			return map[string]any{"type": "base64", "media_type": mediaType, "data": data}
		}
	}
	return map[string]any{"type": "url", "url": url}
}

// assistantToAnthropic is an OpenAI assistant message as Anthropic content
// blocks. A tool call that came without an ID is given one made from scope,
// which must differ between messages; madeUp, when not nil, collects those
// IDs so the results that answer them can be matched up.
func assistantToAnthropic(m openAIMessage, scope string, madeUp *[]string, d Dropped) ([]map[string]any, error) {
	text, err := openAIText(m.Content, "")
	if err != nil {
		return nil, err
	}
	var blocks []map[string]any
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for n, call := range m.ToolCalls {
		if call.Function.Name == "" {
			// A tool_use block cannot be written without a name.
			d["unnamed_tool_call"]++
			continue
		}
		id := ToolIDsAnthropic.Map(call.ID)
		if call.ID == "" {
			id = madeUpToolID(scope, n)
			if madeUp != nil {
				*madeUp = append(*madeUp, id)
			}
		}
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  call.Function.Name,
			"input": toolInput(call.Function.Arguments),
		})
	}
	return blocks, nil
}

// toolInput is a tool call's arguments as the JSON object Anthropic carries
// them in. OpenAI sends them as a string of JSON; some servers send the
// object itself. Arguments that are not a JSON object are kept as text under
// "_arguments" so nothing the model wrote is lost.
func toolInput(raw json.RawMessage) any {
	text := string(raw)
	if s, ok := asString(raw); ok {
		text = s
	}
	text = strings.TrimSpace(text)
	if text == "" || text == "null" {
		return map[string]any{}
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(text), &object); err != nil || object == nil {
		return map[string]any{"_arguments": text}
	}
	return json.RawMessage(text)
}

// stopSequences reads OpenAI's stop: one string or a list.
func stopSequences(raw json.RawMessage) []string {
	if s, ok := asString(raw); ok {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var list []string
	if !present(raw) || json.Unmarshal(raw, &list) != nil {
		return nil
	}
	return list
}

func toolsToAnthropic(tools []openAITool, d Dropped) []any {
	var out []any
	for _, t := range tools {
		if t.Type != "" && t.Type != "function" {
			d["tool:"+t.Type]++
			continue
		}
		tool := map[string]any{"name": t.Function.Name, "input_schema": objectSchema(t.Function.Parameters)}
		if t.Function.Description != "" {
			tool["description"] = t.Function.Description
		}
		out = append(out, tool)
	}
	return out
}

// objectSchema is a function's parameters as an Anthropic input_schema,
// which must say it is an object. A schema that already does is passed
// through byte for byte.
func objectSchema(raw json.RawMessage) json.RawMessage {
	var probe struct {
		Type json.RawMessage `json:"type"`
	}
	if !present(raw) || json.Unmarshal(raw, &probe) != nil {
		return emptySchema
	}
	if present(probe.Type) {
		return raw
	}
	if len(probe.Type) > 0 {
		// "type": null. Splicing a type in front would leave two.
		var schema map[string]json.RawMessage
		if json.Unmarshal(raw, &schema) != nil {
			return emptySchema
		}
		schema["type"] = json.RawMessage(`"object"`)
		return marshal(schema)
	}
	trimmed := bytes.TrimSpace(raw)
	rest := bytes.TrimSpace(trimmed[1:])
	if len(rest) > 0 && rest[0] == '}' {
		return json.RawMessage(`{"type":"object"}`)
	}
	return append([]byte(`{"type":"object",`), rest...)
}

func toolChoiceToAnthropic(raw json.RawMessage, parallel *bool) map[string]any {
	var choice map[string]any
	if s, ok := asString(raw); ok {
		switch s {
		case "auto":
			choice = map[string]any{"type": "auto"}
		case "required":
			choice = map[string]any{"type": "any"}
		case "none":
			choice = map[string]any{"type": "none"}
		}
	} else if present(raw) {
		var named struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &named) == nil && named.Function.Name != "" {
			choice = map[string]any{"type": "tool", "name": named.Function.Name}
		}
	}
	if parallel != nil && !*parallel {
		if choice == nil {
			choice = map[string]any{"type": "auto"}
		}
		if choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
	}
	return choice
}
