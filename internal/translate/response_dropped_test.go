package translate

import (
	"reflect"
	"testing"
)

// A whole reply is held to the same rule as a stream: what the client's API
// cannot carry is counted, never left out silently.
func TestWholeRepliesCountWhatTheyLeaveOut(t *testing.T) {
	t.Run("OpenAI reply with reasoning and an unnamed tool call", func(t *testing.T) {
		_, dropped, err := OpenAIResponseToAnthropic([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok","reasoning":"thought about it",
			"tool_calls":[{"id":"c1","function":{"name":"","arguments":"{}"}}]},"finish_reason":"stop"}]}`), ResponseOptions{Model: "claude-x"})
		if err != nil {
			t.Fatal(err)
		}
		if want := (Dropped{"reasoning": 1, "unnamed_tool_call": 1}); !reflect.DeepEqual(dropped, want) {
			t.Errorf("dropped = %v, want %v", dropped, want)
		}
	})
	t.Run("OpenAI reply with reasoning_content", func(t *testing.T) {
		_, dropped, err := OpenAIResponseToAnthropic([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok","reasoning_content":"hmm"},"finish_reason":"stop"}]}`), ResponseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if want := (Dropped{"reasoning": 1}); !reflect.DeepEqual(dropped, want) {
			t.Errorf("dropped = %v, want %v", dropped, want)
		}
	})
	t.Run("plain OpenAI reply leaves nothing out", func(t *testing.T) {
		_, dropped, err := OpenAIResponseToAnthropic([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok","reasoning":null},"finish_reason":"stop"}]}`), ResponseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(dropped) != 0 {
			t.Errorf("dropped = %v, want nothing", dropped)
		}
	})
	t.Run("Anthropic reply with thinking and a server tool", func(t *testing.T) {
		_, dropped, err := AnthropicResponseToOpenAI([]byte(`{"id":"x","type":"message","content":[
			{"type":"thinking","thinking":"hmm","signature":"s"},{"type":"redacted_thinking","data":"d"},
			{"type":"server_tool_use","id":"s1","name":"web_search","input":{}},{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`), ResponseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if want := (Dropped{"thinking": 2, "server_tool_use": 1}); !reflect.DeepEqual(dropped, want) {
			t.Errorf("dropped = %v, want %v", dropped, want)
		}
	})
}
