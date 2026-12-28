package proxy

import (
	"io"
	"net/http"
	"strings"

	"elida/internal/session"
	"elida/internal/translate"
)

const turnHeader = "X-Elida-Agent-Turn"

// Keep a bounded copy only for a reserved turn. An oversized or incomplete
// proposal loses eligibility without changing the model response.
type observedToolBody struct {
	io.ReadCloser
	data         []byte
	eof, invalid bool
}

func (b *observedToolBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	b.eof = err == io.EOF
	if n > 1<<20-len(b.data) || err != nil && !b.eof {
		b.data = nil
		b.invalid = true
	}
	if !b.invalid {
		b.data = append(b.data, buf[:n]...)
	}
	return n, err
}

func (b *observedToolBody) proposal(anthropic, stream bool) translate.ToolCall {
	if !b.eof || b.invalid {
		return translate.ToolCall{}
	}
	return translate.ProposedCall(b.data, anthropic, stream)
}

func (p *Proxy) claimTurn(r *http.Request, s *session.Session, refs []string, body []byte, explicit bool) (*session.ToolTurn, bool) {
	var ref string
	if len(refs) == 1 {
		ref = refs[0]
	}
	if len(refs) > 1 || !explicit || len(body) >= maxRequestBodySize || r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path || p.agreementMode() != "enforce" {
		ref = "invalid"
	}
	return p.manager.ClaimToolTurn(s, ref, r.Method, r.URL.Path, body)
}

// Observe only the response chosen by failover. Translation may discard
// fields or synthesize a finish event, so both protocols must agree.
func (t *requestTarget) observeTool(resp *http.Response, opts agentChatOptions) func() {
	translated := crossFormatOf(resp)
	observed := &observedToolBody{ReadCloser: resp.Body}
	resp.Body = observed
	media, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	stream := strings.EqualFold(strings.TrimSpace(media), "text/event-stream")
	return func() {
		if !t.delivered || !stream && !strings.EqualFold(strings.TrimSpace(media), "application/json") {
			return
		}
		anthropic := opts.format == formatAnthropic
		call := observed.proposal(anthropic, stream)
		if translated != nil && (translated.nativeTool == nil || translated.nativeTool.proposal(!anthropic, stream) != call) {
			return
		}
		t.toolCall = call
	}
}

func crossFormatOf(resp *http.Response) *crossFormat {
	if resp.Request == nil {
		return nil
	}
	cf, _ := resp.Request.Context().Value(crossFormatKey{}).(*crossFormat)
	return cf
}
