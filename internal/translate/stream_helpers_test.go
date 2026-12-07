package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

// events splits an SSE stream into its events' (name, data) pairs.
func events(t *testing.T, stream []byte) [][2]string {
	t.Helper()
	var out [][2]string
	for _, raw := range strings.Split(strings.ReplaceAll(string(stream), "\r\n", "\n"), "\n\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var name, data string
		for _, line := range strings.Split(raw, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			default:
				t.Fatalf("unexpected SSE line %q in event %q", line, raw)
			}
		}
		out = append(out, [2]string{name, data})
	}
	if len(stream) > 0 && !strings.HasSuffix(string(stream), "\n\n") {
		t.Fatalf("stream does not end with a blank line: %q", stream[max(0, len(stream)-80):])
	}
	return out
}

// anthropicReply is what a client assembles from an Anthropic stream.
type anthropicReply struct {
	ID         string
	Model      string
	Content    []map[string]any
	StopReason string
	Usage      map[string]float64
	Error      string
}

// readAnthropicStream assembles an Anthropic stream the way a client does,
// and fails the test when the stream breaks the protocol a client relies
// on: message_start first, one block open at a time with consecutive
// indexes, every block closed before message_delta, message_stop last.
func readAnthropicStream(t *testing.T, stream []byte) anthropicReply {
	t.Helper()
	var reply anthropicReply
	reply.Usage = map[string]float64{}
	open, next, state := -1, 0, "start"
	var partial strings.Builder
	for i, ev := range events(t, stream) {
		var data struct {
			Type    string `json:"type"`
			Index   *int   `json:"index"`
			Message struct {
				ID      string             `json:"id"`
				Type    string             `json:"type"`
				Role    string             `json:"role"`
				Model   string             `json:"model"`
				Content []any              `json:"content"`
				Usage   map[string]float64 `json:"usage"`
			} `json:"message"`
			ContentBlock map[string]any `json:"content_block"`
			Delta        struct {
				Type        string  `json:"type"`
				Text        string  `json:"text"`
				PartialJSON string  `json:"partial_json"`
				StopReason  *string `json:"stop_reason"`
			} `json:"delta"`
			Usage map[string]float64 `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(ev[1]), &data); err != nil {
			t.Fatalf("event %d: data is not JSON: %q", i, ev[1])
		}
		if ev[0] != data.Type {
			t.Fatalf("event %d: SSE event name %q does not match its type %q", i, ev[0], data.Type)
		}
		if state == "stopped" {
			t.Fatalf("event %d: %s after the stream ended", i, data.Type)
		}
		if state == "start" && data.Type != "message_start" && data.Type != "error" {
			t.Fatalf("event %d: stream opens with %s, want message_start", i, data.Type)
		}
		switch data.Type {
		case "message_start":
			if state != "start" {
				t.Fatalf("event %d: a second message_start", i)
			}
			m := data.Message
			if m.ID == "" || m.Type != "message" || m.Role != "assistant" || m.Content == nil || m.Usage == nil {
				t.Fatalf("event %d: incomplete message_start: %s", i, ev[1])
			}
			reply.ID, reply.Model = m.ID, m.Model
			for k, v := range m.Usage {
				reply.Usage[k] = v
			}
			state = "blocks"
		case "content_block_start":
			if state != "blocks" || open != -1 || data.Index == nil || *data.Index != next {
				t.Fatalf("event %d: content_block_start out of order (state %s, open %d, want index %d): %s", i, state, open, next, ev[1])
			}
			block := data.ContentBlock
			switch block["type"] {
			case "text":
				if _, ok := block["text"].(string); !ok {
					t.Fatalf("event %d: text block without text: %s", i, ev[1])
				}
			case "tool_use":
				if block["id"] == "" || block["id"] == nil || block["name"] == "" || block["name"] == nil || block["input"] == nil {
					t.Fatalf("event %d: incomplete tool_use block: %s", i, ev[1])
				}
			default:
				t.Fatalf("event %d: unexpected block type: %s", i, ev[1])
			}
			reply.Content = append(reply.Content, block)
			partial.Reset()
			open = next
			next++
		case "content_block_delta":
			if open == -1 || data.Index == nil || *data.Index != open {
				t.Fatalf("event %d: delta for a block that is not open: %s", i, ev[1])
			}
			block := reply.Content[open]
			switch {
			case data.Delta.Type == "text_delta" && block["type"] == "text":
				block["text"] = str(block["text"]) + data.Delta.Text
			case data.Delta.Type == "input_json_delta" && block["type"] == "tool_use":
				partial.WriteString(data.Delta.PartialJSON)
			default:
				t.Fatalf("event %d: %s delta in a %v block", i, data.Delta.Type, block["type"])
			}
		case "content_block_stop":
			if open == -1 || data.Index == nil || *data.Index != open {
				t.Fatalf("event %d: stop for a block that is not open: %s", i, ev[1])
			}
			if block := reply.Content[open]; block["type"] == "tool_use" {
				input := map[string]any{}
				if partial.Len() > 0 {
					if err := json.Unmarshal([]byte(partial.String()), &input); err != nil {
						t.Fatalf("event %d: tool input is not a JSON object: %q", i, partial.String())
					}
				}
				block["input"] = input
			}
			open = -1
		case "message_delta":
			if state != "blocks" || open != -1 || data.Delta.StopReason == nil {
				t.Fatalf("event %d: message_delta out of order or without stop_reason: %s", i, ev[1])
			}
			reply.StopReason = *data.Delta.StopReason
			for k, v := range data.Usage {
				reply.Usage[k] = v
			}
			state = "delta"
		case "message_stop":
			if state != "delta" {
				t.Fatalf("event %d: message_stop before message_delta", i)
			}
			state = "stopped"
		case "error":
			reply.Error = data.Error.Type + ": " + data.Error.Message
			if data.Error.Type == "" || data.Error.Message == "" {
				t.Fatalf("event %d: incomplete error: %s", i, ev[1])
			}
			state = "stopped"
		case "ping":
		default:
			t.Fatalf("event %d: unknown event %s", i, data.Type)
		}
	}
	if state != "stopped" {
		t.Fatalf("stream ended in state %q, want message_stop or error", state)
	}
	return reply
}

// openAIReply is what a client assembles from a Chat Completions stream.
type openAIReply struct {
	ID           string
	Model        string
	Content      string
	ToolCalls    []map[string]string // id, name, arguments
	FinishReason string
	Usage        map[string]any
	Error        string
	Done         bool
}

// readOpenAIStream assembles a Chat Completions stream the way a client
// does, and fails the test when a chunk lacks what a client relies on.
func readOpenAIStream(t *testing.T, stream []byte) openAIReply {
	t.Helper()
	var reply openAIReply
	for i, ev := range events(t, stream) {
		if ev[0] != "" {
			t.Fatalf("event %d: an OpenAI stream has no event names, got %q", i, ev[0])
		}
		if reply.Done {
			t.Fatalf("event %d: data after [DONE]", i)
		}
		if ev[1] == "[DONE]" {
			reply.Done = true
			continue
		}
		var chunk struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Created *int64 `json:"created"`
			Model   string `json:"model"`
			Choices []struct {
				Index *int `json:"index"`
				Delta *struct {
					Role      string  `json:"role"`
					Content   *string `json:"content"`
					ToolCalls []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
			Error *struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(ev[1]), &chunk); err != nil {
			t.Fatalf("event %d: data is not JSON: %q", i, ev[1])
		}
		if chunk.Error != nil {
			reply.Error = chunk.Error.Type + ": " + chunk.Error.Message
			continue
		}
		if chunk.ID == "" || chunk.Object != "chat.completion.chunk" || chunk.Created == nil || chunk.Choices == nil {
			t.Fatalf("event %d: incomplete chunk: %s", i, ev[1])
		}
		if reply.ID != "" && chunk.ID != reply.ID {
			t.Fatalf("event %d: chunk id changed from %q to %q", i, reply.ID, chunk.ID)
		}
		reply.ID, reply.Model = chunk.ID, chunk.Model
		if chunk.Usage != nil {
			reply.Usage = chunk.Usage
		}
		for _, choice := range chunk.Choices {
			if choice.Index == nil || *choice.Index != 0 || choice.Delta == nil {
				t.Fatalf("event %d: incomplete choice: %s", i, ev[1])
			}
			if reply.FinishReason != "" {
				t.Fatalf("event %d: a delta after finish_reason", i)
			}
			if choice.Delta.Content != nil {
				reply.Content += *choice.Delta.Content
			}
			for _, call := range choice.Delta.ToolCalls {
				if call.Index == nil || *call.Index > len(reply.ToolCalls) {
					t.Fatalf("event %d: tool call index out of order: %s", i, ev[1])
				}
				if *call.Index == len(reply.ToolCalls) {
					if call.ID == "" || call.Type != "function" || call.Function.Name == "" {
						t.Fatalf("event %d: a tool call opens without id, type or name: %s", i, ev[1])
					}
					reply.ToolCalls = append(reply.ToolCalls, map[string]string{"id": call.ID, "name": call.Function.Name})
				}
				reply.ToolCalls[*call.Index]["arguments"] += call.Function.Arguments
			}
			if choice.FinishReason != nil {
				reply.FinishReason = *choice.FinishReason
			}
		}
	}
	return reply
}

// inPieces feeds stream to convert n bytes at a time and joins the results.
func inPieces(stream []byte, n int, convert func([]byte) []byte, finish func() []byte) []byte {
	var out []byte
	for len(stream) > 0 {
		k := min(n, len(stream))
		out = append(out, convert(stream[:k])...)
		stream = stream[k:]
	}
	return append(out, finish()...)
}

func sse(lines ...string) []byte {
	return []byte(strings.Join(lines, "\n\n") + "\n\n")
}
