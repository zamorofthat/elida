package translate

import (
	"reflect"
	"strings"
	"testing"
)

// A stream's last event is not always followed by a blank line before the
// connection closes. It still counts.
func TestStreamsEndingWithoutABlankLine(t *testing.T) {
	openAI := `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n" +
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":1}}` + "\n"
	for _, stream := range []string{openAI, strings.TrimSuffix(openAI, "\n")} {
		got := readAnthropicStream(t, toAnthropicStream(stream))
		if got.Error != "" || got.StopReason != "end_turn" || got.Usage["input_tokens"] != 7 {
			t.Errorf("%+v, want a clean end_turn with 7 input tokens", got)
		}
	}
	anthropic := strings.TrimSuffix(anthropicToolStream, "\n\n")
	if got := readOpenAIStream(t, toOpenAIStream(anthropic, true)); !got.Done || got.Usage == nil {
		t.Errorf("done=%v usage=%v, want [DONE] and usage", got.Done, got.Usage)
	}
}

func TestParallelToolCallStreams(t *testing.T) {
	want := []map[string]any{
		{"type": "tool_use", "id": "call_a", "name": "Read", "input": map[string]any{"p": float64(1)}},
		{"type": "tool_use", "id": "call_b", "name": "Grep", "input": map[string]any{"q": float64(2)}},
	}
	cases := map[string][]byte{
		// Some servers send each whole call with index 0 and a new id.
		"every call reuses index 0": sse(
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"Read","arguments":"{\"p\":1}"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_b","function":{"name":"Grep","arguments":"{\"q\":2}"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `data: [DONE]`),
		"both calls open before either has arguments": sse(
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"Read","arguments":""}},{"index":1,"id":"call_b","function":{"name":"Grep","arguments":""}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"p\":"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"q\":"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `data: [DONE]`),
	}
	for name, stream := range cases {
		t.Run(name, func(t *testing.T) {
			s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
			got := readAnthropicStream(t, append(s.Convert(stream), s.Finish()...))
			if !reflect.DeepEqual(got.Content, want) || got.StopReason != "tool_use" {
				t.Errorf("content = %v stop=%q\nwant      %v", got.Content, got.StopReason, want)
			}
			sameDropped(t, s.Dropped(), nil)
		})
	}
}

func TestStreamDetailsFromReview(t *testing.T) {
	t.Run("content sent as a list of parts", func(t *testing.T) {
		got := readAnthropicStream(t, toAnthropicStream(string(sse(
			`data: {"id":"c1","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"hello"}]},"finish_reason":"stop"}]}`, `data: [DONE]`))))
		if len(got.Content) != 1 || got.Content[0]["text"] != "hello" {
			t.Errorf("content = %v, want the text hello", got.Content)
		}
	})
	t.Run("a finish reason of tool_calls with no call to show for it", func(t *testing.T) {
		got := readAnthropicStream(t, toAnthropicStream(string(sse(
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, `data: [DONE]`))))
		if got.StopReason != "end_turn" || len(got.Content) != 0 {
			t.Errorf("stop_reason=%q content=%v, want end_turn and nothing to run", got.StopReason, got.Content)
		}
	})
	t.Run("ids made up for calls that have none differ between replies", func(t *testing.T) {
		stream := string(sse(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"Bash","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, `data: [DONE]`))
		a := readAnthropicStream(t, toAnthropicStream(stream))
		b := readAnthropicStream(t, toAnthropicStream(stream))
		if a.Content[0]["id"] == b.Content[0]["id"] || a.ID == b.ID {
			t.Errorf("two replies share ids: %v %v and %v %v", a.ID, a.Content[0]["id"], b.ID, b.Content[0]["id"])
		}
	})
	t.Run("a tool call with no arguments reaches an OpenAI client as an empty object", func(t *testing.T) {
		got := readOpenAIStream(t, toOpenAIStream(anthropicToolStream, false))
		if got.ToolCalls[1]["arguments"] != "{}" {
			t.Errorf("arguments = %q, want {}", got.ToolCalls[1]["arguments"])
		}
	})
	t.Run("a very long line arriving in small pieces", func(t *testing.T) {
		long := strings.Repeat("x", 200000)
		stream := `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"` + long + `"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		s := NewOpenAIStreamToAnthropic(ResponseOptions{})
		got := readAnthropicStream(t, inPieces([]byte(stream), 16, s.Convert, s.Finish))
		if got.Content[0]["text"] != long {
			t.Error("the long text did not survive")
		}
	})
}

func TestReplyDetailsFromReview(t *testing.T) {
	t.Run("tool calls without ids get different ids", func(t *testing.T) {
		got, _, err := OpenAIResponseToAnthropic([]byte(`{"choices":[{"message":{"tool_calls":[
			{"type":"function","function":{"name":"A","arguments":"{}"}},{"type":"function","function":{"name":"B","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), ResponseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var msg struct {
			ID      string
			Content []struct{ ID string }
		}
		mustUnmarshal(t, got, &msg)
		if msg.Content[0].ID == "" || msg.Content[0].ID == msg.Content[1].ID || !strings.HasPrefix(msg.ID, "msg_") || msg.ID == "msg_" {
			t.Errorf("message %q, call ids %q and %q: want a message id and two different call ids", msg.ID, msg.Content[0].ID, msg.Content[1].ID)
		}
	})
	t.Run("statuses a client retries keep their meaning", func(t *testing.T) {
		for in, want := range map[int]int{408: 408, 409: 409, 422: 400} {
			if got, _ := OpenAIErrorToAnthropic(in, []byte(`{"error":{"message":"x"}}`)); got != want {
				t.Errorf("status %d became %d, want %d", in, got, want)
			}
		}
	})
	t.Run("a reply stopped by the context window is cut off, not finished", func(t *testing.T) {
		got, _, err := AnthropicResponseToOpenAI([]byte(`{"id":"x","content":[{"type":"text","text":"hi"}],"stop_reason":"model_context_window_exceeded"}`), ResponseOptions{})
		if err != nil || !contains(got, `"finish_reason":"length"`) {
			t.Errorf("got %s, %v; want finish_reason length", got, err)
		}
	})
}

func TestRequestDetailsFromReview(t *testing.T) {
	t.Run("whitespace-only text is left out for Anthropic", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"gpt-x","max_tokens":5,"messages":[
			{"role":"user","content":"go"},
			{"role":"assistant","content":"\n\n","tool_calls":[{"id":"call_1","type":"function","function":{"name":"shell","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"done"},
			{"role":"user","content":"  "},
			{"role":"assistant","content":"Let me continue \n"}]}`), toAnthropic)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got.Body, `{"model":"claude-fb","max_tokens":5,"messages":[
			{"role":"user","content":[{"type":"text","text":"go"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"shell","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"done"}]},
			{"role":"assistant","content":[{"type":"text","text":"Let me continue"}]}]}`)
	})
	t.Run("calls and results without ids are paired in order", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"gpt-x","max_tokens":5,"messages":[
			{"role":"user","content":"go"},
			{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"A","arguments":"{}"}},{"type":"function","function":{"name":"B","arguments":"{}"}}]},
			{"role":"tool","content":"a"},{"role":"tool","content":"b"}]}`), toAnthropic)
		if err != nil {
			t.Fatal(err)
		}
		var req struct {
			Messages []struct {
				Content []struct {
					ID        string
					ToolUseID string `json:"tool_use_id"`
				}
			}
		}
		mustUnmarshal(t, got.Body, &req)
		calls, results := req.Messages[1].Content, req.Messages[2].Content
		if calls[0].ID == "" || calls[0].ID == calls[1].ID || results[0].ToolUseID != calls[0].ID || results[1].ToolUseID != calls[1].ID {
			t.Errorf("calls %+v results %+v: want two different ids, each answered in order", calls, results)
		}
	})
	t.Run("temperature and top_p are not both sent to Anthropic", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"gpt-x","max_tokens":5,"temperature":0.2,"top_p":0.9,"messages":[{"role":"user","content":"go"}]}`), toAnthropic)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got.Body, `{"model":"claude-fb","max_tokens":5,"temperature":0.2,"messages":[{"role":"user","content":[{"type":"text","text":"go"}]}]}`)
		sameDropped(t, got.Dropped, Dropped{"option:top_p": 1})
	})
	t.Run("a tool schema without a type gets one", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"gpt-x","max_tokens":5,"messages":[{"role":"user","content":"go"}],
			"tools":[{"type":"function","function":{"name":"a","parameters":{}}},{"type":"function","function":{"name":"b","parameters":{"properties":{"n":{"type":"integer","maximum":12345678901234567890}}}}}]}`), toAnthropic)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got.Body, `{"model":"claude-fb","max_tokens":5,"messages":[{"role":"user","content":[{"type":"text","text":"go"}]}],
			"tools":[{"name":"a","input_schema":{"type":"object"}},{"name":"b","input_schema":{"type":"object","properties":{"n":{"type":"integer","maximum":12345678901234567890}}}}]}`)
		if !contains(got.Body, "12345678901234567890") {
			t.Errorf("a large number in the schema was rewritten: %s", got.Body)
		}
	})
	t.Run("blocks of an unfamiliar shape are dropped, not fatal", func(t *testing.T) {
		got, err := AnthropicRequestToOpenAI([]byte(`{"model":"claude-x","max_tokens":5,"messages":[
			{"role":"user","content":[{"type":"search_result","source":"https://a","title":"t","content":[{"type":"text","text":"x"}]},{"type":"text","text":"go"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Search","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"search_result","source":"https://b","title":"t","content":[]},{"type":"text","text":"found"}]}]}]}`), toOpenAI)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got.Body, `{"model":"fb-model","max_tokens":5,"messages":[
			{"role":"user","content":"go"},
			{"role":"assistant","content":"","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"Search","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"toolu_1","content":"found"}]}`)
		sameDropped(t, got.Dropped, Dropped{"search_result": 1, "tool_result_search_result": 1})
	})
	t.Run("an image a tool returned follows its result", func(t *testing.T) {
		got, err := AnthropicRequestToOpenAI([]byte(`{"model":"claude-x","max_tokens":5,"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},{"type":"text","text":"what is it?"}]}]}`), toOpenAI)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, got.Body, `{"model":"fb-model","max_tokens":5,"messages":[
			{"role":"assistant","content":"","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"Read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"toolu_1","content":"[image attached below]"},
			{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"text","text":"what is it?"}]}]}`)
		sameDropped(t, got.Dropped, nil)
	})
}
