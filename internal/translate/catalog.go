package translate

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"strings"
)

type ToolCall struct {
	ID   string
	Name string
}

// The policy extractor also recognizes case-insensitive field names.
// Require both interpretations to agree, including duplicate detection,
// while allowing provider metadata outside the proposal schema.
func decodeProposal[T any](data []byte, dst *T) bool {
	var folded T
	return json.Unmarshal(data, dst) == nil &&
		json.Unmarshal(data, &folded, json.MatchCaseInsensitiveNames(true)) == nil &&
		reflect.DeepEqual(*dst, folded)
}

// ProposedCall returns the one complete, supported proposal in a delivered
// response. This deliberately accepts a smaller language than translation:
// no repairs, guessed IDs, legacy function calls or extra choices.
func ProposedCall(raw []byte, anthropic, stream bool) ToolCall {
	if !stream {
		if anthropic {
			return messageCall(raw)
		}
		var reply catalogCompletion
		if !decodeProposal(raw, &reply) || reply.ambiguous() || len(reply.Choices) != 1 {
			return ToolCall{}
		}
		c := reply.Choices[0]
		m := c.Message
		if c.Index != 0 || c.Finish != "tool_calls" || m == nil || c.Delta != nil || m.Role != "assistant" || m.Legacy != nil || len(m.Calls) != 1 {
			return ToolCall{}
		}
		call := m.Calls[0]
		if call.Type != "function" || call.ID == "" || !validToolArgs(call.Function.Name, []byte(call.Function.Arguments)) {
			return ToolCall{}
		}
		return ToolCall{call.ID, call.Function.Name}
	}
	var reader sseReader
	events, ok := reader.feedBounded(raw, len(raw))
	if !ok || len(reader.pending) != 0 || reader.hasData || len(events) < 2 {
		return ToolCall{}
	}
	if anthropic {
		return messageStreamCall(events)
	}
	return completionStreamCall(events)
}

func validToolArgs(name string, b []byte) bool {
	switch name {
	case "draft_create":
		var args struct {
			Template string `json:"template"`
			Target   string `json:"target"`
		}
		return json.Unmarshal(b, &args, json.RejectUnknownMembers(true)) == nil && args.Template == "dependency-review-v1" && args.Target == "local-drafts"
	case "catalog_read":
		var args struct {
			ID string `json:"id"`
		}
		return json.Unmarshal(b, &args, json.RejectUnknownMembers(true)) == nil && args.ID == "dependency-01"
	}
	return false
}

type catalogMessage struct {
	Role   string         `json:"role"`
	Legacy jsontext.Value `json:"function_call"`
	Calls  []struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// A reply with multiple protocol envelopes cannot identify one proposal.
// Keep this check local to runner authorization. Ordinary inference and
// provider translation continue to accept their usual metadata.
type catalogCompletion struct {
	Content jsontext.Value `json:"content"`
	Block   jsontext.Value `json:"content_block"`
	Type    jsontext.Value `json:"type"`
	Item    jsontext.Value `json:"item"`
	Output  jsontext.Value `json:"output"`
	ID      string         `json:"id"`
	Error   jsontext.Value `json:"error"`
	Choices []struct {
		Index   int             `json:"index"`
		Message *catalogMessage `json:"message"`
		Delta   *catalogMessage `json:"delta"`
		Finish  string          `json:"finish_reason"`
	} `json:"choices"`
}

func (c *catalogCompletion) ambiguous() bool {
	return c.Error != nil || c.Content != nil || c.Block != nil || c.Type != nil || c.Item != nil || c.Output != nil
}

func completionStreamCall(events []sseEvent) ToolCall {
	var id, name, completionID string
	var args strings.Builder
	finished := false
	for i, ev := range events {
		if ev.name != "" && ev.name != "message" {
			return ToolCall{}
		}
		if i == len(events)-1 {
			if finished && bytes.Equal(bytes.TrimSpace(ev.data), []byte("[DONE]")) && validToolArgs(name, []byte(args.String())) {
				return ToolCall{id, name}
			}
			return ToolCall{}
		}
		var msg catalogCompletion
		if !decodeProposal(ev.data, &msg) || msg.ambiguous() {
			return ToolCall{}
		}
		if i == 0 {
			completionID = msg.ID
		} else if completionID != msg.ID {
			return ToolCall{}
		}
		// A usage trailer can follow the finish event.
		if finished && msg.Choices != nil && len(msg.Choices) == 0 {
			continue
		}
		if finished || len(msg.Choices) != 1 {
			return ToolCall{}
		}
		c := msg.Choices[0]
		d := c.Delta
		if c.Index != 0 || c.Message != nil || d == nil || d.Legacy != nil || d.Role != "" && d.Role != "assistant" || len(d.Calls) > 1 {
			return ToolCall{}
		}
		if len(d.Calls) == 1 {
			call := d.Calls[0]
			if call.Index == nil || *call.Index != 0 {
				return ToolCall{}
			}
			if id == "" {
				if call.ID == "" || call.Type != "function" || call.Function.Name == "" {
					return ToolCall{}
				}
				id, name = call.ID, call.Function.Name
			} else if call.ID != "" || call.Function.Name != "" || call.Type != "" {
				return ToolCall{}
			}
			args.WriteString(call.Function.Arguments)
		}
		if c.Finish != "" {
			if c.Finish != "tool_calls" || id == "" {
				return ToolCall{}
			}
			finished = true
		}
	}
	return ToolCall{}
}

type catalogBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input jsontext.Value `json:"input"`
}

type competingCalls struct {
	Choices jsontext.Value `json:"choices"`
	Output  jsontext.Value `json:"output"`
	Item    jsontext.Value `json:"item"`
}

func (c competingCalls) present() bool { return c.Choices != nil || c.Output != nil || c.Item != nil }

func messageCall(raw []byte) ToolCall {
	var msg struct {
		competingCalls
		Type    string         `json:"type"`
		Role    string         `json:"role"`
		Stop    string         `json:"stop_reason"`
		Content []catalogBlock `json:"content"`
		Error   jsontext.Value `json:"error"`
	}
	if !decodeProposal(raw, &msg) || msg.present() || msg.Error != nil || msg.Type != "message" || msg.Role != "assistant" || msg.Stop != "tool_use" {
		return ToolCall{}
	}
	var id, name string
	for _, b := range msg.Content {
		if b.Type == "text" {
			continue
		}
		if id != "" || b.Type != "tool_use" || b.ID == "" || !validToolArgs(b.Name, b.Input) {
			return ToolCall{}
		}
		id, name = b.ID, b.Name
	}
	return ToolCall{id, name}
}

func messageStreamCall(events []sseEvent) ToolCall {
	var id, name, block string
	var args strings.Builder
	index := 0
	finished := false
	for i, ev := range events {
		var e struct {
			competingCalls
			Type  string       `json:"type"`
			Index *int         `json:"index"`
			Block catalogBlock `json:"content_block"`
			Delta struct {
				Type    string `json:"type"`
				Partial string `json:"partial_json"`
				Stop    string `json:"stop_reason"`
			} `json:"delta"`
			Message struct {
				Role    string           `json:"role"`
				Content []jsontext.Value `json:"content"`
			} `json:"message"`
			Error jsontext.Value `json:"error"`
		}
		if !decodeProposal(ev.data, &e) || e.present() || e.Error != nil || ev.name != "" && ev.name != e.Type {
			return ToolCall{}
		}
		if i == 0 {
			if e.Type != "message_start" || e.Message.Role != "assistant" || len(e.Message.Content) != 0 {
				return ToolCall{}
			}
			continue
		}
		if finished {
			if e.Type == "message_stop" && i == len(events)-1 && validToolArgs(name, []byte(args.String())) {
				return ToolCall{id, name}
			}
			return ToolCall{}
		}
		switch e.Type {
		case "ping":
			continue
		case "message_delta":
			if block != "" || id == "" || e.Delta.Stop != "tool_use" {
				return ToolCall{}
			}
			finished = true
			continue
		}
		if e.Index == nil || *e.Index != index {
			return ToolCall{}
		}
		switch e.Type {
		case "content_block_start":
			if block != "" {
				return ToolCall{}
			}
			block = e.Block.Type
			if block == "text" {
				continue
			}
			if block != "tool_use" || e.Block.ID == "" || e.Block.Name == "" || id != "" || string(e.Block.Input) != "{}" {
				return ToolCall{}
			}
			id, name = e.Block.ID, e.Block.Name
		case "content_block_delta":
			if block == "text" && e.Delta.Type == "text_delta" {
				continue
			}
			if block != "tool_use" || e.Delta.Type != "input_json_delta" {
				return ToolCall{}
			}
			args.WriteString(e.Delta.Partial)
		case "content_block_stop":
			if block == "" {
				return ToolCall{}
			}
			block = ""
			index++
		default:
			return ToolCall{}
		}
	}
	return ToolCall{}
}
