package translate

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const openAITextStream = `data: {"id":"chatcmpl-abc","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"id":"chatcmpl-abc","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}

data: {"id":"chatcmpl-abc","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[{"index":0,"delta":{"content":" there."},"finish_reason":null}]}

data: {"id":"chatcmpl-abc","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"chatcmpl-abc","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60}}}

data: [DONE]

`

// The exact bytes an Anthropic client receives for a plain text reply.
const anthropicTextStreamWant = `event: message_start
data: {"message":{"content":[],"id":"msg_abc","model":"claude-x","role":"assistant","stop_reason":null,"stop_sequence":null,"type":"message","usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":0,"output_tokens":0}},"type":"message_start"}

event: content_block_start
data: {"content_block":{"text":"","type":"text"},"index":0,"type":"content_block_start"}

event: content_block_delta
data: {"delta":{"text":"Hello","type":"text_delta"},"index":0,"type":"content_block_delta"}

event: content_block_delta
data: {"delta":{"text":" there.","type":"text_delta"},"index":0,"type":"content_block_delta"}

event: content_block_stop
data: {"index":0,"type":"content_block_stop"}

event: message_delta
data: {"delta":{"stop_reason":"end_turn","stop_sequence":null},"type":"message_delta","usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":60,"input_tokens":40,"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`

func toAnthropicStream(stream string) []byte {
	s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
	return append(s.Convert([]byte(stream)), s.Finish()...)
}

func TestOpenAITextStreamToAnthropic(t *testing.T) {
	got := toAnthropicStream(openAITextStream)
	if string(got) != anthropicTextStreamWant {
		t.Errorf("got\n%s\nwant\n%s", got, anthropicTextStreamWant)
	}
	readAnthropicStream(t, got)
}

// A tool call arrives as an opening fragment with the id and name, then
// fragments of its arguments; a second call follows the first.
var openAIToolStream = string(sse(
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":"let me look"}}]}`,
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{"content":"Looking."}}]}`,
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":""}}]}}]}`,
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"comm"}}]}}]}`,
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"and\":\"ls\"}"}}]}}]}`,
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"functions.read:1","type":"function","function":{"name":"Read","arguments":"{\"file_path\":\"a.txt\"}"}}]}}]}`,
	`data: {"id":"chatcmpl-t1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	`data: {"id":"chatcmpl-t1","choices":[],"usage":{"prompt_tokens":300,"completion_tokens":25,"total_tokens":325}}`,
	`data: [DONE]`,
))

func TestOpenAIToolCallStreamToAnthropic(t *testing.T) {
	s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
	got := readAnthropicStream(t, append(s.Convert([]byte(openAIToolStream)), s.Finish()...))

	want := []map[string]any{
		{"type": "text", "text": "Looking."},
		{"type": "tool_use", "id": "call_1", "name": "Bash", "input": map[string]any{"command": "ls"}},
		{"type": "tool_use", "id": ToolIDsAnthropic.Map("functions.read:1"), "name": "Read", "input": map[string]any{"file_path": "a.txt"}},
	}
	if !reflect.DeepEqual(got.Content, want) {
		t.Errorf("content = %v\nwant      %v", got.Content, want)
	}
	if got.StopReason != "tool_use" || got.Model != "claude-x" || got.ID != "msg_t1" {
		t.Errorf("stop_reason=%q model=%q id=%q, want tool_use, claude-x, msg_t1", got.StopReason, got.Model, got.ID)
	}
	if got.Usage["input_tokens"] != 300 || got.Usage["output_tokens"] != 25 {
		t.Errorf("usage = %v, want 300 in and 25 out", got.Usage)
	}
	if n := s.Dropped()["reasoning"]; n != 1 {
		t.Errorf("dropped reasoning = %d, want 1", n)
	}
}

// Network reads cut a stream anywhere. Whatever the cuts, the client
// receives the same bytes.
func TestStreamConversionDoesNotDependOnHowTheStreamIsCut(t *testing.T) {
	for name, stream := range map[string]string{"text": openAITextStream, "tools": openAIToolStream, "crlf": strings.ReplaceAll(openAITextStream, "\n", "\r\n")} {
		whole := toAnthropicStream(stream)
		for _, n := range []int{1, 2, 7, 64} {
			s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
			if got := inPieces([]byte(stream), n, s.Convert, s.Finish); !bytes.Equal(got, whole) {
				t.Errorf("%s stream in pieces of %d bytes converts differently:\n%s\nwhole:\n%s", name, n, got, whole)
			}
		}
	}
	whole := toOpenAIStream(anthropicToolStream, true)
	for _, n := range []int{1, 3, 50} {
		s := NewAnthropicStreamToOpenAI(ResponseOptions{Model: "gpt-x", Created: 7, IncludeUsage: true})
		if got := inPieces([]byte(anthropicToolStream), n, s.Convert, s.Finish); !bytes.Equal(got, whole) {
			t.Errorf("Anthropic stream in pieces of %d bytes converts differently", n)
		}
	}
}

func TestOpenAIStreamVariantsToAnthropic(t *testing.T) {
	cases := []struct {
		name     string
		stream   []byte
		content  []map[string]any
		stop     string
		wantErr  string
		wantDrop Dropped
	}{
		{
			name: "a whole tool call in one chunk, finish reason stop, no [DONE] and no usage",
			stream: sse(
				`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}}]},"finish_reason":"stop"}]}`),
			content: []map[string]any{{"type": "tool_use", "id": "call_1", "name": "Bash", "input": map[string]any{"command": "ls"}}},
			stop:    "tool_use",
		},
		{
			name: "text, then a tool call, then text again",
			stream: sse(
				`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"a"}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"Bash","arguments":"{}"}}]}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"b"}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
				`data: [DONE]`),
			content: []map[string]any{
				{"type": "text", "text": "a"},
				{"type": "tool_use", "id": "call_1", "name": "Bash", "input": map[string]any{}},
				{"type": "text", "text": "b"}},
			stop: "max_tokens",
		},
		{
			name: "a tool call with no id, and its name arriving after its first arguments",
			stream: sse(
				`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"Bash","arguments":"1}"}}]}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`),
			content: []map[string]any{{"type": "tool_use", "id": "toolu_c1_0", "name": "Bash", "input": map[string]any{"a": float64(1)}}},
			stop:    "tool_use",
		},
		{
			name: "arguments for a call that was already closed are dropped, not misplaced",
			stream: sse(
				`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"A","arguments":"{}"}}]}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"b"}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"junk"}}]}}]}`,
				`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`),
			content: []map[string]any{
				{"type": "tool_use", "id": "call_1", "name": "A", "input": map[string]any{}},
				{"type": "text", "text": "b"}},
			stop:     "tool_use",
			wantDrop: Dropped{"late_tool_arguments": 1},
		},
		{
			name: "comments, unknown lines and unreadable chunks are skipped",
			stream: []byte(": keep-alive\n\ndata: {not json\n\n" +
				`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"),
			content:  []map[string]any{{"type": "text", "text": "ok"}},
			stop:     "end_turn",
			wantDrop: Dropped{"unreadable_chunk": 1},
		},
		{
			name: "a stream that stops before the reply is complete ends in an error, not a clean stop",
			stream: sse(
				`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Once upon"}}]}`),
			content: []map[string]any{{"type": "text", "text": "Once upon"}},
			wantErr: "api_error: the backend's stream ended before the reply was complete",
		},
		{
			name:    "a stream with nothing in it",
			stream:  nil,
			wantErr: "api_error: the backend's stream ended before the reply was complete",
		},
		{
			name: "an error inside the stream",
			stream: sse(
				`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Once"}}]}`,
				`data: {"error":{"message":"model crashed","type":"server_error"}}`),
			content: []map[string]any{{"type": "text", "text": "Once"}},
			wantErr: "api_error: model crashed",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
			out := append(s.Convert(c.stream), s.Finish()...)
			got := readAnthropicStream(t, out)
			if !reflect.DeepEqual(got.Content, c.content) {
				t.Errorf("content = %v\nwant      %v", got.Content, c.content)
			}
			if got.StopReason != c.stop || got.Error != c.wantErr {
				t.Errorf("stop_reason=%q error=%q, want %q and %q\n%s", got.StopReason, got.Error, c.stop, c.wantErr, out)
			}
			sameDropped(t, s.Dropped(), c.wantDrop)
			if more := append(s.Convert([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")), s.Finish()...); len(more) != 0 {
				t.Errorf("output after the stream ended: %s", more)
			}
		})
	}
}

// A streamed reply and the same reply sent whole translate to the same
// message.
func TestStreamedAndWholeRepliesTranslateTheSame(t *testing.T) {
	whole := `{"id":"chatcmpl-t1","choices":[{"index":0,"message":{"role":"assistant","content":"Looking.","tool_calls":[
		{"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}},
		{"id":"functions.read:1","type":"function","function":{"name":"Read","arguments":"{\"file_path\":\"a.txt\"}"}}]},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":300,"completion_tokens":25,"total_tokens":325}}`
	translated, _, err := OpenAIResponseToAnthropic([]byte(whole), ResponseOptions{Model: "claude-x"})
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		ID         string             `json:"id"`
		Content    []map[string]any   `json:"content"`
		StopReason string             `json:"stop_reason"`
		Usage      map[string]float64 `json:"usage"`
	}
	if err := json.Unmarshal(translated, &want); err != nil {
		t.Fatal(err)
	}
	got := readAnthropicStream(t, toAnthropicStream(openAIToolStream))
	if got.ID != want.ID || got.StopReason != want.StopReason || !reflect.DeepEqual(got.Content, want.Content) || !reflect.DeepEqual(got.Usage, want.Usage) {
		t.Errorf("streamed: %+v\nwhole:    %+v", got, want)
	}
}

var anthropicToolStream = string(sse(
	"event: message_start\n"+`data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-fb","content":[],"stop_reason":null,"usage":{"input_tokens":10,"cache_read_input_tokens":60,"cache_creation_input_tokens":30,"output_tokens":1}}}`,
	"event: ping\n"+`data: {"type":"ping"}`,
	"event: content_block_start\n"+`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
	"event: content_block_stop\n"+`data: {"type":"content_block_stop","index":0}`,
	"event: content_block_start\n"+`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Look"}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ing."}}`,
	"event: content_block_stop\n"+`data: {"type":"content_block_stop","index":1}`,
	"event: content_block_start\n"+`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"shell","input":{}}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":""}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`,
	"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`,
	"event: content_block_stop\n"+`data: {"type":"content_block_stop","index":2}`,
	"event: content_block_start\n"+`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"read","input":{}}}`,
	"event: content_block_stop\n"+`data: {"type":"content_block_stop","index":3}`,
	"event: message_delta\n"+`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":20}}`,
	"event: message_stop\n"+`data: {"type":"message_stop"}`,
))

func toOpenAIStream(stream string, usage bool) []byte {
	s := NewAnthropicStreamToOpenAI(ResponseOptions{Model: "gpt-x", Created: 7, IncludeUsage: usage})
	return append(s.Convert([]byte(stream)), s.Finish()...)
}

func TestAnthropicStreamToOpenAI(t *testing.T) {
	s := NewAnthropicStreamToOpenAI(ResponseOptions{Model: "gpt-x", Created: 7, IncludeUsage: true})
	out := append(s.Convert([]byte(anthropicToolStream)), s.Finish()...)
	got := readOpenAIStream(t, out)

	if got.Content != "Looking." || got.FinishReason != "tool_calls" || !got.Done || got.ID != "chatcmpl-01" || got.Model != "gpt-x" {
		t.Errorf("content=%q finish=%q done=%v id=%q model=%q\n%s", got.Content, got.FinishReason, got.Done, got.ID, got.Model, out)
	}
	wantCalls := []map[string]string{
		{"id": "toolu_1", "name": "shell", "arguments": `{"command":"ls"}`},
		{"id": "toolu_2", "name": "read", "arguments": "{}"},
	}
	if !reflect.DeepEqual(got.ToolCalls, wantCalls) {
		t.Errorf("tool calls = %v\nwant         %v", got.ToolCalls, wantCalls)
	}
	wantUsage := map[string]any{"prompt_tokens": float64(100), "completion_tokens": float64(20), "total_tokens": float64(120),
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(60)}}
	if !reflect.DeepEqual(got.Usage, wantUsage) {
		t.Errorf("usage = %v, want %v", got.Usage, wantUsage)
	}
	if n := s.Dropped()["thinking"]; n != 1 {
		t.Errorf("dropped thinking = %d, want 1", n)
	}
}

// The exact bytes an OpenAI client receives for a plain text reply.
func TestAnthropicTextStreamToOpenAIBytes(t *testing.T) {
	in := sse(
		"event: message_start\n"+`data: {"type":"message_start","message":{"id":"msg_01","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`,
		"event: content_block_start\n"+`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"event: content_block_delta\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi."}}`,
		"event: content_block_stop\n"+`data: {"type":"content_block_stop","index":0}`,
		"event: message_delta\n"+`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		"event: message_stop\n"+`data: {"type":"message_stop"}`)
	want := `data: {"choices":[{"delta":{"content":"","role":"assistant"},"finish_reason":null,"index":0}],"created":7,"id":"chatcmpl-01","model":"gpt-x","object":"chat.completion.chunk"}

data: {"choices":[{"delta":{"content":"Hi."},"finish_reason":null,"index":0}],"created":7,"id":"chatcmpl-01","model":"gpt-x","object":"chat.completion.chunk"}

data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],"created":7,"id":"chatcmpl-01","model":"gpt-x","object":"chat.completion.chunk"}

data: [DONE]

`
	if got := toOpenAIStream(string(in), false); string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestAnthropicStreamEndingsToOpenAI(t *testing.T) {
	start := "event: message_start\n" + `data: {"type":"message_start","message":{"id":"msg_01","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`
	text := "event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Once"}}`

	t.Run("an error event reaches the client as an error", func(t *testing.T) {
		got := readOpenAIStream(t, toOpenAIStream(string(sse(start, text,
			"event: error\n"+`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)), true))
		if got.Content != "Once" || got.Error != "server_error: Overloaded" || got.Done || got.FinishReason != "" {
			t.Errorf("%+v, want the text, the error, and no clean finish", got)
		}
	})
	t.Run("a stream cut short is not finished for the backend", func(t *testing.T) {
		got := readOpenAIStream(t, toOpenAIStream(string(sse(start, text)), true))
		if got.Content != "Once" || got.Done || got.FinishReason != "" {
			t.Errorf("%+v, want the text and no finish", got)
		}
	})
	t.Run("usage is left out unless the client asked for it", func(t *testing.T) {
		got := readOpenAIStream(t, toOpenAIStream(anthropicToolStream, false))
		if got.Usage != nil || !got.Done {
			t.Errorf("usage=%v done=%v, want no usage chunk and [DONE]", got.Usage, got.Done)
		}
	})
}

// A reply survives a trip through the other stream format and back: the
// same text, tool calls, stop reason and token counts.
func TestStreamRoundTrip(t *testing.T) {
	asOpenAI := toOpenAIStream(anthropicToolStream, true)
	back := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-fb"})
	got := readAnthropicStream(t, append(back.Convert(asOpenAI), back.Finish()...))

	wantContent := []map[string]any{
		{"type": "text", "text": "Looking."},
		{"type": "tool_use", "id": "toolu_1", "name": "shell", "input": map[string]any{"command": "ls"}},
		{"type": "tool_use", "id": "toolu_2", "name": "read", "input": map[string]any{}},
	}
	if !reflect.DeepEqual(got.Content, wantContent) {
		t.Errorf("content = %v\nwant      %v", got.Content, wantContent)
	}
	if got.StopReason != "tool_use" || got.ID != "msg_01" {
		t.Errorf("stop_reason=%q id=%q, want tool_use and msg_01", got.StopReason, got.ID)
	}
	// Cache writes come back as plain input: OpenAI usage has no place for them.
	if got.Usage["input_tokens"] != 40 || got.Usage["cache_read_input_tokens"] != 60 || got.Usage["output_tokens"] != 20 {
		t.Errorf("usage = %v, want 40 in, 60 cached, 20 out", got.Usage)
	}
}
