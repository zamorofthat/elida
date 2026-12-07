package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

type requestCase struct {
	name    string
	opts    RequestOptions
	in      string
	want    string
	dropped Dropped
}

var toOpenAI = RequestOptions{Model: "fb-model"}

func TestAnthropicRequestToOpenAI(t *testing.T) {
	cases := []requestCase{
		{
			name: "system string and a plain user message",
			opts: toOpenAI,
			in:   `{"model":"claude-x","max_tokens":100,"system":"Be brief.","messages":[{"role":"user","content":"hi"}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]}`,
		},
		{
			name: "system blocks are joined and cache_control is dropped",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,
				"system":[{"type":"text","text":"One."},{"type":"text","text":"Two.","cache_control":{"type":"ephemeral"}}],
				"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
			want:    `{"model":"fb-model","max_tokens":100,"messages":[{"role":"system","content":"One.\n\nTwo."},{"role":"user","content":"hi"}]}`,
			dropped: Dropped{"cache_control": 2},
		},
		{
			name: "user text blocks become one string",
			opts: toOpenAI,
			in:   `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[{"role":"user","content":"first\n\nsecond"}]}`,
		},
		{
			name: "a base64 image becomes an image_url data URL",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":[
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},
				{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}},
				{"type":"text","text":"what is this?"}]}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[{"role":"user","content":[
				{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},
				{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},
				{"type":"text","text":"what is this?"}]}]}`,
		},
		{
			name: "tool_use becomes tool_calls and tool_result a tool message",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"messages":[
				{"role":"user","content":"list the files"},
				{"role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls", "n": 2}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"},{"type":"text","text":"and now?"}]}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[
				{"role":"user","content":"list the files"},
				{"role":"assistant","content":"Looking.","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\",\"n\":2}"}}]},
				{"role":"tool","tool_call_id":"toolu_1","content":"a.txt"},
				{"role":"user","content":"and now?"}]}`,
		},
		{
			name: "one user turn with several tool results becomes several tool messages",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}},{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"command":"x"}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"line one"},{"type":"text","text":"line two"}]},
					{"type":"tool_result","tool_use_id":"toolu_2","is_error":true,"content":"command not found"}]}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[
				{"role":"assistant","content":"","tool_calls":[
					{"id":"toolu_1","type":"function","function":{"name":"Read","arguments":"{}"}},
					{"id":"toolu_2","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"x\"}"}}]},
				{"role":"tool","tool_call_id":"toolu_1","content":"line one\nline two"},
				{"role":"tool","tool_call_id":"toolu_2","content":"Error: command not found"}]}`,
		},
		{
			name: "thinking blocks and the thinking option are dropped",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"thinking":{"type":"enabled","budget_tokens":1000},"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig"},{"type":"redacted_thinking","data":"x"},{"type":"text","text":"Hello."}]},
				{"role":"assistant","content":[{"type":"thinking","thinking":"only thinking","signature":"sig"}]},
				{"role":"user","content":"again"}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","content":"Hello."},
				{"role":"user","content":"again"}]}`,
			dropped: Dropped{"thinking": 3, "option:thinking": 1},
		},
		{
			name: "tools, server tools and tool_choice",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"hi"}],
				"tools":[
					{"name":"Bash","description":"Run a command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}},
					{"type":"web_search_20250305","name":"web_search","max_uses":5},
					{"type":"custom","name":"Plain","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
				"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[{"role":"user","content":"hi"}],
				"tools":[
					{"type":"function","function":{"name":"Bash","description":"Run a command","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}},
					{"type":"function","function":{"name":"Plain","parameters":{"type":"object"}}}],
				"tool_choice":"required","parallel_tool_calls":false}`,
			dropped: Dropped{"server_tool": 1, "cache_control": 1},
		},
		{
			name: "tool_choice naming one tool",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"hi"}],
				"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"Bash"}}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[{"role":"user","content":"hi"}],
				"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}],
				"tool_choice":{"type":"function","function":{"name":"Bash"}}}`,
		},
		{
			name: "sampling options, stop sequences, streaming and the token cap",
			opts: RequestOptions{Model: "fb-model", MaxTokens: 8192},
			in: `{"model":"claude-x","max_tokens":64000,"stream":true,"temperature":0.5,"top_p":0.9,"top_k":40,"stop_sequences":["END"],
				"metadata":{"user_id":"u1"},"messages":[{"role":"user","content":"hi"}]}`,
			want: `{"model":"fb-model","max_tokens":8192,"stream":true,"stream_options":{"include_usage":true},"temperature":0.5,"top_p":0.9,"stop":["END"],
				"messages":[{"role":"user","content":"hi"}]}`,
			dropped: Dropped{"option:top_k": 1, "option:metadata": 1},
		},
		{
			// Claude Code adds tools and instructions partway through a
			// conversation in system-role messages.
			name: "system messages inside the conversation, and the tools they add",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"system":"Be brief.","messages":[
				{"role":"user","content":"hi"},
				{"role":"system","content":[
					{"type":"text","text":"New tools are available."},
					{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Docs","description":"Edit a doc","input_schema":{"type":"object","properties":{"id":{"type":"string"}}}}}},
					{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Bash","description":"duplicate","input_schema":{"type":"object"}}}}]},
				{"role":"assistant","content":"hello"},
				{"role":"system","content":"Stay on topic."},
				{"role":"user","content":"bye"}],
				"tools":[{"name":"Bash","description":"Run a command","input_schema":{"type":"object"}}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[
				{"role":"system","content":"Be brief.\n\nNew tools are available.\n\nStay on topic."},
				{"role":"user","content":"hi"},
				{"role":"assistant","content":"hello"},
				{"role":"user","content":"bye"}],
				"tools":[
					{"type":"function","function":{"name":"Bash","description":"Run a command","parameters":{"type":"object"}}},
					{"type":"function","function":{"name":"Docs","description":"Edit a doc","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}}]}`,
		},
		{
			name: "a backend that reads max_completion_tokens",
			opts: RequestOptions{Model: "fb-model", MaxTokensField: "max_completion_tokens"},
			in:   `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
			want: `{"model":"fb-model","max_completion_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "content the other API has no form for is dropped and counted",
			opts: toOpenAI,
			in: `{"model":"claude-x","max_tokens":100,"messages":[
				{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}},{"type":"text","text":"summarize"}]},
				{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}},{"type":"text","text":"ok"}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"text","text":"shot"}]}]}]}`,
			want: `{"model":"fb-model","max_tokens":100,"messages":[
				{"role":"user","content":"summarize"},
				{"role":"assistant","content":"ok"},
				{"role":"tool","tool_call_id":"toolu_9","content":"shot"},
				{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`,
			dropped: Dropped{"document": 1, "server_tool_use": 1},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := AnthropicRequestToOpenAI([]byte(c.in), c.opts)
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got.Body, c.want)
			sameDropped(t, got.Dropped, c.dropped)
			if got.Model != "claude-x" {
				t.Errorf("Model = %q, want the client's claude-x", got.Model)
			}
		})
	}
}

func TestAnthropicRequestToOpenAIReportsStreaming(t *testing.T) {
	got, err := AnthropicRequestToOpenAI([]byte(`{"model":"claude-x","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"hi"}]}`), toOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Stream {
		t.Error("Stream = false for a streaming request")
	}
}

var toAnthropic = RequestOptions{Model: "claude-fb"}

func TestOpenAIRequestToAnthropic(t *testing.T) {
	cases := []requestCase{
		{
			name: "system and user, with the required max_tokens filled in",
			opts: toAnthropic,
			in:   `{"model":"gpt-x","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]}`,
			want: `{"model":"claude-fb","max_tokens":4096,"system":"Be brief.","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		},
		{
			name: "later system and developer messages are appended to system",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[
				{"role":"system","content":"One."},{"role":"user","content":"hi"},
				{"role":"developer","content":[{"type":"text","text":"Two."}]},{"role":"assistant","content":"hello"},{"role":"user","content":"bye"}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"system":"One.\n\nTwo.","messages":[
				{"role":"user","content":[{"type":"text","text":"hi"}]},
				{"role":"assistant","content":[{"type":"text","text":"hello"}]},
				{"role":"user","content":[{"type":"text","text":"bye"}]}]}`,
		},
		{
			name: "max_completion_tokens is read and capped",
			opts: RequestOptions{Model: "claude-fb", MaxTokens: 8192},
			in:   `{"model":"gpt-x","max_completion_tokens":32000,"messages":[{"role":"user","content":"hi"}]}`,
			want: `{"model":"claude-fb","max_tokens":8192,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		},
		{
			name: "tool calls and their results fold into alternating turns",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[
				{"role":"user","content":"list and read"},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"shell","arguments":"{\"command\":\"ls\"}"}},
					{"id":"call_2","type":"function","function":{"name":"read","arguments":""}}]},
				{"role":"tool","tool_call_id":"call_1","content":"a.txt"},
				{"role":"tool","tool_call_id":"call_2","content":[{"type":"text","text":"contents"}]},
				{"role":"user","content":"thanks"}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"messages":[
				{"role":"user","content":[{"type":"text","text":"list and read"}]},
				{"role":"assistant","content":[
					{"type":"tool_use","id":"call_1","name":"shell","input":{"command":"ls"}},
					{"type":"tool_use","id":"call_2","name":"read","input":{}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"call_1","content":"a.txt"},
					{"type":"tool_result","tool_use_id":"call_2","content":"contents"},
					{"type":"text","text":"thanks"}]}]}`,
		},
		{
			name: "consecutive messages of one role are merged",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[
				{"role":"user","content":"one"},{"role":"user","content":"two"},
				{"role":"assistant","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"three"}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"messages":[
				{"role":"user","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]},
				{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},
				{"role":"user","content":[{"type":"text","text":"three"}]}]}`,
		},
		{
			name: "image_url parts become image blocks",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[{"role":"user","content":[
				{"type":"text","text":"what is this?"},
				{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,BBBB"}},
				{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"messages":[{"role":"user","content":[
				{"type":"text","text":"what is this?"},
				{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"BBBB"}},
				{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}]}`,
		},
		{
			name: "tools and tool_choice",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[{"role":"user","content":"hi"}],
				"tools":[
					{"type":"function","function":{"name":"shell","description":"Run","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}},
					{"type":"function","function":{"name":"noargs"}}],
				"tool_choice":"required","parallel_tool_calls":false}`,
			want: `{"model":"claude-fb","max_tokens":50,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],
				"tools":[
					{"name":"shell","description":"Run","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},
					{"name":"noargs","input_schema":{"type":"object","properties":{}}}],
				"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`,
		},
		{
			name: "tool_choice naming one function",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[{"role":"user","content":"hi"}],
				"tools":[{"type":"function","function":{"name":"shell","parameters":{"type":"object"}}}],
				"tool_choice":{"type":"function","function":{"name":"shell"}}}`,
			want: `{"model":"claude-fb","max_tokens":50,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],
				"tools":[{"name":"shell","input_schema":{"type":"object"}}],
				"tool_choice":{"type":"tool","name":"shell"}}`,
		},
		{
			name: "stop, sampling options and options with no Anthropic field",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"stream":true,"stream_options":{"include_usage":true},"stop":"END","temperature":1.5,"top_p":0.9,
				"n":1,"seed":7,"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"stream":true,"stop_sequences":["END"],"temperature":1,
				"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
			dropped: Dropped{"option:n": 1, "option:seed": 1, "option:response_format": 1, "option:top_p": 1},
		},
		{
			name: "a conversation that opens with the assistant gets a user turn first",
			opts: toAnthropic,
			in:   `{"model":"gpt-x","max_tokens":50,"stop":["A","B"],"messages":[{"role":"assistant","content":"hello"},{"role":"user","content":"hi"}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"stop_sequences":["A","B"],"messages":[
				{"role":"user","content":[{"type":"text","text":"(conversation continues)"}]},
				{"role":"assistant","content":[{"type":"text","text":"hello"}]},
				{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		},
		{
			name: "empty messages are left out and unreadable arguments are kept as text",
			opts: toAnthropic,
			in: `{"model":"gpt-x","max_tokens":50,"messages":[
				{"role":"user","content":"go"},
				{"role":"assistant","content":""},
				{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"shell","arguments":"{not json"}}]},
				{"role":"tool","tool_call_id":"call_1","content":""}]}`,
			want: `{"model":"claude-fb","max_tokens":50,"messages":[
				{"role":"user","content":[{"type":"text","text":"go"}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"shell","input":{"_arguments":"{not json"}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":""}]}]}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := OpenAIRequestToAnthropic([]byte(c.in), c.opts)
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got.Body, c.want)
			sameDropped(t, got.Dropped, c.dropped)
			if got.Model != "gpt-x" {
				t.Errorf("Model = %q, want the client's gpt-x", got.Model)
			}
		})
	}
}

func TestOpenAIRequestToAnthropicReportsStreamOptions(t *testing.T) {
	got, err := OpenAIRequestToAnthropic([]byte(`{"model":"gpt-x","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`), toAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Stream || !got.IncludeUsage {
		t.Errorf("Stream=%v IncludeUsage=%v, want both true", got.Stream, got.IncludeUsage)
	}
}

func TestRequestTranslationRejectsWhatItCannotRead(t *testing.T) {
	for _, body := range []string{``, `not json`, `[]`, `{"messages":"nope"}`} {
		if _, err := AnthropicRequestToOpenAI([]byte(body), toOpenAI); err == nil {
			t.Errorf("AnthropicRequestToOpenAI(%q) gave no error", body)
		}
		if _, err := OpenAIRequestToAnthropic([]byte(body), toAnthropic); err == nil {
			t.Errorf("OpenAIRequestToAnthropic(%q) gave no error", body)
		}
	}
}

// A tool result must still match its call after IDs are rewritten for a
// backend that only accepts its own form of ID.
func TestToolIDsAreRewrittenConsistently(t *testing.T) {
	in := `{"model":"claude-x","max_tokens":100,"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01ABCdefGHIjklMNO","name":"Bash","input":{}},{"type":"tool_use","id":"abcDEF123","name":"Read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01ABCdefGHIjklMNO","content":"ok"},{"type":"tool_result","tool_use_id":"abcDEF123","content":"ok"}]}]}`
	got, err := AnthropicRequestToOpenAI([]byte(in), RequestOptions{Model: "mistral-x", ToolIDs: ToolIDsMistral})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Messages []struct {
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(got.Body, &out); err != nil {
		t.Fatal(err)
	}
	callID := out.Messages[0].ToolCalls[0].ID
	if len(callID) != 9 || strings.ContainsAny(callID, "_-") || callID == "toolu_01A" {
		t.Errorf("rewritten id = %q, want nine alphanumeric characters", callID)
	}
	if out.Messages[1].ToolCallID != callID {
		t.Errorf("result id %q does not match its call %q", out.Messages[1].ToolCallID, callID)
	}
	if out.Messages[0].ToolCalls[1].ID != "abcDEF123" || out.Messages[2].ToolCallID != "abcDEF123" {
		t.Errorf("an id the backend already accepts was changed: %+v", out.Messages)
	}
}

func TestToolIDStyles(t *testing.T) {
	if got := ToolIDsAny.Map("anything:goes.here"); got != "anything:goes.here" {
		t.Errorf("ToolIDsAny changed an id: %q", got)
	}
	a, b := ToolIDsAnthropic.Map("functions.read:0"), ToolIDsAnthropic.Map("functions.read:1")
	for _, id := range []string{a, b} {
		if id == "" || strings.ContainsAny(id, ".:") {
			t.Errorf("ToolIDsAnthropic.Map gave %q, want only letters, digits, _ and -", id)
		}
	}
	if a == b {
		t.Errorf("two different ids were rewritten to the same one: %q", a)
	}
	if got := ToolIDsAnthropic.Map("call_abc-123"); got != "call_abc-123" {
		t.Errorf("an id Anthropic accepts was changed: %q", got)
	}
	first, second := ToolIDsMistral.Map("toolu_1"), ToolIDsMistral.Map("toolu_1")
	if first != second || len(first) != 9 {
		t.Errorf("the same id was rewritten as %q and %q, want one nine-character id", first, second)
	}
}

// What matters to a session survives a trip through the other format and
// back: the text, the tool calls and the results.
func TestRequestRoundTripKeepsTextToolCallsAndResults(t *testing.T) {
	original := `{"model":"claude-x","max_tokens":100,"system":"Be brief.","messages":[
		{"role":"user","content":[{"type":"text","text":"list the files"}]},
		{"role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"},{"type":"text","text":"and now?"}]},
		{"role":"assistant","content":[{"type":"text","text":"One file."}]},
		{"role":"user","content":[{"type":"text","text":"thanks"}]}],
		"tools":[{"name":"Bash","description":"Run a command","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}],
		"tool_choice":{"type":"auto"},"stop_sequences":["END"],"temperature":0.5}`
	there, err := AnthropicRequestToOpenAI([]byte(original), RequestOptions{Model: "mid"})
	if err != nil {
		t.Fatal(err)
	}
	back, err := OpenAIRequestToAnthropic(there.Body, RequestOptions{Model: "claude-x"})
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, back.Body, original)
}
