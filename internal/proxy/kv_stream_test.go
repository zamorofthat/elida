package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"elida/internal/config"
	"elida/internal/policy"
)

// A client can act on bytes as soon as Write sends them, before Flush or
// ServeHTTP returns. Start the next turn at that boundary without sleeps.
type kvClientWriter struct {
	*httptest.ResponseRecorder
	onWrite func(string)
}

func (w *kvClientWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	w.onWrite(w.Body.String())
	return n, err
}

func TestKVNextTurnAtStreamDone(t *testing.T) {
	const first = "data: {\"choices\":[{\"delta\":{\"content\":\"data: [DONE]\"}}]}\n\ndata: [DO"
	const last = "NE]\r\n\r\n"
	for _, mode := range []string{"direct", "chunked", "buffered"} {
		t.Run(mode, func(t *testing.T) {
			p, _, _ := kvFixture(t, func(c *config.Config) {
				isolated(t, "tenant")(c)
				c.KV.Levels = []string{"session", "prefix"}
				c.KV.SpillQueueDepth = 1
				c.Policy.Streaming.Mode = mode
			})
			defer p.StopKV()
			if mode != "direct" {
				p.policy = policy.NewEngine(continuityRule("blocked_marker"))
			}
			for name, b := range p.router.Backends() {
				b.Transport.RegisterProtocol("http", burstTransport(func(req *http.Request) (*http.Response, error) {
					_ = req.Body.Close()
					return &http.Response{
						StatusCode: http.StatusOK, Request: req,
						Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Test-Replica": {name}},
						Body:   io.NopCloser(io.MultiReader(strings.NewReader(first), strings.NewReader(last))),
					}, nil
				}))
			}
			// Start on B so a cold tie after release would pick A.
			p.kv.active["a"] = 1
			streamRequest := func() *http.Request {
				req := saltedRequest("a", "s")
				req.Header.Set("Accept", "text/event-stream")
				return req
			}
			var followed, partial bool
			w := &kvClientWriter{ResponseRecorder: httptest.NewRecorder()}
			w.onWrite = func(body string) {
				if body == first {
					partial = true
					if len(p.kv.hints) != 0 || p.kv.active["b"] != 1 {
						t.Error("published affinity on text or a partial marker")
					}
				}
				if body != first+last || followed {
					return
				}
				followed = true
				p.kv.active["a"] = 0
				if len(p.kv.hints) != 2 || p.kv.active["b"] != 0 {
					t.Errorf("at [DONE] got %d hints and %d active on B, want both hints and no active request", len(p.kv.hints), p.kv.active["b"])
				}
				next := serve(p, streamRequest())
				if got := next.Header().Get("X-Test-Replica"); got != "b" {
					t.Errorf("immediate follow-up went to %q, want warm B", got)
				}
			}
			p.ServeHTTP(w, streamRequest())
			if w.Code != 200 || w.Header().Get("X-Test-Replica") != "b" || !followed || partial != (mode != "buffered") {
				t.Fatalf("unexpected stream: %d %v %q", w.Code, w.Header(), w.Body.String())
			}
			if p.kv.active["a"] != 0 || p.kv.active["b"] != 0 {
				t.Errorf("unbalanced reservations after completion: %v", p.kv.active)
			}
		})
	}
}

// A terminal marker must still pass the normal status, epoch and policy checks.
func TestKVStreamDoneDoesNotWarmRejectedRoute(t *testing.T) {
	for _, scenario := range []string{"error", "reset", "blocked"} {
		t.Run(scenario, func(t *testing.T) {
			p, _, _ := kvFixture(t, nil)
			defer p.StopKV()
			status, want := http.StatusOK, http.StatusOK
			switch scenario {
			case "error":
				status, want = http.StatusBadRequest, http.StatusBadRequest
			case "blocked":
				p.policy = policy.NewEngine(continuityRule("blocked_marker"))
				p.config.Policy.Streaming.Mode = "buffered"
				want = http.StatusForbidden
			}
			a, _ := p.router.GetBackend("a")
			a.Transport.RegisterProtocol("http", burstTransport(func(req *http.Request) (*http.Response, error) {
				_ = req.Body.Close()
				if scenario == "reset" {
					p.kv.failed(a.Name)
				}
				return &http.Response{
					StatusCode: status, Request: req,
					Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body:   io.NopCloser(strings.NewReader("data: blocked_marker\n\ndata: [DONE]\n\n")),
				}, nil
			}))
			req := kvRequest("failed")
			req.Header.Set("Accept", "text/event-stream")
			w := serve(p, req)
			if w.Code != want || len(p.kv.hints) != 0 || p.kv.active["a"] != 0 {
				t.Fatalf("status=%d, hints=%d, active=%v", w.Code, len(p.kv.hints), p.kv.active)
			}
		})
	}
}
