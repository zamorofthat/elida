package translate

import (
	"bytes"
	"encoding/json"
	"strings"
)

// streamCutShort is the error an Anthropic client is given when the
// backend's stream stops before saying why. Ending the reply cleanly would
// pass off half an answer as a whole one.
const streamCutShort = "the backend's stream ended before the reply was complete"

// OpenAIStreamToAnthropic converts a Chat Completions stream into a
// Messages stream as it arrives. Use one per reply; it is not safe for
// concurrent use.
type OpenAIStreamToAnthropic struct {
	opts ResponseOptions
	sse  sseReader
	out  bytes.Buffer
	d    Dropped

	id       string
	started  bool
	finished bool
	// next is the index of the next content block; open is the block being
	// written, or -1. Anthropic clients read one block at a time.
	next, open  int
	openTool    *streamedCall
	heldText    strings.Builder       // text waiting for the open call to finish
	calls       map[int]*streamedCall // the latest call at each OpenAI index
	order       []*streamedCall       // every call, in order of appearance
	calledTools bool
	finish      string
	usage       *openAIUsage
}

// streamedCall is one tool call being streamed.
type streamedCall struct {
	id, name string
	held     strings.Builder // arguments not yet written to the client
	args     strings.Builder // all its arguments so far
	opened   bool
	closed   bool
	complete bool // another call has taken its index: no more is coming
}

// NewOpenAIStreamToAnthropic returns a converter for one reply.
func NewOpenAIStreamToAnthropic(opts ResponseOptions) *OpenAIStreamToAnthropic {
	return &OpenAIStreamToAnthropic{opts: opts, d: Dropped{}, open: -1, calls: map[int]*streamedCall{}}
}

// Dropped is what the stream carried that an Anthropic client has no use
// for, so far.
func (s *OpenAIStreamToAnthropic) Dropped() Dropped { return s.d }

// Convert takes the next bytes of the backend's stream and returns the
// events they complete, ready to send to the client.
func (s *OpenAIStreamToAnthropic) Convert(p []byte) []byte {
	for _, ev := range s.sse.feed(p) {
		if !s.finished {
			s.event(ev.data)
		}
	}
	return s.take()
}

// Finish ends the stream: call it when the backend's stream has ended. A
// reply that never said why it stopped ends in an error event.
func (s *OpenAIStreamToAnthropic) Finish() []byte {
	for _, ev := range s.sse.flush() {
		if !s.finished {
			s.event(ev.data)
		}
	}
	if !s.finished {
		if s.finish != "" {
			s.end()
		} else {
			s.fail("api_error", streamCutShort)
		}
	}
	return s.take()
}

func (s *OpenAIStreamToAnthropic) take() []byte {
	if s.out.Len() == 0 {
		return nil
	}
	out := bytes.Clone(s.out.Bytes())
	s.out.Reset()
	return out
}

func (s *OpenAIStreamToAnthropic) emit(event string, fields map[string]any) {
	fields["type"] = event
	writeEvent(&s.out, event, marshal(fields))
}

func (s *OpenAIStreamToAnthropic) event(data []byte) {
	if string(bytes.TrimSpace(data)) == "[DONE]" {
		s.end()
		return
	}
	var chunk struct {
		ID      string `json:"id"`
		Choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content          json.RawMessage  `json:"content"`
				ReasoningContent json.RawMessage  `json:"reasoning_content"`
				Reasoning        json.RawMessage  `json:"reasoning"`
				ToolCalls        []openAIToolCall `json:"tool_calls"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *openAIUsage    `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil {
		s.d["unreadable_chunk"]++
		return
	}
	if present(chunk.Error) {
		s.fail("api_error", errorMessage(0, data))
		return
	}
	s.start(chunk.ID)
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		if (present(choice.Delta.ReasoningContent) || present(choice.Delta.Reasoning)) && s.d["reasoning"] == 0 {
			s.d["reasoning"]++
		}
		// Content is a string, or for some servers a list of text parts.
		if text, _ := openAIText(choice.Delta.Content, ""); text != "" {
			s.text(text)
		}
		for i, call := range choice.Delta.ToolCalls {
			index := i
			if call.Index != nil {
				index = *call.Index
			}
			s.toolCall(index, call)
		}
		if choice.FinishReason != "" {
			s.finish = choice.FinishReason
		}
	}
}

// start sends message_start, once.
func (s *OpenAIStreamToAnthropic) start(id string) {
	if s.started {
		return
	}
	s.started = true
	s.id = anthropicMessageID(id)
	s.emit("message_start", map[string]any{"message": map[string]any{
		"id":            s.id,
		"type":          "message",
		"role":          "assistant",
		"model":         s.opts.Model,
		"content":       []any{},
		"stop_reason":   nil,
		"stop_sequence": nil,
		// An OpenAI stream reports usage at its end; message_delta carries it.
		"usage": usageToAnthropic(nil),
	}})
}

func (s *OpenAIStreamToAnthropic) text(text string) {
	// Text in the middle of a call's arguments waits for the call: closing
	// the call here would cut its arguments in half.
	if s.openTool != nil && s.openTool.unfinished() {
		s.heldText.WriteString(text)
		return
	}
	if s.open == -1 || s.openTool != nil {
		// Text after tool calls: the calls come first, as they did.
		s.writeCalls(true)
		s.openBlock(map[string]any{"type": "text", "text": ""})
	}
	s.emit("content_block_delta", map[string]any{"index": s.open, "delta": map[string]any{"type": "text_delta", "text": text}})
}

// toolCall takes one fragment of a tool call.
//
// An Anthropic client reads one content block at a time, so only one call
// is written as it arrives: the earliest unfinished one. Fragments of the
// others are held and written, each call whole, once the calls before them
// are closed. OpenAI-compatible servers nearly always send calls one after
// another, but nothing stops one from interleaving them.
func (s *OpenAIStreamToAnthropic) toolCall(index int, fragment openAIToolCall) {
	call := s.calls[index]
	// The arguments are a string of JSON, sent in pieces. A server that
	// sends them as a JSON object sends the object whole.
	arguments, isString := asString(fragment.Function.Arguments)
	if !isString && present(fragment.Function.Arguments) {
		arguments = string(fragment.Function.Arguments)
	}
	// Some servers give every call index 0. A fragment starts a new call
	// when it carries a new ID or, short of one, a name: of another tool,
	// for a call already closed, or with more arguments for a call whose
	// arguments are already whole. A server that repeats the name with
	// every fragment repeats it over unfinished arguments, or with none.
	name := fragment.Function.Name
	sameID := fragment.ID != "" && call != nil && fragment.ID == call.id
	newID := fragment.ID != "" && call != nil && call.id != "" && fragment.ID != call.id
	named := name != "" && call != nil && call.name != "" && !sameID
	another := named && (name != call.name || call.closed ||
		fragment.ID == "" && arguments != "" && call.args.Len() > 0 && !call.unfinished())
	if call == nil || newID || another {
		if call != nil {
			call.complete = true
		}
		call = &streamedCall{}
		s.calls[index] = call
		s.order = append(s.order, call)
	}
	if fragment.ID != "" && call.id == "" {
		call.id = fragment.ID
	}
	if fragment.Function.Name != "" && call.name == "" {
		call.name = fragment.Function.Name
	}
	if call.closed {
		if arguments != "" {
			s.d["late_tool_arguments"]++
		}
		return
	}
	call.held.WriteString(arguments)
	call.args.WriteString(arguments)
	s.writeCalls(false)
	if s.heldText.Len() > 0 && (s.openTool == nil || !s.openTool.unfinished()) {
		s.writeHeldText()
	}
}

// unfinished reports whether the call has arguments that are not yet a
// whole JSON value.
func (c *streamedCall) unfinished() bool {
	return c.args.Len() > 0 && !json.Valid([]byte(c.args.String()))
}

// writeHeldText writes the text that was waiting for a call to finish.
func (s *OpenAIStreamToAnthropic) writeHeldText() {
	text := s.heldText.String()
	s.heldText.Reset()
	s.writeCalls(true)
	s.openBlock(map[string]any{"type": "text", "text": ""})
	s.emit("content_block_delta", map[string]any{"index": s.open, "delta": map[string]any{"type": "text_delta", "text": text}})
}

// writeCalls writes what can be written of the tool calls, in the order
// they first appeared. With all set, the reply is over or text follows:
// every call is written out and closed.
func (s *OpenAIStreamToAnthropic) writeCalls(all bool) {
	for n, call := range s.order {
		if call.closed {
			continue
		}
		if !call.opened {
			if call.name == "" {
				if !all {
					return // its name may still come; later calls wait behind it
				}
				// A tool_use block cannot be written without a name.
				s.d["unnamed_tool_call"]++
				call.closed = true
				continue
			}
			s.closeBlock()
			id := ToolIDsAnthropic.Map(call.id)
			if call.id == "" {
				id = madeUpToolID(strings.TrimPrefix(s.id, "msg_"), n)
			}
			call.opened = true
			s.calledTools = true
			s.openBlock(map[string]any{"type": "tool_use", "id": id, "name": call.name, "input": map[string]any{}})
			s.openTool = call
		}
		if call.held.Len() > 0 {
			s.emit("content_block_delta", map[string]any{"index": s.open, "delta": map[string]any{"type": "input_json_delta", "partial_json": call.held.String()}})
			call.held.Reset()
		}
		// A call whose arguments are whole is over once another has
		// begun; until then more of it may come, and later calls wait.
		if !all && !call.complete && (n == len(s.order)-1 || call.args.Len() == 0 || call.unfinished()) {
			return
		}
		s.closeBlock()
	}
}

func (s *OpenAIStreamToAnthropic) openBlock(block map[string]any) {
	s.open = s.next
	s.next++
	s.emit("content_block_start", map[string]any{"index": s.open, "content_block": block})
}

func (s *OpenAIStreamToAnthropic) closeBlock() {
	if s.open == -1 {
		return
	}
	s.emit("content_block_stop", map[string]any{"index": s.open})
	if s.openTool != nil {
		s.openTool.closed = true
		s.openTool = nil
	}
	s.open = -1
}

// end closes the reply: the open block, the stop reason and usage, and
// message_stop.
func (s *OpenAIStreamToAnthropic) end() {
	if s.finished {
		return
	}
	s.start("")
	s.writeCalls(true)
	if s.heldText.Len() > 0 {
		s.writeHeldText()
	}
	s.closeBlock()
	s.emit("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stopReason(s.finish, s.calledTools), "stop_sequence": nil},
		"usage": usageToAnthropic(s.usage),
	})
	s.emit("message_stop", map[string]any{})
	s.finished = true
}

// fail ends the stream with an error event.
func (s *OpenAIStreamToAnthropic) fail(kind, message string) {
	s.emit("error", map[string]any{"error": map[string]any{"type": kind, "message": message}})
	s.finished = true
}
