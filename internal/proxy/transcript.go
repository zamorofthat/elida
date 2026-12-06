package proxy

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"elida/internal/session"
)

// newestUserText returns the text of a chat request's newest non-system
// message when it is a user message, with trusted tags (client-injected
// context such as <system-reminder>) stripped. Every request re-sends the
// conversation, so only the newest message can be new; trailing system
// messages (Claude Code appends hook context after the prompt) are passed
// over. A newest message that only returns tool results, or one from the
// assistant, yields "".
func newestUserText(body []byte, trustedTagRegexs []*regexp.Regexp) string {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Messages) == 0 {
		return ""
	}
	i := len(req.Messages) - 1
	for i > 0 && req.Messages[i].Role == "system" {
		i--
	}
	last := req.Messages[i]
	if last.Role != "user" {
		return ""
	}
	text := extractMessageContent(last.Content)
	if text != "" && len(trustedTagRegexs) > 0 {
		text = stripTrustedTags(text, trustedTagRegexs)
	}
	return strings.TrimSpace(text)
}

// assistantText returns the reply text of a model response: a JSON body
// (Anthropic content blocks, OpenAI choices, Ollama message), a server-sent
// event stream (Anthropic text_delta, OpenAI choices[].delta) or Ollama's
// newline-delimited JSON stream. Tool calls and other non-text parts are left
// out; an unrecognized body yields "".
func assistantText(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	if t, ok := replyText([]byte(body)); ok {
		return t
	}
	var b strings.Builder
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		if line == "" || line == "[DONE]" || !strings.HasPrefix(line, "{") {
			continue
		}
		if t, ok := replyText([]byte(line)); ok {
			b.WriteString(t)
		}
	}
	return b.String()
}

// replyText extracts the text of one JSON response or stream event.
func replyText(data []byte) (string, bool) {
	var v struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
			Delta struct {
				Content any `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(data, &v) != nil {
		return "", false
	}
	var b strings.Builder
	for _, c := range v.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	if v.Type == "content_block_delta" && v.Delta.Type == "text_delta" {
		b.WriteString(v.Delta.Text)
	}
	for _, c := range v.Choices {
		b.WriteString(extractMessageContent(c.Message.Content))
		b.WriteString(extractMessageContent(c.Delta.Content))
	}
	b.WriteString(v.Message.Content)
	return b.String(), true
}

// recordUserTurn adds the request's new user message to the session's
// display transcript. Conversation text is kept only in capture-all mode,
// the operator's opt-in to retaining content.
func (p *Proxy) recordUserTurn(sess *session.Session, body []byte, backend string) {
	if !p.captureAll {
		return
	}
	sess.AppendTranscript("user", newestUserText(body, p.trustedTagRegexs), backend)
}

// recordAssistantTurn adds a response's reply text to the session's display
// transcript, in capture-all mode only.
func (p *Proxy) recordAssistantTurn(sess *session.Session, body, backend string) {
	if !p.captureAll {
		return
	}
	sess.AppendTranscript("assistant", assistantText(body), backend)
}

// maxPendingReplyLine bounds the partial SSE line a replyCollector holds
// between reads; a longer line is dropped rather than buffered.
const maxPendingReplyLine = 1 << 20

// replyCollector gathers a streamed reply's text as the stream passes
// through. The proxy keeps only the first storage.max_captured_chunks reads
// of a stream, and a reasoning model can spend all of them before it writes
// the reply. A nil collector (capture-all off) ignores writes.
type replyCollector struct {
	pending []byte
	text    strings.Builder
	full    bool
}

// newReplyCollector returns a collector when the proxy records conversation
// text, nil otherwise.
func (p *Proxy) newReplyCollector() *replyCollector {
	if !p.captureAll {
		return nil
	}
	return &replyCollector{}
}

// Write takes the next read of the stream. SSE lines split across reads are
// joined before they are parsed.
func (c *replyCollector) Write(chunk []byte) {
	if c == nil || c.full {
		return
	}
	c.pending = append(c.pending, chunk...)
	start := 0
	for {
		i := bytes.IndexByte(c.pending[start:], '\n')
		if i < 0 {
			break
		}
		c.addLine(c.pending[start : start+i])
		start += i + 1
	}
	n := copy(c.pending, c.pending[start:])
	c.pending = c.pending[:n]
	if len(c.pending) > maxPendingReplyLine {
		c.pending = c.pending[:0]
	}
}

func (c *replyCollector) addLine(line []byte) {
	line = bytes.TrimSpace(line)
	line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(line) == 0 || line[0] != '{' {
		return
	}
	if t, ok := replyText(line); ok {
		c.text.WriteString(t)
	}
	// A transcript entry is capped in runes; a rune is at most 4 bytes.
	if c.text.Len() >= 4*session.MaxTranscriptEntryRunes {
		c.full = true
	}
}

// recordStreamedAssistantTurn adds a streamed response's reply to the
// session's display transcript. It uses the text the collector gathered and
// falls back to the stored chunks when the collector found none (a stream
// that is not SSE, such as one JSON body).
func (p *Proxy) recordStreamedAssistantTurn(sess *session.Session, reply *replyCollector, stored, backend string) {
	if !p.captureAll {
		return
	}
	if reply != nil {
		if len(reply.pending) > 0 {
			reply.addLine(reply.pending)
			reply.pending = reply.pending[:0]
		}
		if text := reply.text.String(); strings.TrimSpace(text) != "" {
			sess.AppendTranscript("assistant", text, backend)
			return
		}
	}
	sess.AppendTranscript("assistant", assistantText(stored), backend)
}
