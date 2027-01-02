package proxy

import (
	"bytes"
	"encoding/json"
)

// streamUsage reads token usage out of a streamed reply as it passes
// through. Providers report it inside the stream: Anthropic gives the prompt
// size when the message starts and a running output total as it ends, the
// OpenAI APIs give both in a final event, and Ollama in its last line.
//
// Every count in a stream is a running total for that one reply, so the
// largest value seen is the reply's usage.
type streamUsage struct {
	pending  []byte
	in, out  int64
	cached   int64
	found    bool
	reported bool
	done     bool
}

// usageCounts is the usage object of every supported API. Anthropic reports
// cached prompt tokens apart from input_tokens; OpenAI's prompt_tokens
// already includes them.
type usageCounts struct {
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_input_tokens"`
	CacheReadTokens     *int64 `json:"cache_read_input_tokens"`
	PromptTokens        int64  `json:"prompt_tokens"`
	CompletionTokens    int64  `json:"completion_tokens"`
	// The OpenAI APIs report the cached part of the prompt in a details
	// object: prompt_tokens_details (chat) or input_tokens_details (responses).
	PromptDetails struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// A missing or null field is unknown. Reject ambiguous and impossible
// counts instead of turning them into measured misses or perfect hits.
func (u *usageCounts) cached() (int64, bool) {
	var value *int64
	for _, v := range []*int64{u.CacheReadTokens, u.PromptDetails.CachedTokens, u.InputDetails.CachedTokens} {
		if v == nil {
			continue
		}
		if value != nil || *v < 0 || *v > u.prompt() {
			return 0, false
		}
		value = v
	}
	if value == nil || u.prompt() <= 0 {
		return 0, false
	}
	return *value, true
}

func (u *usageCounts) prompt() int64 {
	if u.PromptTokens > 0 {
		return u.PromptTokens
	}
	in := u.InputTokens + u.CacheCreationTokens
	if u.CacheReadTokens != nil && *u.CacheReadTokens > 0 {
		in += *u.CacheReadTokens
	}
	return in
}

func (u *usageCounts) completion() int64 { return u.CompletionTokens + u.OutputTokens }

var (
	usageKey     = []byte(`"usage"`)
	evalCountKey = []byte(`eval_count"`)
)

// Write takes the next read of the stream. Lines split across reads are
// joined before they are parsed.
func (c *streamUsage) Write(chunk []byte) {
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

func (c *streamUsage) addLine(line []byte) {
	// Match only a complete SSE data line, never text inside a JSON delta.
	if data, ok := bytes.CutPrefix(line, []byte("data:")); ok && bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		c.done = true
		return
	}
	// Most events carry no usage; skip them without parsing.
	if !bytes.Contains(line, usageKey) && !bytes.Contains(line, evalCountKey) {
		return
	}
	line = bytes.TrimSpace(line)
	line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var v struct {
		Usage   *usageCounts `json:"usage"`
		Message struct {
			Usage *usageCounts `json:"usage"`
		} `json:"message"`
		Response struct {
			Usage *usageCounts `json:"usage"`
		} `json:"response"`
		PromptEvalCount int64 `json:"prompt_eval_count"`
		EvalCount       int64 `json:"eval_count"`
	}
	if json.Unmarshal(line, &v) != nil {
		return
	}
	c.see(v.PromptEvalCount, v.EvalCount, 0, false)
	for _, u := range []*usageCounts{v.Usage, v.Message.Usage, v.Response.Usage} {
		if u != nil {
			cached, reported := u.cached()
			c.see(u.prompt(), u.completion(), cached, reported)
		}
	}
}

func (c *streamUsage) see(in, out, cached int64, reported bool) {
	if in <= 0 && out <= 0 {
		return
	}
	c.found = true
	c.in = max(c.in, in)
	c.out = max(c.out, out)
	if reported {
		c.cached = max(c.cached, cached)
		c.reported = true
	}
}

// Usage returns the reply's token usage, or nil when the stream reported
// none. Call it once the stream has ended.
func (c *streamUsage) Usage() *TokenUsage {
	if len(c.pending) > 0 {
		c.addLine(c.pending)
		c.pending = c.pending[:0]
	}
	if !c.found {
		return nil
	}
	return &TokenUsage{PromptTokens: c.in, CompletionTokens: c.out, TotalTokens: c.in + c.out, CachedTokens: c.cached, CacheReported: c.reported}
}

// streamedTokenUsage reads the usage out of a stream held in full.
func streamedTokenUsage(body string) *TokenUsage {
	var c streamUsage
	c.Write([]byte(body))
	return c.Usage()
}
