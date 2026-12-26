package translate

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestChatStreamCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, body          string
		anthropic, complete bool
	}{
		{"openai", ": ping\r\ndata: {}\r\n\r\ndata: [DONE]\r\n\r\n", false, true},
		{"anthropic", "event: message_stop\ndata: {\"type\":\ndata: \"message_stop\"}\n\n", true, true},
		{"event-only", "event: message_stop\n\n", true, false},
		{"delta", "event: content_block_delta\ndata: {\"type\":\"message_stop\"}\n\n", true, false},
		{"multiline", "data: some text\ndata: [DONE]\n\n", false, false},
		{"error", "event: error\ndata: {}\n\ndata: [DONE]\n\n", false, false},
		{"truncated", "data: [DONE]\r\n", false, false},
		{"trailing", "data: [DONE]\n\ndata: {}\n\n", false, false},
		{"unterminated", "data: " + strings.Repeat("x", 2<<20), false, false},
		{"oversized", "data: " + strings.Repeat(" ", 1<<20) + "[DONE]\n\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var src io.Reader = strings.NewReader(tc.body)
			if len(tc.body) < 1024 {
				src = iotest.OneByteReader(src)
			}
			stream := &ChatStream{ReadCloser: io.NopCloser(src), Anthropic: tc.anthropic}
			body, err := io.ReadAll(stream)
			if err != nil || string(body) != tc.body || stream.Complete() != tc.complete {
				t.Fatalf("complete=%v, received %d bytes, err=%v", stream.Complete(), len(body), err)
			}
		})
	}
}
func TestChatStreamReadFailure(t *testing.T) {
	src := io.MultiReader(strings.NewReader("data: [DONE]\n\n"), iotest.ErrReader(io.ErrUnexpectedEOF))
	stream := &ChatStream{ReadCloser: io.NopCloser(src)}
	if _, err := io.ReadAll(stream); err != io.ErrUnexpectedEOF || stream.Complete() {
		t.Fatalf("read error after marker: %v, complete=%v", err, stream.Complete())
	}
}
