package translate

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

// CatalogCall returns the one complete catalog proposal in a delivered
// response. This deliberately accepts a smaller language than translation:
// no repairs, guessed IDs, legacy function calls or extra choices.
func CatalogCall(raw []byte, anthropic, stream bool) string {
	if !stream {
		if anthropic {
			return messageCall(raw)
		}
		var reply catalogCompletion
		if json.Unmarshal(raw, &reply) != nil || reply.Error != nil || len(reply.Choices) != 1 {
			return ""
		}
		c := reply.Choices[0]
		m := c.Message
		if c.Index != 0 || c.Finish != "tool_calls" || m == nil || c.Delta != nil || m.Role != "assistant" || m.Legacy != nil || len(m.Calls) != 1 {
			return ""
		}
		call := m.Calls[0]
		if call.Type != "function" || call.Function.Name != "catalog_read" || !catalogArgs([]byte(call.Function.Arguments)) {
			return ""
		}
		return call.ID
	}
	var reader sseReader
	events, ok := reader.feedBounded(raw, len(raw))
	if !ok || len(reader.pending) != 0 || reader.hasData || len(events) < 2 {
		return ""
	}
	if anthropic {
		return messageStreamCall(events)
	}
	return completionStreamCall(events)
}

func catalogArgs(b []byte) bool {
	var args struct {
		ID string `json:"id"`
	}
	return json.Unmarshal(b, &args, json.RejectUnknownMembers(true)) == nil && args.ID == "dependency-01"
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

type catalogCompletion struct {
	ID      string         `json:"id"`
	Error   jsontext.Value `json:"error"`
	Choices []struct {
		Index   int             `json:"index"`
		Message *catalogMessage `json:"message"`
		Delta   *catalogMessage `json:"delta"`
		Finish  string          `json:"finish_reason"`
	} `json:"choices"`
}

func completionStreamCall(events []sseEvent) string {
	var id, completionID string
	var args strings.Builder
	finished := false
	for i, ev := range events {
		if ev.name != "" && ev.name != "message" {
			return ""
		}
		if i == len(events)-1 {
			if finished && bytes.Equal(bytes.TrimSpace(ev.data), []byte("[DONE]")) && catalogArgs([]byte(args.String())) {
				return id
			}
			return ""
		}
		var msg catalogCompletion
		if json.Unmarshal(ev.data, &msg) != nil || msg.Error != nil {
			return ""
		}
		if i == 0 {
			completionID = msg.ID
		} else if completionID != msg.ID {
			return ""
		}
		// A usage trailer can follow the finish event.
		if finished && msg.Choices != nil && len(msg.Choices) == 0 {
			continue
		}
		if finished || len(msg.Choices) != 1 {
			return ""
		}
		c := msg.Choices[0]
		d := c.Delta
		if c.Index != 0 || c.Message != nil || d == nil || d.Legacy != nil || d.Role != "" && d.Role != "assistant" || len(d.Calls) > 1 {
			return ""
		}
		if len(d.Calls) == 1 {
			call := d.Calls[0]
			if call.Index == nil || *call.Index != 0 {
				return ""
			}
			if id == "" {
				if call.ID == "" || call.Type != "function" || call.Function.Name != "catalog_read" {
					return ""
				}
				id = call.ID
			} else if call.ID != "" || call.Function.Name != "" || call.Type != "" {
				return ""
			}
			args.WriteString(call.Function.Arguments)
		}
		if c.Finish != "" {
			if c.Finish != "tool_calls" || id == "" {
				return ""
			}
			finished = true
		}
	}
	return ""
}

type catalogBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input jsontext.Value `json:"input"`
}

func messageCall(raw []byte) string {
	var msg struct {
		Type    string         `json:"type"`
		Role    string         `json:"role"`
		Stop    string         `json:"stop_reason"`
		Content []catalogBlock `json:"content"`
		Error   jsontext.Value `json:"error"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Error != nil || msg.Type != "message" || msg.Role != "assistant" || msg.Stop != "tool_use" {
		return ""
	}
	var id string
	for _, b := range msg.Content {
		if b.Type == "text" {
			continue
		}
		if id != "" || b.Type != "tool_use" || b.ID == "" || b.Name != "catalog_read" || !catalogArgs(b.Input) {
			return ""
		}
		id = b.ID
	}
	return id
}

func messageStreamCall(events []sseEvent) string {
	var id, block string
	var args strings.Builder
	index := 0
	finished := false
	for i, ev := range events {
		var e struct {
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
		if json.Unmarshal(ev.data, &e) != nil || e.Error != nil || ev.name != "" && ev.name != e.Type {
			return ""
		}
		if i == 0 {
			if e.Type != "message_start" || e.Message.Role != "assistant" || len(e.Message.Content) != 0 {
				return ""
			}
			continue
		}
		if finished {
			if e.Type == "message_stop" && i == len(events)-1 && catalogArgs([]byte(args.String())) {
				return id
			}
			return ""
		}
		switch e.Type {
		case "ping":
			continue
		case "message_delta":
			if block != "" || id == "" || e.Delta.Stop != "tool_use" {
				return ""
			}
			finished = true
			continue
		}
		if e.Index == nil || *e.Index != index {
			return ""
		}
		switch e.Type {
		case "content_block_start":
			if block != "" {
				return ""
			}
			block = e.Block.Type
			if block == "text" {
				continue
			}
			if block != "tool_use" || e.Block.ID == "" || e.Block.Name != "catalog_read" || id != "" || string(e.Block.Input) != "{}" {
				return ""
			}
			id = e.Block.ID
		case "content_block_delta":
			if block == "text" && e.Delta.Type == "text_delta" {
				continue
			}
			if block != "tool_use" || e.Delta.Type != "input_json_delta" {
				return ""
			}
			args.WriteString(e.Delta.Partial)
		case "content_block_stop":
			if block == "" {
				return ""
			}
			block = ""
			index++
		default:
			return ""
		}
	}
	return ""
}
