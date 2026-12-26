package translate

import (
	"bytes"
	"encoding/json"
	"io"
)

// ChatStream observes a chat reply without changing what reaches the client.
// Only a dispatched SSE event counts. In particular, do not flush a partial
// event at EOF as a translator might when recovering text.
type ChatStream struct {
	io.ReadCloser
	Anthropic    bool
	reader       sseReader
	done, failed bool
}

func (s *ChatStream) Read(p []byte) (int, error) {
	const maxEventBytes = 1 << 20
	n, err := s.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		s.failed = true
	}
	for chunk := p[:n]; !s.failed && len(chunk) > 0; {
		size := min(len(chunk), 32*1024)
		for _, event := range s.reader.feed(chunk[:size]) {
			if s.done || event.name == "error" || len(event.name)+len(event.data) > maxEventBytes {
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
		// Bound incomplete events even if the provider never sends a blank line.
		if len(s.reader.pending)+len(s.reader.data)+len(s.reader.name) > maxEventBytes {
			s.failed = true
		}
		chunk = chunk[size:]
	}
	return n, err
}

// Complete reports protocol completion. The caller separately checks EOF
// and the result of every client write.
func (s *ChatStream) Complete() bool {
	return s.done && !s.failed && len(s.reader.pending) == 0 && !s.reader.hasData
}
