package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"elida/internal/session"
)

type kvObservationKey struct{}
type kvObservation struct {
	lab     kvLabTrace
	start   time.Time
	pending []byte
	turn    session.CacheRoute
	output  int64
}

type timedStream struct {
	io.ReadCloser
	rec *kvObservation
}

func (s *timedStream) Read(buf []byte) (int, error) {
	n, err := s.ReadCloser.Read(buf)
	s.rec.observe(buf[:n])
	return n, err
}

// Ignore stream preambles, role-only deltas, empty chunks and usage events.
func (o *kvObservation) observe(chunk []byte) {
	if o.turn.TTFT != nil {
		return
	}
	o.pending = append(o.pending, chunk...)
	for {
		i := bytes.IndexByte(o.pending, '\n')
		if i < 0 {
			if len(o.pending) > maxPendingReplyLine {
				o.pending = nil
			}
			return
		}
		line := bytes.TrimSpace(o.pending[:i])
		o.pending = o.pending[i+1:]
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		var v struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(line[5:], &v) != nil {
			continue
		}
		for _, choice := range v.Choices {
			if choice.Delta.Content != "" {
				o.lab.firstText(o.start)
				ms := time.Since(o.start).Milliseconds()
				o.turn.TTFT = &ms
				o.pending = nil
				return
			}
		}
	}
}
func (o *kvObservation) record(s *session.Session, span trace.Span, route *kvRoute, backend string, status int) {
	turn := o.turn
	turn.Backend = backend
	turn.Status = status
	if route != nil {
		turn.Reason = route.reason
		turn.Affinity = route.affinity
	}
	if turn.Reason == "" {
		turn.Reason = "explicit"
	}
	o.lab.finish(o.start, s.ID, backend, turn.Reason)
	s.RecordCacheRoute(turn)
	span.SetAttributes(attribute.String("elida.backend", backend), attribute.String("elida.route_reason", turn.Reason), attribute.Float64("elida.affinity_score", turn.Affinity), attribute.Int64("elida.prompt_tokens", turn.PromptTokens))
	if turn.TTFT != nil {
		span.SetAttributes(attribute.Int64("elida.ttft_ms", *turn.TTFT))
	}
	if turn.CachedPromptTokens != nil {
		span.SetAttributes(attribute.Int64("elida.cached_prompt_tokens", *turn.CachedPromptTokens))
	}
}
