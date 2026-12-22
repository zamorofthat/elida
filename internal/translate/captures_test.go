package translate

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// TestCapturedTraffic runs real captured traffic through the translator.
// Point ELIDA_TRANSLATE_CAPTURES at a JSONL file with one object per line:
//
//	{"format":"anthropic"|"openai","request":"<body>","response":"<SSE stream>"}
//
// Every request must translate to a well-formed request of the other API,
// and every reply stream must come out as a well-formed stream of the other
// API carrying the same text and tool calls. Captures hold private prompts,
// so none are kept in the repository; the test is skipped without the file.
func TestCapturedTraffic(t *testing.T) {
	path := os.Getenv("ELIDA_TRANSLATE_CAPTURES")
	if path == "" {
		t.Skip("ELIDA_TRANSLATE_CAPTURES is not set")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 64<<20)
	requests, streams, dropped := 0, 0, Dropped{}
	for line := 1; scanner.Scan(); line++ {
		var c struct{ Format, Request, Response string }
		if err := json.Unmarshal(scanner.Bytes(), &c); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		if c.Format != "anthropic" && c.Format != "openai" {
			t.Fatalf("line %d: unsupported capture format", line)
		}
		cutShort := func(s string) bool { return strings.HasSuffix(s, "[truncated]") }
		if c.Request != "" && !cutShort(c.Request) {
			requests++
			checkCapturedRequest(t, line, c.Format, []byte(c.Request), dropped)
		}
		if strings.Contains(c.Response, "data: ") && !cutShort(c.Response) {
			streams++
			checkCapturedStream(t, line, c.Format, []byte(c.Response))
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if requests == 0 || streams == 0 {
		t.Fatalf("incomplete replay: %d requests, %d reply streams", requests, streams)
	}
	t.Logf("%d requests and %d reply streams translated; dropped from requests: %v", requests, streams, dropped)
}

func checkCapturedRequest(t *testing.T, line int, format string, body []byte, dropped Dropped) {
	t.Helper()
	var got *Request
	var err error
	if format == "anthropic" {
		if got, err = AnthropicRequestToOpenAI(body, RequestOptions{Model: "fb"}); err == nil {
			checkOpenAIRequest(t, line, got.Body)
			_, err = OpenAIRequestToAnthropic(got.Body, RequestOptions{Model: "back"})
		}
	} else {
		if got, err = OpenAIRequestToAnthropic(body, RequestOptions{Model: "fb"}); err == nil {
			checkAnthropicRequest(t, line, got.Body)
			_, err = AnthropicRequestToOpenAI(got.Body, RequestOptions{Model: "back"})
		}
	}
	if err != nil {
		t.Errorf("line %d: %s request: %v", line, format, err)
		return
	}
	for kind, n := range got.Dropped {
		dropped[kind] += n
	}
}

// checkOpenAIRequest checks what an OpenAI-format server insists on: known
// roles, and every tool message answering a call the assistant just made.
func checkOpenAIRequest(t *testing.T, line int, body []byte) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role       string
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Errorf("line %d: translated request is not JSON: %v", line, err)
		return
	}
	pending := map[string]bool{}
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "user":
			pending = map[string]bool{}
		case "assistant":
			pending = map[string]bool{}
			for _, call := range m.ToolCalls {
				if call.ID == "" || call.Function.Name == "" || !json.Valid([]byte(call.Function.Arguments)) {
					t.Errorf("line %d: message %d: incomplete tool call %+v", line, i, call)
				}
				pending[call.ID] = true
			}
		case "tool":
			if !pending[m.ToolCallID] {
				t.Errorf("line %d: message %d: tool message %q does not follow its call", line, i, m.ToolCallID)
			}
		default:
			t.Errorf("line %d: message %d: role %q", line, i, m.Role)
		}
	}
}

// checkAnthropicRequest checks what Anthropic insists on: max_tokens, a
// user turn first, alternating turns, no empty content, and every
// tool_result answering a tool_use of the turn before, ahead of any text.
func checkAnthropicRequest(t *testing.T, line int, body []byte) {
	t.Helper()
	var req struct {
		MaxTokens int `json:"max_tokens"`
		Messages  []struct {
			Role    string
			Content []struct {
				Type, Text, ID string
				ToolUseID      string `json:"tool_use_id"`
			}
		}
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Errorf("line %d: translated request is not JSON: %v", line, err)
		return
	}
	if req.MaxTokens <= 0 || len(req.Messages) == 0 || req.Messages[0].Role != "user" {
		t.Errorf("line %d: max_tokens=%d, %d messages, want a limit and a user turn first", line, req.MaxTokens, len(req.Messages))
	}
	calls := map[string]bool{}
	for i, m := range req.Messages {
		if i > 0 && m.Role == req.Messages[i-1].Role {
			t.Errorf("line %d: messages %d and %d are both %s", line, i-1, i, m.Role)
		}
		if len(m.Content) == 0 {
			t.Errorf("line %d: message %d is empty", line, i)
		}
		made, sawText := map[string]bool{}, false
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				sawText = true
				if b.Text == "" {
					t.Errorf("line %d: message %d has an empty text block", line, i)
				}
			case "tool_use":
				made[b.ID] = true
			case "tool_result":
				if !calls[b.ToolUseID] || sawText {
					t.Errorf("line %d: message %d: tool_result %q out of place", line, i, b.ToolUseID)
				}
			}
		}
		calls = made
	}
}

func checkCapturedStream(t *testing.T, line int, format string, stream []byte) {
	t.Helper()
	text, calls := streamedContent(stream)
	// A recording that stops partway (the client went away) must come out
	// unfinished too, never as a clean reply.
	if raw := string(stream); !strings.Contains(raw, "[DONE]") && !strings.Contains(raw, "message_stop") {
		if format == "anthropic" {
			s := NewAnthropicStreamToOpenAI(ResponseOptions{Model: "m"})
			if got := readOpenAIStream(t, append(s.Convert(stream), s.Finish()...)); got.Done || got.Content != text {
				t.Errorf("line %d: a recording cut short was finished or changed: %+v", line, got)
			}
		} else {
			s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "m"})
			if got := readAnthropicStream(t, append(s.Convert(stream), s.Finish()...)); got.Error == "" || got.StopReason != "" {
				t.Errorf("line %d: a recording cut short was finished cleanly: %+v", line, got)
			}
		}
		return
	}
	var gotText string
	var gotCalls []string
	if format == "anthropic" {
		s := NewAnthropicStreamToOpenAI(ResponseOptions{Model: "m", IncludeUsage: true})
		got := readOpenAIStream(t, append(s.Convert(stream), s.Finish()...))
		gotText = got.Content
		for _, c := range got.ToolCalls {
			gotCalls = append(gotCalls, c["name"]+" "+normalJSON(c["arguments"]))
		}
		if !got.Done || got.FinishReason == "" || got.Usage == nil {
			t.Errorf("line %d: translated stream did not finish cleanly: %+v", line, got)
		}
	} else {
		s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "m"})
		got := readAnthropicStream(t, append(s.Convert(stream), s.Finish()...))
		for _, b := range got.Content {
			if b["type"] == "text" {
				gotText += str(b["text"])
			} else {
				input, _ := json.Marshal(b["input"])
				gotCalls = append(gotCalls, str(b["name"])+" "+normalJSON(string(input)))
			}
		}
		if got.StopReason == "" {
			t.Errorf("line %d: translated stream did not finish cleanly: %+v", line, got)
		}
	}
	if gotText != text || !reflect.DeepEqual(gotCalls, calls) {
		t.Errorf("line %d: %s stream: text %q calls %v\nwant text %q calls %v", line, format, gotText, gotCalls, text, calls)
	}
}

// streamedContent reads the text and tool calls out of a stream of either
// API directly, without the translator.
func streamedContent(stream []byte) (text string, calls []string) {
	names, args := map[int]string{}, map[int]string{}
	var order []int
	note := func(index int, name string) {
		if _, ok := names[index]; !ok {
			order = append(order, index)
			names[index] = ""
		}
		if name != "" {
			names[index] = name
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(stream), "\r\n", "\n"), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type         string
			Index        int
			ContentBlock struct{ Type, Name string } `json:"content_block"`
			Delta        struct {
				Text        string
				PartialJSON string `json:"partial_json"`
			}
			Choices []struct {
				Delta struct {
					Content   string
					ToolCalls []struct {
						Index    int
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				note(ev.Index, ev.ContentBlock.Name)
			}
		case "content_block_delta":
			text += ev.Delta.Text
			args[ev.Index] += ev.Delta.PartialJSON
		}
		for _, choice := range ev.Choices {
			text += choice.Delta.Content
			for _, call := range choice.Delta.ToolCalls {
				note(call.Index, call.Function.Name)
				args[call.Index] += call.Function.Arguments
			}
		}
	}
	for _, index := range order {
		calls = append(calls, names[index]+" "+normalJSON(args[index]))
	}
	return text, calls
}

// normalJSON is a JSON object in one canonical spelling; no arguments at
// all are the empty object.
func normalJSON(s string) string {
	var v any = map[string]any{}
	if strings.TrimSpace(s) != "" {
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			return s
		}
	}
	out, _ := json.Marshal(v)
	return string(out)
}
