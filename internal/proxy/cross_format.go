package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"elida/internal/router"
	"elida/internal/session"
	"elida/internal/translate"
)

// Cross-format failover: a session whose backend failed is carried on by a
// backend that speaks the other API, with every request translated on the
// way out and every reply translated on the way back. Only the chat call
// (Anthropic Messages, OpenAI Chat Completions) can be translated.

const (
	formatAnthropic = "anthropic"
	formatOpenAI    = "openai"

	// anthropicVersion is the API version a translated request is sent to
	// an Anthropic backend with.
	anthropicVersion = "2023-06-01"

	// maxTranslatedReply bounds a non-streaming reply read for translation.
	maxTranslatedReply = 64 << 20
)

// translatable reports whether requests in one format can be translated
// into the other.
func translatable(from, to string) bool {
	return (from == formatAnthropic && to == formatOpenAI) || (from == formatOpenAI && to == formatAnthropic)
}

// isChatRequest reports whether r is the chat call of the given format,
// the one request translation covers.
func isChatRequest(r *http.Request, format string) bool {
	if r.Method != http.MethodPost {
		return false
	}
	path := strings.TrimSuffix(r.URL.Path, "/")
	if format == formatAnthropic {
		return strings.HasSuffix(path, "/messages")
	}
	return strings.HasSuffix(path, "/chat/completions")
}

// chatEndpoint is the path of a backend's chat call under its base path. A
// base path that already ends in /v1 is not given a second one.
func chatEndpoint(basePath, format string) string {
	path := "/v1/chat/completions"
	if format == formatAnthropic {
		path = "/v1/messages"
	}
	base := strings.TrimSuffix(basePath, "/")
	if strings.HasSuffix(base, "/v1") {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

type clientFormatKey struct{}

// withClientFormat records on r the API format its client speaks.
func withClientFormat(r *http.Request, format string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), clientFormatKey{}, format))
}

// clientFormatOf is the API format the client of clientReq speaks. backend
// is the fallback for requests that never passed through routing.
func clientFormatOf(clientReq *http.Request, backend *router.Backend) string {
	if format, ok := clientReq.Context().Value(clientFormatKey{}).(string); ok {
		return format
	}
	return apiFormat(backend.Type)
}

type crossFormatKey struct{}

// crossFormat travels with a translated request, on its context, so its
// reply can be translated back the same way.
type crossFormat struct {
	nativeTool   *observedToolBody
	nativeUsage  *TokenUsage
	nativeStream *streamUsage
	clientFormat string
	model        string // the model the client asked for
	includeUsage bool
	sess         *session.Session
	dropped      translate.Dropped // what the request's translation left out
	clientBytes  int64             // the size of the request as the client sent it
	stream       bool              // the client asked for a stream
	done         bool              // the reply has been translated
}

// withoutCrossFormat returns ctx with no translation attached, for a
// request that is being re-addressed to a backend of the client's format.
func withoutCrossFormat(ctx context.Context) context.Context {
	return context.WithValue(ctx, crossFormatKey{}, (*crossFormat)(nil))
}

// crossFormatAllowed reports whether a request in clientFormat may be
// translated for backend, and if not, why.
func (p *Proxy) crossFormatAllowed(backend *router.Backend, clientFormat string, chat bool) (ok bool, why string) {
	switch {
	case !translatable(clientFormat, apiFormat(backend.Type)):
		return false, "different API format"
	case p.failover == nil || !p.failover.IsEnabled() || !p.failover.CrossFormatAllowed(backend.Name):
		return false, "different API format, and not approved in failover.cross_format.allow"
	case backend.APIKey == "":
		return false, "different API format, and it has no api_key of its own"
	case !chat:
		return false, "different API format, and only the chat call can be translated"
	}
	return true, ""
}

// translateRequest translates a client's chat request body for a backend of
// the other format.
func translateRequest(body []byte, backend *router.Backend, clientFormat string) (*translate.Request, error) {
	model, ok := ResolveFailoverModel(extractModelFromBody(body), backend)
	if !ok {
		return nil, fmt.Errorf("backend %s has no model to serve the request with", backend.Name)
	}
	opts := translate.RequestOptions{Model: model, MaxTokens: backend.MaxOutputTokens, MaxTokensField: backend.MaxTokensField}
	if opts.MaxTokens == 0 {
		// A reply can never be longer than the whole context window.
		opts.MaxTokens = backend.ContextWindow
	}
	if backend.Type == "mistral" {
		opts.ToolIDs = translate.ToolIDsMistral
	}
	if clientFormat == formatAnthropic {
		return translate.AnthropicRequestToOpenAI(body, opts)
	}
	return translate.OpenAIRequestToAnthropic(body, opts)
}

// newCrossFormatRequest builds the request that carries a translated body
// to backend. Its headers are built from nothing: the client's credential
// and its provider-specific headers never reach another provider.
func newCrossFormatRequest(ctx context.Context, tr *translate.Request, backend *router.Backend, clientFormat string, sess *session.Session, clientBytes int) (*http.Request, error) {
	backendFormat := apiFormat(backend.Type)
	target := *backend.URL
	target.Path, target.RawPath = chatEndpoint(backend.URL.Path, backendFormat), ""
	target.RawQuery, target.Fragment = "", ""

	cf := &crossFormat{clientFormat: clientFormat, model: tr.Model, includeUsage: tr.IncludeUsage, sess: sess, dropped: tr.Dropped, clientBytes: int64(clientBytes), stream: tr.Stream}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, crossFormatKey{}, cf), http.MethodPost, target.String(), bytes.NewReader(tr.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "elida")
	if tr.Stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if backendFormat == formatAnthropic {
		req.Header.Set("x-api-key", backend.APIKey)
		req.Header.Set("anthropic-version", anthropicVersion)
	} else {
		req.Header.Set("Authorization", "Bearer "+backend.APIKey)
	}

	if len(tr.Dropped) > 0 {
		slog.Info("request translated for a backend of another API, with parts left out",
			"session_id", sess.ID, "backend", backend.Name, "dropped", tr.Dropped)
	}
	return req, nil
}

// clientBody reads the body of the client's request behind originalReq.
func clientBody(originalReq *http.Request) ([]byte, error) {
	if originalReq.GetBody == nil {
		return nil, fmt.Errorf("the request body cannot be read again")
	}
	rc, err := originalReq.GetBody()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

// unusableCrossFormatReply reports whether resp, the reply to a translated
// request, shows a backend that cannot serve the session: it turned the
// request away at the door (its key refused, no chat endpoint under its
// base path) or answered with something that is not a reply. Such a backend
// is misconfigured, and a client must not be shown an error about a
// credential or a path that is not its own. A usable reply is left
// translated; any other reply is left alone.
func unusableCrossFormatReply(resp *http.Response) bool {
	if resp == nil || resp.Request == nil {
		return false
	}
	cf, _ := resp.Request.Context().Value(crossFormatKey{}).(*crossFormat)
	if cf == nil || cf.done {
		return false
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return !translateReply(resp)
}

// writeClientError writes an error of ELIDA's own in the client's format.
func writeClientError(w http.ResponseWriter, clientFormat string, status int, message string) {
	body := translate.OpenAIError("invalid_request_error", "", message)
	if clientFormat == formatAnthropic {
		body = translate.AnthropicError("invalid_request_error", message)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// translateReply turns the reply to a translated request back into the
// client's format, in place. It does nothing to any other reply, or to one
// it has already translated. ok is false when the backend claimed success
// but sent something that is not a reply; resp then holds an error in the
// client's format.
func translateReply(resp *http.Response) (ok bool) {
	if resp == nil || resp.Request == nil {
		return true
	}
	cf, _ := resp.Request.Context().Value(crossFormatKey{}).(*crossFormat)
	if cf == nil || cf.done {
		return true
	}
	cf.done = true
	ok = true
	defer func() {
		// What the request left out counts once the backend has served it.
		if ok && resp.StatusCode < 400 {
			cf.sess.AddTranslationDropped(cf.dropped)
		}
	}()
	toAnthropic := cf.clientFormat == formatAnthropic
	opts := translate.ResponseOptions{Model: cf.model, Created: time.Now().Unix(), IncludeUsage: cf.includeUsage}

	// The backend's own headers stay behind; the client gets only what
	// still means something after translation.
	header := http.Header{}
	if v := resp.Header.Get("Retry-After"); v != "" {
		header.Set("Retry-After", v)
	}

	if opts, okTurn := resp.Request.Context().Value(agentChatKey{}).(agentChatOptions); okTurn && opts.toolTurn {
		cf.nativeTool = &observedToolBody{ReadCloser: resp.Body}
		resp.Body = cf.nativeTool
	}
	isStream := resp.StatusCode < 400 && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	if isStream && !cf.stream {
		// A stream nobody asked for cannot be relayed as the one reply
		// the client is waiting for.
		_ = resp.Body.Close()
		slog.Warn("backend of another API answered a plain request with a stream", "session_id", cf.sess.ID)
		ok = false
		setClientError(resp, toAnthropic, header)
		return false
	}
	if isStream {
		var conv streamConverter
		if toAnthropic {
			conv = translate.NewOpenAIStreamToAnthropic(opts)
		} else {
			conv = translate.NewAnthropicStreamToOpenAI(opts)
		}
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		resp.Header, resp.ContentLength = header, -1
		stream := &translatedStream{src: resp.Body, conv: conv, sess: cf.sess}
		// A converter can synthesize message_stop from a finish reason.
		// Verify the original stream before the first translated read.
		if opts, bootstrap := resp.Request.Context().Value(agentChatKey{}).(agentChatOptions); bootstrap {
			stream.nativeChat = &translate.ChatStream{ReadCloser: stream.src, Anthropic: !toAnthropic, MaxEventBytes: opts.maxEventBytes}
			stream.src = stream.nativeChat
		}
		cf.nativeStream = &stream.usage
		resp.Body = stream
		// Whether this is a reply at all shows in its first event. A
		// backend that sends its headers and then nothing would hold the
		// request here, so the first-byte limit covers this wait too:
		// when it runs out the stream is closed, which ends the wait.
		var timer *time.Timer
		if limit, _ := resp.Request.Context().Value(firstByteLimitKey{}).(time.Duration); limit > 0 {
			src := stream.src
			timer = time.AfterFunc(limit, func() { _ = src.Close() })
		}
		ok = stream.startsAsAReply(toAnthropic)
		if timer != nil && !timer.Stop() {
			slog.Warn("backend of another API sent no event within first_byte_timeout", "session_id", cf.sess.ID)
			ok = false
		}
		return ok
	}

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTranslatedReply))
	_ = resp.Body.Close()
	status, body := resp.StatusCode, []byte(nil)
	switch {
	case resp.StatusCode >= 400 && toAnthropic:
		status, body = translate.OpenAIErrorToAnthropic(resp.StatusCode, raw)
	case resp.StatusCode >= 400:
		status, body = translate.AnthropicErrorToOpenAI(resp.StatusCode, raw)
	default:
		var err error
		var dropped translate.Dropped
		if readErr != nil {
			err = readErr
		} else if toAnthropic {
			body, dropped, err = translate.OpenAIResponseToAnthropic(raw, opts)
		} else {
			body, dropped, err = translate.AnthropicResponseToOpenAI(raw, opts)
		}
		if err != nil {
			slog.Warn("reply from a backend of another API could not be translated", "session_id", cf.sess.ID, "error", err)
			ok = false
			setClientError(resp, toAnthropic, header)
			return false
		}
		cf.nativeUsage = ExtractTokenUsage(raw)
		cf.sess.AddTranslationDropped(dropped)
	}
	header.Set("Content-Type", "application/json")
	resp.StatusCode, resp.Status = status, fmt.Sprintf("%d %s", status, http.StatusText(status))
	resp.Header, resp.ContentLength = header, int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return ok
}

// setClientError makes resp a 502 in the client's format, for a reply from
// a backend of another API that could not be read.
func setClientError(resp *http.Response, toAnthropic bool, header http.Header) {
	const message = "The fallback backend's reply could not be read."
	body := translate.OpenAIError("server_error", "", message)
	if toAnthropic {
		body = translate.AnthropicError("api_error", message)
	}
	header.Set("Content-Type", "application/json")
	resp.StatusCode, resp.Status = http.StatusBadGateway, "502 Bad Gateway"
	resp.Header, resp.ContentLength = header, int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
}

// streamConverter is either of translate's stream converters.
type streamConverter interface {
	Convert([]byte) []byte
	Finish() []byte
	Dropped() translate.Dropped
}

// translatedStream reads a backend's stream and yields it in the client's
// format.
type translatedStream struct {
	nativeChat *translate.ChatStream
	usage      streamUsage
	src        io.ReadCloser
	conv       streamConverter
	sess       *session.Session
	chunk      []byte
	ready      []byte
	ended      bool
}

func (t *translatedStream) Read(p []byte) (int, error) {
	t.fill()
	if len(t.ready) == 0 {
		return 0, io.EOF
	}
	n := copy(p, t.ready)
	t.ready = t.ready[n:]
	return n, nil
}

// startsAsAReply reads the stream up to its first translated output and
// reports whether that is the start of a reply, not an error or nothing.
// What it read stays in the stream.
func (t *translatedStream) startsAsAReply(toAnthropic bool) bool {
	t.fill()
	if toAnthropic {
		// Event names are matched only where an event line can start: the
		// text of a reply is JSON-escaped and never holds a raw newline.
		lines := append([]byte("\n"), t.ready...)
		return bytes.Contains(lines, []byte("\nevent: message_start\n")) && !bytes.Contains(lines, []byte("\nevent: error\n"))
	}
	return len(t.ready) > 0 && !bytes.Contains(t.ready, []byte(`"error":`))
}

// fill reads from the backend until there is output for the client or the
// stream is over.
func (t *translatedStream) fill() {
	if t.chunk == nil {
		t.chunk = make([]byte, 32*1024)
	}
	for len(t.ready) == 0 && !t.ended {
		n, err := t.src.Read(t.chunk)
		if n > 0 {
			t.usage.Write(t.chunk[:n])
			t.ready = t.conv.Convert(t.chunk[:n])
		}
		if err != nil {
			if err != io.EOF {
				slog.Warn("stream from a backend of another API ended early", "session_id", t.sess.ID, "error", err)
			}
			// However the backend's stream ended, the client's ends the
			// way the converter decides: cleanly, or as cut short.
			t.ready = append(t.ready, t.conv.Finish()...)
			t.ended = true
			t.sess.AddTranslationDropped(t.conv.Dropped())
		}
	}
}

func (t *translatedStream) Close() error { return t.src.Close() }

// pinnedToAnotherFormat returns the backend the session is pinned to when
// that backend speaks another API than its client and the pin would hold
// for a chat call carrying body, and "" otherwise. When the pin would not
// hold (the conversation has outgrown the backend, say), the session's
// requests go to the routed backend.
func (p *Proxy) pinnedToAnotherFormat(sess *session.Session, routed *router.Backend, body []byte) string {
	name := sess.GetPinnedBackend()
	if name == "" || name == routed.Name {
		return ""
	}
	pinned, found := p.router.GetBackend(name)
	clientFormat := apiFormat(routed.Type)
	if !found || apiFormat(pinned.Type) == clientFormat {
		return ""
	}
	if !p.canFailOverTo(sess, name, clientFormat, extractModelFromBody(body), int64(len(body)), true) {
		return ""
	}
	return name
}

// answerWithoutBackend answers a request that is not the chat call for a
// session pinned to a backend of another format. Such a request cannot be
// translated, and the backend the client meant it for is the one that
// failed. Token counting is answered with ELIDA's own estimate; anything
// else is refused in the client's error format.
func (p *Proxy) answerWithoutBackend(w http.ResponseWriter, r *http.Request, sess *session.Session, clientFormat string, body []byte) {
	status, reply := http.StatusNotFound, []byte(nil)
	const message = "This session is being served by a fallback backend that does not offer this endpoint."
	switch {
	case clientFormat == formatAnthropic && r.Method == http.MethodPost && strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/messages/count_tokens"):
		status = http.StatusOK
		reply, _ = json.Marshal(map[string]int64{"input_tokens": sess.EstimatePromptTokens(int64(len(body)))})
	case clientFormat == formatAnthropic:
		reply = translate.AnthropicError("not_found_error", message)
	default:
		reply = translate.OpenAIError("invalid_request_error", "", message)
	}
	slog.Info("answered without a backend: the session is pinned to a backend of another API",
		"session_id", sess.ID, "path", r.URL.Path, "status", status)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(reply); err != nil {
		slog.Warn("write failed", "session_id", sess.ID, "error", err)
	}
}
