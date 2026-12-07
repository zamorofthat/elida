package translate

import (
	"bytes"
	"flag"
	"os"
	"reflect"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// The streams in testdata were recorded from real agents: Claude Code
// talking to Anthropic (thinking, then two tool calls) and OpenCode talking
// to a local model in LM Studio (reasoning, then a tool call). Each is
// translated and compared, byte for byte, with the stream a client of the
// other API is expected to receive.
func TestRecordedStreams(t *testing.T) {
	cases := []struct {
		name, in, golden string
		convert          func([]byte) []byte
		check            func(*testing.T, []byte) (string, []string)
	}{
		{
			name:   "Claude Code stream for an OpenAI client",
			in:     "testdata/claude-code-tools.anthropic.sse",
			golden: "testdata/claude-code-tools.openai.golden",
			convert: func(in []byte) []byte {
				s := NewAnthropicStreamToOpenAI(ResponseOptions{Model: "gpt-x", Created: 1700000000, IncludeUsage: true})
				return inPieces(in, 512, s.Convert, s.Finish)
			},
			check: func(t *testing.T, out []byte) (string, []string) {
				got := readOpenAIStream(t, out)
				if !got.Done || got.FinishReason != "tool_calls" {
					t.Errorf("finish_reason=%q done=%v, want tool_calls and [DONE]", got.FinishReason, got.Done)
				}
				var calls []string
				for _, c := range got.ToolCalls {
					calls = append(calls, c["name"]+" "+normalJSON(c["arguments"]))
				}
				return got.Content, calls
			},
		},
		{
			name:   "OpenCode stream for an Anthropic client",
			in:     "testdata/opencode-tools.openai.sse",
			golden: "testdata/opencode-tools.anthropic.golden",
			convert: func(in []byte) []byte {
				s := NewOpenAIStreamToAnthropic(ResponseOptions{Model: "claude-x"})
				return inPieces(in, 512, s.Convert, s.Finish)
			},
			check: func(t *testing.T, out []byte) (string, []string) {
				got := readAnthropicStream(t, out)
				if got.StopReason != "tool_use" || got.Usage["input_tokens"] != 9155 || got.Usage["output_tokens"] != 55 {
					t.Errorf("stop_reason=%q usage=%v, want tool_use, 9155 in, 55 out", got.StopReason, got.Usage)
				}
				var text string
				var calls []string
				for _, b := range got.Content {
					if b["type"] == "text" {
						text += str(b["text"])
					} else {
						calls = append(calls, str(b["name"])+" "+normalJSON(string(marshal(b["input"]))))
					}
				}
				return text, calls
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in, err := os.ReadFile(c.in)
			if err != nil {
				t.Fatal(err)
			}
			out := c.convert(in)
			text, calls := c.check(t, out)
			wantText, wantCalls := streamedContent(in)
			if text != wantText || !reflect.DeepEqual(calls, wantCalls) || len(calls) == 0 {
				t.Errorf("text %q calls %v\nwant text %q calls %v", text, calls, wantText, wantCalls)
			}
			if *update {
				if werr := os.WriteFile(c.golden, out, 0o600); werr != nil {
					t.Fatal(werr)
				}
			}
			want, err := os.ReadFile(c.golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, want) {
				t.Errorf("translated stream differs from %s:\n%s", c.golden, out)
			}
		})
	}
}
