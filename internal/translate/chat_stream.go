package translate

import (
	"bytes"
	"encoding/json"
	"io"
)

// ChatStream observes a chat reply without changing what reaches the client.
// A partial SSE event at EOF never counts as completion.
type ChatStream struct {
	io.ReadCloser
	Anthropic     bool
	MaxEventBytes int // Includes the blank line terminating each event. Zero defaults to 10 MiB.
	reader        sseReader
	done, failed  bool
}

func (s *ChatStream) Read(p []byte) (int, error) {
	limit := s.MaxEventBytes
	if limit <= 0 {
		limit = 10 << 20
	}
	n, err := s.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		s.failed = true
	}
	for chunk := p[:n]; !s.failed && len(chunk) > 0; {
		size := min(len(chunk), 32*1024)
		events, ok := s.reader.feedBounded(chunk[:size], limit)
		if !ok {
			s.failed = true
			break
		}
		for _, event := range events {
			if s.done || event.name == "error" {
				s.failed = true
				break
			}
			if !s.Anthropic && bytes.Equal(bytes.TrimSpace(event.data), []byte("[DONE]")) {
				s.done = true
				continue
			}
			var msg struct {
				Type  string          `json:"type"`
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(event.data, &msg) != nil || msg.Type == "error" || len(msg.Error) != 0 && string(msg.Error) != "null" {
				s.failed = true
				break
			}
			s.done = s.Anthropic && msg.Type == "message_stop" && (event.name == "" || event.name == "message_stop")
		}
		chunk = chunk[size:]
	}
	if s.failed {
		s.reader = sseReader{}
	}
	return n, err
}

// Complete reports protocol completion. The caller separately checks EOF
// and the result of every client write.
func (s *ChatStream) Complete() bool {
	return s.done && !s.failed && len(s.reader.pending) == 0 && !s.reader.hasData
}
