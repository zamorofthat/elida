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

func TestChatStreamLargeEvent(t *testing.T) {
	text := strings.Repeat("x", (1<<20)+1)
	for _, tc := range []struct {
		name, event, stop string
		anthropic         bool
	}{
		{"openai", "data: {\"choices\":[{\"delta\":{\"content\":\"" + text + "\"}}]}\n\n", "data: [DONE]\n\n", false},
		{"anthropic", "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"" + text + "\"}}\n\n", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, terminal := range []string{"", tc.stop} {
				wire := tc.event + terminal
				stream := &ChatStream{ReadCloser: io.NopCloser(strings.NewReader(wire)), Anthropic: tc.anthropic}
				got, err := io.ReadAll(stream)
				if err != nil || string(got) != wire || stream.Complete() != (terminal != "") {
					t.Fatalf("terminal=%v, complete=%v, err=%v", terminal != "", stream.Complete(), err)
				}
			}
		})
	}
}

func TestChatStreamEventLimit(t *testing.T) {
	const event = "event: message\r\ndata: {\r\ndata: }\r\n\r\n"
	const done = "data: [DONE]\r\n\r\n"
	wire := strings.Repeat(event, 3) + done
	for _, limit := range []int{len(event) - 1, len(event), len(event) + 1} {
		for _, split := range []bool{false, true} {
			var src io.Reader = strings.NewReader(wire)
			if split {
				src = iotest.OneByteReader(src)
			}
			stream := &ChatStream{ReadCloser: io.NopCloser(src), MaxEventBytes: limit}
			got, err := io.ReadAll(stream)
			if err != nil || string(got) != wire || stream.Complete() != (limit >= len(event)) {
				t.Fatalf("limit=%d split=%v complete=%v err=%v", limit, split, stream.Complete(), err)
			}
		}
	}
}

func TestChatStreamUnterminatedLineLimit(t *testing.T) {
	const wire = "data: 12345678901234567890"
	stream := &ChatStream{ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(wire))), MaxEventBytes: 12}
	got, err := io.ReadAll(stream)
	if err != nil || string(got) != wire || !stream.failed || len(stream.reader.pending) != 0 {
		t.Fatal("unterminated event exceeded the bound or changed the reply")
	}
}
