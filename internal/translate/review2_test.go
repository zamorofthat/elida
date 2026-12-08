package translate

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func toolChunk(index int, id, name, args string) string {
	call := map[string]any{"index": index, "function": map[string]any{}}
	fn, _ := call["function"].(map[string]any)
	if id != "" {
		call["id"] = id
	}
	if name != "" {
		fn["name"] = name
	}
	fn["arguments"] = args
	return "data: " + string(marshal(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{call}}}}}))
}

func textChunk(text string) string {
	return "data: " + string(marshal(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}}}}))
}

const finishToolCalls = `data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`

func TestToolCallStreamsWithoutIDs(t *testing.T) {
	cases := map[string]struct {
		lines []string
		kinds []string // "name input" per tool_use, "text" per text block
	}{
		"two whole calls at the same index": {
			[]string{toolChunk(0, "", "f", `{"a":1}`), toolChunk(0, "", "g", `{"b":2}`)},
			[]string{`f map[a:1]`, `g map[b:2]`}},
		"the same tool called twice at the same index": {
			[]string{toolChunk(0, "", "f", `{"a":1}`), toolChunk(0, "", "f", `{"a":2}`)},
			[]string{`f map[a:1]`, `f map[a:2]`}},
		"a server that repeats the name with every fragment": {
			[]string{toolChunk(0, "", "f", `{"a":`), toolChunk(0, "", "f", `1}`)},
			[]string{`f map[a:1]`}},
		"a name repeated on a last, empty fragment": {
			[]string{toolChunk(0, "", "f", `{"a":`), toolChunk(0, "", "f", `1}`), toolChunk(0, "", "f", ``)},
			[]string{`f map[a:1]`}},
		"a name repeated without the id, on an empty fragment": {
			[]string{toolChunk(0, "call_1", "f", `{"a":1}`), toolChunk(0, "", "f", ``)},
			[]string{`f map[a:1]`}},
		"another tool at the index of a call that had no arguments": {
			[]string{toolChunk(0, "", "f", ``), toolChunk(0, "", "g", `{"b":2}`)},
			[]string{`f map[]`, `g map[b:2]`}},
		"a call reusing an index after text closed the one before": {
			[]string{textChunk("one"), toolChunk(0, "", "f", `{}`), textChunk("two"), toolChunk(0, "", "g", `{"q":1}`)},
			[]string{"text one", `f map[]`, "text two", `g map[q:1]`}},
		"text arriving in the middle of a call's arguments": {
			[]string{toolChunk(0, "a", "f", `{"a":`), textChunk("hi"), toolChunk(0, "", "", `1}`)},
			[]string{`f map[a:1]`, "text hi"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
			got := readAnthropicStream(t, append(s.Convert(sse(append(c.lines, finishToolCalls, `data: [DONE]`)...)), s.Finish()...))
			var kinds []string
			for _, b := range got.Content {
				if b["type"] == "text" {
					kinds = append(kinds, "text "+str(b["text"]))
				} else {
					kinds = append(kinds, str(b["name"])+" "+fmt.Sprint(b["input"]))
				}
			}
			if !reflect.DeepEqual(kinds, c.kinds) {
				t.Errorf("blocks = %q, want %q", kinds, c.kinds)
			}
			sameDropped(t, s.Dropped(), nil)
		})
	}
}

// A second call that follows a finished one is streamed as it arrives, not
// held until the reply ends.
func TestSequentialToolCallsAreStreamedAsTheyArrive(t *testing.T) {
	s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
	s.Convert(sse(toolChunk(0, "call_a", "Read", `{"p":1}`)))
	out := string(s.Convert(sse(toolChunk(1, "call_b", "Grep", `{"q":`))))
	if !strings.Contains(out, `"name":"Grep"`) || !strings.Contains(out, `{\"q\":`) {
		t.Errorf("the second call was held back; output so far: %s", out)
	}
}

func TestRequestAndReplyDetailsFromSecondReview(t *testing.T) {
	t.Run("a result without an id answers the latest call, not an old unanswered one", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"m","messages":[
			{"role":"user","content":"go"},
			{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"f","arguments":"{}"}}]},
			{"role":"user","content":"skip"},
			{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"h","arguments":"{}"}}]},
			{"role":"tool","content":"r3"}]}`), RequestOptions{Model: "claude-x"})
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Messages []struct {
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		mustUnmarshal(t, got.Body, &out)
		call, result := out.Messages[3].Content[0], out.Messages[4].Content[0]
		if call["name"] != "h" || result["type"] != "tool_result" || result["tool_use_id"] != call["id"] {
			t.Errorf("result answers %v, want the id of %v", result["tool_use_id"], call)
		}
	})
	t.Run("a tool schema whose type is null gets one type", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],
			"tools":[{"type":"function","function":{"name":"f","parameters":{"type":null,"properties":{}}}}]}`), RequestOptions{Model: "claude-x"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got.Body), `"input_schema":{"properties":{},"type":"object"}`) {
			t.Errorf("schema does not have the one type: %s", got.Body)
		}
	})
	t.Run("a final assistant text ending in a no-break space is trimmed", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte("{\"model\":\"m\",\"messages\":[{\"role\":\"user\",\"content\":\"x\"},{\"role\":\"assistant\",\"content\":\"so \"}]}"), RequestOptions{Model: "claude-x"})
		if err != nil || !strings.Contains(string(got.Body), `"text":"so"`) {
			t.Errorf("err=%v body=%s", err, got.Body)
		}
	})
	t.Run("an image in a tool message is counted as left out", func(t *testing.T) {
		got, err := OpenAIRequestToAnthropic([]byte(`{"model":"m","messages":[{"role":"user","content":"x"},
			{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"shot"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`), RequestOptions{Model: "claude-x"})
		if err != nil {
			t.Fatal(err)
		}
		sameDropped(t, got.Dropped, Dropped{"tool_result_image": 1})
	})
	t.Run("a reply's tool call with no name is left out", func(t *testing.T) {
		got, _, err := OpenAIResponseToAnthropic([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"hi","tool_calls":[{"id":"c1","function":{"name":"","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), ResponseOptions{Model: "claude-x"})
		if err != nil || strings.Contains(string(got), "tool_use") || !strings.Contains(string(got), `"stop_reason":"end_turn"`) {
			t.Errorf("err=%v body=%s", err, got)
		}
	})
}
