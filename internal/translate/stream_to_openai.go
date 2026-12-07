package translate

import (
	"bytes"
	"encoding/json"
)

// AnthropicStreamToOpenAI converts a Messages stream into a Chat
// Completions stream as it arrives. Use one per reply; it is not safe for
// concurrent use.
type AnthropicStreamToOpenAI struct {
	opts ResponseOptions
	sse  sseReader
	out  bytes.Buffer
	d    Dropped

	id         string
	finished   bool
	sentFinish bool
	usage      anthropicUsage
	tools      map[int]int  // Anthropic block index to OpenAI tool-call index
	argued     map[int]bool // tool calls that have been sent arguments
}

// NewAnthropicStreamToOpenAI returns a converter for one reply.
func NewAnthropicStreamToOpenAI(opts ResponseOptions) *AnthropicStreamToOpenAI {
	return &AnthropicStreamToOpenAI{opts: opts, d: Dropped{}, id: openAICompletionID(""), tools: map[int]int{}, argued: map[int]bool{}}
}

// Dropped is what the stream carried that an OpenAI client has no place
// for, so far.
func (s *AnthropicStreamToOpenAI) Dropped() Dropped { return s.d }

// Convert takes the next bytes of the backend's stream and returns the
// chunks they complete, ready to send to the client.
func (s *AnthropicStreamToOpenAI) Convert(p []byte) []byte {
	for _, ev := range s.sse.feed(p) {
		if !s.finished {
			s.event(ev.data)
		}
	}
	return s.take()
}

// Finish ends the stream: call it when the backend's stream has ended. A
// reply that was cut short is left unfinished, with no finish_reason and no
// [DONE], which is how an OpenAI client recognizes one.
func (s *AnthropicStreamToOpenAI) Finish() []byte {
	for _, ev := range s.sse.flush() {
		if !s.finished {
			s.event(ev.data)
		}
	}
	s.finished = true
	return s.take()
}

func (s *AnthropicStreamToOpenAI) take() []byte {
	if s.out.Len() == 0 {
		return nil
	}
	out := bytes.Clone(s.out.Bytes())
	s.out.Reset()
	return out
}

// chunk sends one chat.completion.chunk. finish is nil while the reply is
// still being written.
func (s *AnthropicStreamToOpenAI) chunk(delta map[string]any, finish any) {
	writeEvent(&s.out, "", marshal(map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.opts.Created,
		"model":   s.opts.Model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}))
}

func (s *AnthropicStreamToOpenAI) event(data []byte) {
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string         `json:"id"`
			Usage anthropicUsage `json:"usage"`
		} `json:"message"`
		ContentBlock anthropicBlock `json:"content_block"`
		Delta        struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anthropicUsage `json:"usage"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		s.d["unreadable_event"]++
		return
	}
	switch ev.Type {
	case "message_start":
		s.id = openAICompletionID(ev.Message.ID)
		s.usage = ev.Message.Usage
		s.chunk(map[string]any{"role": "assistant", "content": ""}, nil)
	case "content_block_start":
		switch ev.ContentBlock.Type {
		case "text":
			if ev.ContentBlock.Text != "" {
				s.chunk(map[string]any{"content": ev.ContentBlock.Text}, nil)
			}
		case "tool_use":
			index := len(s.tools)
			s.tools[ev.Index] = index
			s.chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index":    index,
				"id":       ev.ContentBlock.ID,
				"type":     "function",
				"function": map[string]any{"name": ev.ContentBlock.Name, "arguments": ""},
			}}}, nil)
		case "thinking", "redacted_thinking":
			s.d["thinking"]++
		default:
			s.d[ev.ContentBlock.Type]++
		}
	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				s.chunk(map[string]any{"content": ev.Delta.Text}, nil)
			}
		case "input_json_delta":
			if index, ok := s.tools[ev.Index]; ok && ev.Delta.PartialJSON != "" {
				s.argued[index] = true
				s.chunk(map[string]any{"tool_calls": []any{map[string]any{
					"index":    index,
					"function": map[string]any{"arguments": ev.Delta.PartialJSON},
				}}}, nil)
			}
		}
	case "content_block_stop":
		// A call with no arguments streams none at all; a client that
		// parses the arguments needs the empty object.
		if index, ok := s.tools[ev.Index]; ok && !s.argued[index] {
			s.argued[index] = true
			s.chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index":    index,
				"function": map[string]any{"arguments": "{}"},
			}}}, nil)
		}
	case "message_delta":
		if ev.Usage != nil {
			s.mergeUsage(*ev.Usage)
		}
		if ev.Delta.StopReason != "" && !s.sentFinish {
			s.sentFinish = true
			s.chunk(map[string]any{}, finishReason(ev.Delta.StopReason))
		}
	case "message_stop":
		if !s.sentFinish {
			s.sentFinish = true
			s.chunk(map[string]any{}, "stop")
		}
		if s.opts.IncludeUsage {
			writeEvent(&s.out, "", marshal(map[string]any{
				"id":      s.id,
				"object":  "chat.completion.chunk",
				"created": s.opts.Created,
				"model":   s.opts.Model,
				"choices": []any{},
				"usage":   usageToOpenAI(s.usage),
			}))
		}
		writeEvent(&s.out, "", []byte("[DONE]"))
		s.finished = true
	case "error":
		kind, code := openAIErrorKind(ev.Error.Type, 0)
		if ev.Error.Type == "" {
			kind = "server_error"
		}
		writeEvent(&s.out, "", OpenAIError(kind, code, errorMessage(0, data)))
		s.finished = true
	}
}

// mergeUsage takes the counts message_delta reports. It always carries the
// output tokens so far, and the input counts only on newer API versions.
func (s *AnthropicStreamToOpenAI) mergeUsage(u anthropicUsage) {
	s.usage.OutputTokens = max(s.usage.OutputTokens, u.OutputTokens)
	s.usage.InputTokens = max(s.usage.InputTokens, u.InputTokens)
	s.usage.CacheReadInputTokens = max(s.usage.CacheReadInputTokens, u.CacheReadInputTokens)
	s.usage.CacheCreationInputTokens = max(s.usage.CacheCreationInputTokens, u.CacheCreationInputTokens)
}
