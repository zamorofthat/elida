package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
)

// No HTTP servers or sleeps on the wall clock. A response-paced batch can
// release several slots on the same replica, then immediately refill them.
func burstProxy(t *testing.T) *Proxy {
	t.Helper()
	cfg := &config.Config{Backends: map[string]config.BackendConfig{}}
	for _, name := range []string{"a", "b"} {
		cfg.Backends[name] = config.BackendConfig{Type: "openai", URL: "http://localhost:18000", Default: name == "a", KVGroup: "g", Models: []string{"x"}}
	}
	rt, err := router.NewRouter(cfg.Backends, config.RoutingConfig{Methods: []string{"model", "default"}})
	if err != nil {
		t.Fatal(err)
	}
	return &Proxy{config: cfg, router: rt, kv: newKV(config.KVConfig{Levels: []string{"session", "prefix"}})}
}

func TestKVResponsePacedBurst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Proxy)
		want  string
	}{
		{"headroom", func(*Proxy) {}, "b"},
		{"equal depth", func(p *Proxy) { p.kv.active["b"] = 3 }, "a"},
		{"one free slot", func(p *Proxy) { p.kv.active["b"] = 2 }, "a"},
		{"near threshold", func(p *Proxy) {
			p.kv.active["a"], p.kv.active["b"] = 15, 14
		}, "a"},
		{"usage consumes projected advantage", func(p *Proxy) {
			b := p.config.Backends["b"]
			b.MetricsURL = "http://localhost/metrics"
			p.config.Backends["b"] = b
			p.kv.load["b"] = kvLoad{expires: time.Now().Add(time.Minute), usage: .25}
		}, "a"},
		{"spaced", func(*Proxy) { time.Sleep(5 * time.Millisecond) }, "a"},
		{"sticky only", func(p *Proxy) { p.kv.cfg.Levels = []string{"session"} }, "a"},
		{"peer is busier", func(p *Proxy) { p.kv.active["b"] = 4 }, "a"},
		{"peer has a waiting queue", func(p *Proxy) {
			b := p.config.Backends["b"]
			b.MetricsURL = "http://localhost/metrics"
			p.config.Backends["b"] = b
			p.kv.load["b"] = kvLoad{expires: time.Now().Add(time.Minute), queue: 5}
		}, "a"},
		{"peer has higher KV usage", func(p *Proxy) {
			b := p.config.Backends["b"]
			b.MetricsURL = "http://localhost/metrics"
			p.config.Backends["b"] = b
			p.kv.load["b"] = kvLoad{expires: time.Now().Add(time.Minute), usage: .90}
		}, "a"},
		{"peer filtered by context", func(p *Proxy) {
			b, _ := p.router.GetBackend("b")
			b.ContextWindow = 1
		}, "a"},
		{"busy peer", func(p *Proxy) { p.kv.active["b"] = 16 }, "a"},
		{"cooldown", func(p *Proxy) { p.kv.failed("b") }, "a"},
		{"recovering", func(p *Proxy) { p.kv.retryAfter["b"] = time.Now().Add(-time.Second) }, "a"},
		{"queue weight disabled", func(p *Proxy) { p.kv.cfg.Weights.Queue = 0 }, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := burstProxy(t)
				base, _ := p.router.GetBackend("a")
				body := []byte(`{"messages":[{"content":"shared"}]}`)
				turn := func(s *session.Session) *kvRoute { return p.chooseKV(kvRequest(s.ID), s, base, body, "x", "tenant") }
				sessions := make([]*session.Session, 4)
				for i := range sessions {
					s := session.NewSession(fmt.Sprint(i), "a", "")
					sessions[i] = s
					seed := turn(s)
					if seed.backend != base {
						t.Fatal("expected a shared warm replica")
					}
					seed.finish(base, 200)
					seed.release()
				}
				time.Sleep(time.Second)
				// One older decode leaves B quieter even after a spill.
				p.kv.active["b"] = 1
				for _, s := range sessions[:3] {
					r := turn(s)
					defer r.release()
					if r.backend != base || r.reason != "session" {
						t.Fatalf("premature move: %s/%s", r.backend.Name, r.reason)
					}
				}
				tc.setup(p)
				r := turn(sessions[3])
				if r.backend.Name != tc.want {
					t.Fatalf("warm burst went to %s (%s), want %s", r.backend.Name, r.reason, tc.want)
				}
				if tc.want == "b" && (r.reason != "spill" || r.affinity != 0 || len(r.prefix) == 0) {
					t.Fatalf("missing burst spill evidence: %+v", r)
				}
				r.finish(r.backend, 200)
				r.release()
				time.Sleep(time.Second)
				next := turn(sessions[3])
				defer next.release()
				if next.backend.Name != tc.want || next.reason != "session" {
					t.Fatalf("successful turn lost pin: %s/%s", next.backend.Name, next.reason)
				}
			})
		})
	}
}

func TestKVConcurrentBurstsAndRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := burstProxy(t)
		k := p.kv
		options := p.router.Backends()
		peers := []*router.Backend{options["a"], options["b"]}
		// Keep five live on A so B qualifies on load even with three
		// active turns. Its own burst should be the only thing blocking it.
		for range 2 {
			defer k.trackExplicit("a")()
		}
		// All start together. Releasing an older request must preserve
		// the latest three reservations.
		oldest := k.trackExplicit("a")
		for range 3 {
			defer k.trackExplicit("a")()
		}
		oldest()
		if p.burstPeer("a", peers) != options["b"] {
			t.Fatal("late release hid live burst")
		}
		for range 2 {
			defer k.trackExplicit("b")()
		}
		release := k.trackExplicit("b")
		if p.burstPeer("a", peers) != nil {
			t.Fatal("moved onto another burst")
		}
		release()
		if p.burstPeer("a", peers) != options["b"] {
			t.Fatal("finished explicit turn still consuming capacity")
		}
	})
}

type burstTransport func(*http.Request) (*http.Response, error)

func (f burstTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Exercise the full handler with three overlapping explicit requests. Using
// an in-memory transport keeps the short admission window deterministic.
func TestKVBurstSpillThroughProxy(t *testing.T) {
	edit := isolated(t, "zone")
	p, _, _ := kvFixture(t, func(c *config.Config) {
		edit(c)
		c.KV.Levels = []string{"session", "prefix"}
		c.KV.SpillQueueDepth = 16
	})
	defer p.StopKV()
	synctest.Test(t, func(t *testing.T) {
		resume := make(chan struct{})
		defer func() {
			if resume != nil {
				close(resume)
			}
		}()
		seen := make(chan sentRequest, 6)
		for name, b := range p.router.Backends() {
			b.Transport.RegisterProtocol("http", burstTransport(func(req *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				seen <- sentRequest{body: string(raw)}
				if strings.Contains(req.Header.Get("X-Session-ID"), "background") {
					<-resume
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "X-Test-Replica": {name}}, Body: io.NopCloser(strings.NewReader(openAIReply))}, nil
			}))
		}
		send := func(want string) {
			w := serve(p, saltedRequest("a", "foreground"))
			if w.Code != 200 || w.Header().Get("X-Test-Replica") != want {
				t.Fatalf("want %s, got %d %v", want, w.Code, w.Header())
			}
		}
		send("a")
		first := saltOf(t, <-seen)
		done := make(chan int, 3)
		for i := range 3 {
			go func() {
				req := saltedRequest("b", fmt.Sprintf("background%d", i))
				req.Header.Set("X-Backend", "a")
				done <- serve(p, req).Code
			}()
		}
		synctest.Wait()
		for range 3 {
			if saltOf(t, <-seen) == first {
				t.Fatal("zone salt reused")
			}
		}
		send("b")
		close(resume)
		resume = nil
		for range 3 {
			if <-done != 200 {
				t.Fatal("explicit request failed")
			}
		}
		send("b")
		for range 2 {
			if saltOf(t, <-seen) != first {
				t.Fatal("zone salt changed after spill")
			}
		}
		for _, n := range p.kv.active {
			if n != 0 {
				t.Fatal("unreleased load")
			}
		}
	})
}
