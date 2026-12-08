package translate

import (
	"strings"
	"testing"
)

func TestOpenAIResponseToAnthropic(t *testing.T) {
	opts := ResponseOptions{Model: "claude-x"}
	cases := []struct{ name, in, want string }{
		{
			name: "text reply",
			in: `{"id":"chatcmpl-abc","object":"chat.completion","model":"fb-model","choices":[{"index":0,"message":{"role":"assistant","content":"Hello."},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`,
			want: `{"id":"msg_abc","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"Hello."}],
				"stop_reason":"end_turn","stop_sequence":null,
				"usage":{"input_tokens":12,"output_tokens":3,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`,
		},
		{
			name: "tool calls, with cached prompt tokens",
			in: `{"id":"chatcmpl-abc","model":"fb-model","choices":[{"index":0,"message":{"role":"assistant","content":"Looking.","reasoning_content":"hmm","tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}},
					{"id":"functions.read:1","type":"function","function":{"name":"Read","arguments":""}}]},"finish_reason":"tool_calls"}],
				"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60}}}`,
			want: `{"id":"msg_abc","type":"message","role":"assistant","model":"claude-x","content":[
					{"type":"text","text":"Looking."},
					{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"ls"}},
					{"type":"tool_use","id":"` + ToolIDsAnthropic.Map("functions.read:1") + `","name":"Read","input":{}}],
				"stop_reason":"tool_use","stop_sequence":null,
				"usage":{"input_tokens":40,"output_tokens":20,"cache_read_input_tokens":60,"cache_creation_input_tokens":0}}`,
		},
		{
			name: "a reply cut off by the token limit, with no usage reported",
			in:   `{"id":"x1","choices":[{"message":{"role":"assistant","content":"Once upon"},"finish_reason":"length"}]}`,
			want: `{"id":"msg_x1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"Once upon"}],
				"stop_reason":"max_tokens","stop_sequence":null,
				"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`,
		},
		{
			name: "tool calls from a server that still says stop",
			in:   `{"id":"x1","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"Bash","arguments":{"command":"ls"}}}]},"finish_reason":"stop"}]}`,
			want: `{"id":"msg_x1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"ls"}}],
				"stop_reason":"tool_use","stop_sequence":null,
				"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _, err := OpenAIResponseToAnthropic([]byte(c.in), opts)
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got, c.want)
		})
	}
}

func TestAnthropicResponseToOpenAI(t *testing.T) {
	opts := ResponseOptions{Model: "gpt-x", Created: 1700000000}
	cases := []struct{ name, in, want string }{
		{
			name: "text reply",
			in: `{"id":"msg_abc","type":"message","role":"assistant","model":"claude-fb","content":[{"type":"thinking","thinking":"hmm","signature":"s"},{"type":"text","text":"Hello"},{"type":"text","text":" there."}],
				"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":3}}`,
			want: `{"id":"chatcmpl-abc","object":"chat.completion","created":1700000000,"model":"gpt-x",
				"choices":[{"index":0,"message":{"role":"assistant","content":"Hello there."},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`,
		},
		{
			name: "tool calls, with cache reads and writes counted as prompt tokens",
			in: `{"id":"msg_abc","type":"message","role":"assistant","model":"claude-fb","content":[{"type":"tool_use","id":"toolu_1","name":"shell","input":{"command":"ls"}},{"type":"tool_use","id":"toolu_2","name":"read","input":{}}],
				"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":60,"cache_creation_input_tokens":30}}`,
			want: `{"id":"chatcmpl-abc","object":"chat.completion","created":1700000000,"model":"gpt-x",
				"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[
					{"id":"toolu_1","type":"function","function":{"name":"shell","arguments":"{\"command\":\"ls\"}"}},
					{"id":"toolu_2","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],
				"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60}}}`,
		},
		{
			name: "a reply cut off by the token limit",
			in:   `{"id":"msg_abc","content":[{"type":"text","text":"Once upon"}],"stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":2}}`,
			want: `{"id":"chatcmpl-abc","object":"chat.completion","created":1700000000,"model":"gpt-x",
				"choices":[{"index":0,"message":{"role":"assistant","content":"Once upon"},"finish_reason":"length"}],
				"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _, err := AnthropicResponseToOpenAI([]byte(c.in), opts)
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got, c.want)
		})
	}
}

func TestStopReasons(t *testing.T) {
	for openai, anthropic := range map[string]string{"stop": "end_turn", "tool_calls": "end_turn", "length": "max_tokens", "content_filter": "refusal", "": "end_turn"} {
		got, _, err := OpenAIResponseToAnthropic([]byte(`{"id":"x","choices":[{"message":{"content":"hi"},"finish_reason":"`+openai+`"}]}`), ResponseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if want := `"stop_reason":"` + anthropic + `"`; !contains(got, want) {
			t.Errorf("finish_reason %q: got %s, want %s", openai, got, want)
		}
	}
	for anthropic, openai := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "tool_use": "tool_calls", "max_tokens": "length", "refusal": "content_filter", "pause_turn": "stop"} {
		got, _, err := AnthropicResponseToOpenAI([]byte(`{"id":"x","content":[{"type":"text","text":"hi"}],"stop_reason":"`+anthropic+`"}`), ResponseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if want := `"finish_reason":"` + openai + `"`; !contains(got, want) {
			t.Errorf("stop_reason %q: got %s, want %s", anthropic, got, want)
		}
	}
}

func contains(b []byte, s string) bool { return strings.Contains(string(b), s) }

func TestResponseTranslationRejectsWhatItCannotRead(t *testing.T) {
	for _, body := range []string{``, `not json`, `{"choices":[]}`, `{"error":{"message":"x"}}`} {
		if _, _, err := OpenAIResponseToAnthropic([]byte(body), ResponseOptions{}); err == nil {
			t.Errorf("OpenAIResponseToAnthropic(%q) gave no error", body)
		}
	}
	for _, body := range []string{``, `not json`, `{"type":"error","error":{"type":"api_error","message":"x"}}`} {
		if _, _, err := AnthropicResponseToOpenAI([]byte(body), ResponseOptions{}); err == nil {
			t.Errorf("AnthropicResponseToOpenAI(%q) gave no error", body)
		}
	}
}

func TestOpenAIErrorToAnthropic(t *testing.T) {
	cases := []struct {
		status     int
		in         string
		wantStatus int
		want       string
	}{
		{400, `{"error":{"message":"context length exceeded","type":"invalid_request_error","code":"context_length_exceeded"}}`, 400,
			`{"type":"error","error":{"type":"invalid_request_error","message":"context length exceeded"}}`},
		{401, `{"error":{"message":"bad key"}}`, 401, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`},
		{403, `{"error":{"message":"no"}}`, 403, `{"type":"error","error":{"type":"permission_error","message":"no"}}`},
		{404, `{"error":{"message":"no such model"}}`, 404, `{"type":"error","error":{"type":"not_found_error","message":"no such model"}}`},
		{413, `{"error":{"message":"too big"}}`, 413, `{"type":"error","error":{"type":"request_too_large","message":"too big"}}`},
		{422, `{"error":{"message":"bad field"}}`, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"bad field"}}`},
		{429, `{"error":{"message":"slow down"}}`, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`},
		{500, `{"error":{"message":"boom"}}`, 500, `{"type":"error","error":{"type":"api_error","message":"boom"}}`},
		{503, `{"error":{"message":"busy"}}`, 529, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`},
		{502, `<html>Bad Gateway</html>`, 502, `{"type":"error","error":{"type":"api_error","message":"<html>Bad Gateway</html>"}}`},
		{500, ``, 500, `{"type":"error","error":{"type":"api_error","message":"Internal Server Error"}}`},
		{400, `{"error":"model not loaded"}`, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"model not loaded"}}`},
	}
	for _, c := range cases {
		status, body := OpenAIErrorToAnthropic(c.status, []byte(c.in))
		if status != c.wantStatus {
			t.Errorf("status %d %s: got status %d, want %d", c.status, c.in, status, c.wantStatus)
		}
		sameJSON(t, body, c.want)
	}
}

func TestAnthropicErrorToOpenAI(t *testing.T) {
	cases := []struct {
		status     int
		in         string
		wantStatus int
		want       string
	}{
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`, 400,
			`{"error":{"message":"prompt is too long","type":"invalid_request_error","param":null,"code":null}}`},
		{401, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, 401,
			`{"error":{"message":"bad key","type":"authentication_error","param":null,"code":"invalid_api_key"}}`},
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, 429,
			`{"error":{"message":"slow down","type":"rate_limit_error","param":null,"code":"rate_limit_exceeded"}}`},
		{529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, 503,
			`{"error":{"message":"Overloaded","type":"server_error","param":null,"code":null}}`},
		{500, `{"type":"error","error":{"type":"api_error","message":"boom"}}`, 500,
			`{"error":{"message":"boom","type":"server_error","param":null,"code":null}}`},
		{404, `{"type":"error","error":{"type":"not_found_error","message":"model: x"}}`, 404,
			`{"error":{"message":"model: x","type":"invalid_request_error","param":null,"code":"model_not_found"}}`},
		{502, `upstream down`, 502, `{"error":{"message":"upstream down","type":"server_error","param":null,"code":null}}`},
	}
	for _, c := range cases {
		status, body := AnthropicErrorToOpenAI(c.status, []byte(c.in))
		if status != c.wantStatus {
			t.Errorf("status %d %s: got status %d, want %d", c.status, c.in, status, c.wantStatus)
		}
		sameJSON(t, body, c.want)
	}
}
