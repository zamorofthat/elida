package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
)

func TestKVSlowTurnRefreshesLoad(t *testing.T) {
	var depth atomic.Int32
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "vllm:num_requests_waiting %d\nvllm:kv_cache_usage_perc 0.25\n", depth.Load())
	}))
	defer metrics.Close()
	p, _, _ := kvFixture(t, func(c *config.Config) {
		c.KV.MetricsInterval = 20 * time.Millisecond
		a := c.Backends["a"]
		a.MetricsURL = metrics.URL
		c.Backends["a"] = a
	})
	defer p.StopKV()
	// Keep one foreground request outstanding while the queue changes.
	base, _ := p.router.GetBackend("a")
	s := session.NewSession("slow", "a", "")
	turn := func() *kvRoute { return p.chooseKV(kvRequest("slow"), s, base, nil, "x", "tenant") }
	// Start on A even if its first usage sample arrives before selection.
	p.kv.active["b"] = 1
	first := turn()
	p.kv.active["b"] = 0
	if first.backend != base {
		t.Fatal("fixture failed to start on A")
	}
	waitQueue := func(want float64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.kv.Lock()
			m := p.kv.load["a"]
			p.kv.Unlock()
			if m.queue == want && time.Now().Before(m.expires) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no fresh queue=%g without new traffic, last sample %+v", want, m)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitQueue(0)
	depth.Store(8)
	waitQueue(8)
	first.finish(base, 200)
	first.release()
	second := turn()
	defer second.release()
	if second.backend.Name != "b" || second.reason != "spill" {
		t.Fatalf("got %s on %s", second.reason, second.backend.Name)
	}
	depth.Store(0)
	waitQueue(0)
}

func TestKVScrapeShutdown(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer metrics.Close()
	p, _, _ := kvFixture(t, func(c *config.Config) {
		a := c.Backends["a"]
		a.MetricsURL = metrics.URL
		c.Backends["a"] = a
	})
	defer p.StopKV()
	serve(p, kvRequest("s"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("scrape never started")
	}
	p.StopKV()
	select {
	case <-canceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("StopKV left scrape running")
	}
}

func TestKVExplicitLoadSpillsAndReleases(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Session-ID") == "background" {
			close(started)
			<-resume
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIReply))
	}))
	defer server.Close()
	p, _, b := kvFixture(t, func(c *config.Config) {
		a := c.Backends["a"]
		a.URL = server.URL
		c.Backends["a"] = a
		c.KV.SpillQueueDepth = 1
	})
	defer p.StopKV()
	serve(p, kvRequest("foreground"))
	done := make(chan int, 1)
	go func() {
		req := kvRequest("background")
		req.Header.Set("X-Backend", "a")
		done <- serve(p, req).Code
	}()
	select {
	case <-started:
	case code := <-done:
		t.Fatalf("explicit request unexpectedly completed: %d", code)
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("explicit request never reached A")
	}
	w := serve(p, kvRequest("foreground"))
	close(resume)
	if code := <-done; code != 200 || w.Code != 200 || len(b()) != 1 {
		t.Fatalf("explicit=%d foreground=%d requests on B=%d", code, w.Code, len(b()))
	}
	if p.kv.active["a"] != 0 {
		t.Fatal("explicit load was not released")
	}
}

func sharedPrefixFixture(t *testing.T) (*Proxy, func(string) *kvRoute) {
	t.Helper()
	edit := isolated(t, "tenant")
	p, _, _ := kvFixture(t, func(c *config.Config) {
		edit(c)
		c.KV.Levels = []string{"session", "prefix"}
		c.KV.SpillQueueDepth = 16
	})
	t.Cleanup(p.StopKV)
	base, _ := p.router.GetBackend("a")
	body := []byte(`{"messages":[{"content":"shared"}]}`)
	turn := func(id string) *kvRoute {
		return p.chooseKV(kvRequest(id), session.NewSession(id, "a", ""), base, body, "x", "tenant")
	}
	return p, turn
}

func TestKVSharedPrefixBalancesWarmReplicas(t *testing.T) {
	p, turn := sharedPrefixFixture(t)
	// Both replicas finish the same prompt. B finishes last.
	a, b := turn("a"), turn("b")
	if a.backend.Name != "a" || b.backend.Name != "b" {
		t.Fatal("cold pair did not split")
	}
	for _, r := range []*kvRoute{a, b} {
		r.finish(r.backend, 200)
		r.release()
	}
	counts := map[string]int{}
	for i := range 25 {
		var batch []*kvRoute
		for j := range 4 {
			r := turn(fmt.Sprintf("%d/%d", i, j))
			if r.reason != "prefix" {
				t.Fatalf("warm turn routed by %s", r.reason)
			}
			counts[r.backend.Name]++
			batch = append(batch, r)
		}
		for _, r := range batch {
			r.finish(r.backend, 200)
			r.release()
		}
	}
	if counts["a"] != 50 || counts["b"] != 50 {
		t.Fatalf("100 new sessions with four workers split %v", counts)
	}
	p.kv.epoch["b"]++
	after := turn("reset")
	defer after.release()
	if after.backend.Name != "a" || after.reason != "prefix" {
		t.Fatal("reset of B lost A's prefix")
	}
}

func TestKVSharedPrefixSeedsIdleReplica(t *testing.T) {
	p, turn := sharedPrefixFixture(t)
	base, _ := p.router.GetBackend("a")
	seed := turn("seed")
	seed.finish(base, 200)
	seed.release()
	first := turn("first")
	defer first.release()
	second := turn("second")
	defer second.release()
	if first.backend != base || first.reason != "prefix" || second.backend.Name != "b" || second.reason != "load" {
		t.Fatalf("warm and idle replicas got %s/%s then %s/%s", first.backend.Name, first.reason, second.backend.Name, second.reason)
	}
}

func TestKVSharedPrefixAllBusy(t *testing.T) {
	edit := isolated(t, "tenant")
	p, _, _ := kvFixture(t, func(c *config.Config) { edit(c); c.KV.Levels = []string{"prefix"} })
	defer p.StopKV()
	base, _ := p.router.GetBackend("a")
	body := []byte(`{"messages":[{"content":"shared"}]}`)
	s := session.NewSession("s", "a", "")
	turn := func() *kvRoute { return p.chooseKV(kvRequest("s"), s, base, body, "x", "tenant") }
	a, b := turn(), turn()
	for _, r := range []*kvRoute{a, b} {
		r.finish(r.backend, 200)
		r.release()
	}
	p.kv.active["a"], p.kv.active["b"] = 2, 3
	for range 32 {
		selected := turn()
		selected.release()
		if selected.backend != base || selected.reason != "load" || selected.affinity != 0 {
			t.Fatalf("all warm replicas busy, got %s/%s/%v", selected.backend.Name, selected.reason, selected.affinity)
		}
	}
}
