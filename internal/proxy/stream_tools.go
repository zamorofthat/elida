package proxy

import (
	"bytes"
	"encoding/json"
	"strings"

	"elida/internal/translate"
)

// A chat completion may interleave multiple choices and parallel calls.
// Preserve the order of their first appearance for correlation rules.
func streamedToolCalls(body []byte, isSSE bool) []ToolCallInfo {
	if json.Valid(body) {
		return ExtractToolCallsFromResponse(body)
	}
	var result []ToolCallInfo
	if !isSSE && !bytes.Contains(body, []byte("data:")) {
		for line := range bytes.Lines(body) {
			result = append(result, ExtractToolCallsFromResponse(line)...)
		}
		return result
	}
	type key struct{ choice, index int }
	type fragments struct {
		id, kind   string
		name, args strings.Builder
		input      json.RawMessage
	}
	calls := map[key]*fragments{}
	var order []*fragments
	get := func(k key) *fragments {
		if calls[k] == nil {
			calls[k] = &fragments{kind: "function"}
			order = append(order, calls[k])
		}
		return calls[k]
	}
	translate.VisitSSEData(body, func(data []byte) {
		var event struct {
			Type  string
			Index int
			Block struct {
				ID, Name, Type string
				Input          json.RawMessage
			} `json:"content_block"`
			Delta struct {
				Partial string `json:"partial_json"`
			}
			Item struct {
				Type, Name, Arguments string
				CallID                string `json:"call_id"`
			}
			Choices []struct {
				Index int
				Delta struct {
					Calls []struct {
						Index    int
						ID       string
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if json.Unmarshal(data, &event) != nil {
			return
		}
		switch event.Type {
		case "content_block_start":
			if event.Block.Type == "tool_use" {
				c := get(key{-1, event.Index})
				c.id, c.kind, c.input = event.Block.ID, event.Block.Type, event.Block.Input
				c.name.WriteString(event.Block.Name)
			}
		case "content_block_delta":
			if event.Delta.Partial != "" {
				get(key{-1, event.Index}).args.WriteString(event.Delta.Partial)
			}
		case "response.output_item.done":
			if event.Item.Type == "function_call" {
				result = append(result, ToolCallInfo{ID: event.Item.CallID, Type: "function", Name: event.Item.Name, Arguments: event.Item.Arguments})
			}
		default:
			for _, choice := range event.Choices {
				for _, part := range choice.Delta.Calls {
					c := get(key{choice.Index, part.Index})
					if part.ID != "" {
						c.id = part.ID
					}
					c.name.WriteString(part.Function.Name)
					c.args.WriteString(part.Function.Arguments)
				}
			}
		}
	})
	for _, c := range order {
		if c.name.Len() == 0 {
			continue
		}
		args := c.args.String()
		if args == "" {
			args = string(c.input)
		}
		result = append(result, ToolCallInfo{ID: c.id, Type: c.kind, Name: c.name.String(), Arguments: args})
	}
	return result
}
