package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
)

func kvFixture(t *testing.T, edit func(*config.Config), options ...ProxyOption) (*Proxy, func() []sentRequest, func() []sentRequest) {
	t.Helper()
	a, sa := replyingBackend(t, 200, "application/json", openAIReply)
	b, sb := replyingBackend(t, 200, "application/json", openAIReply)
	cfg := &config.Config{
		Session: config.SessionConfig{Header: "X-Session-ID", GenerateIfMissing: true},
		KV:      config.KVConfig{Enabled: true, SpillQueueDepth: 2},
		Backends: map[string]config.BackendConfig{
			"a": {URL: a.URL, Type: "openai", Default: true, Models: []string{"x"}, KVGroup: "replicas"},
			"b": {URL: b.URL, Type: "openai", Models: []string{"x"}, KVGroup: "replicas"}},
	}
	if edit != nil {
		edit(cfg)
	}
	cfg.Routing.Methods = []string{"header", "model", "default"}
	store := session.NewMemoryStore()
	p, err := New(cfg, store, session.NewManager(store, time.Minute), options...)
	if err != nil {
		t.Fatal(err)
	}
	return p, sa, sb
}
func kvRequest(id string) *http.Request {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"x","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", id)
	return req
}
func TestKVSpillAndAffinity(t *testing.T) {
	p, a, b := kvFixture(t, nil)
	for i := 0; i < 2; i++ {
		if w := serve(p, kvRequest("s")); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	if len(a()) != 2 {
		t.Fatal("expected stable route")
	}
	p.kv.active["a"] = 2
	serve(p, kvRequest("s"))
	p.kv.active["a"] = 0
	serve(p, kvRequest("s"))
	if len(b()) != 2 {
		t.Fatal("expected spill and new affinity")
	}
	req := kvRequest("s")
	req.Header.Set("X-Backend", "a")
	serve(p, req)
	if len(a()) != 3 {
		t.Fatal("explicit route lost")
	}
}

func TestKVLoad(t *testing.T) {
	srv, _ := replyingBackend(t, 200, "text/plain", "vllm:num_requests_waiting{model_name=\"x y\"} 17\nvllm:kv_cache_usage_perc 0.75\n")
	if q, u, ok := readLoad(t.Context(), srv.URL); !ok || q != 17 || u != .75 {
		t.Fatalf("sample %v %v %v", q, u, ok)
	}
}

func TestKVPrefixDomain(t *testing.T) {
	edit := isolated(t, "zone")
	p, a, b := kvFixture(t, func(c *config.Config) { edit(c); c.KV.Levels = []string{"session", "prefix"} })
	p.kv.active["a"] = 2
	serve(p, saltedRequest("a", "s"))
	p.kv.active["a"] = 0
	serve(p, saltedRequest("a", "new"))
	serve(p, saltedRequest("b", "s"))
	if len(b()) != 2 || len(a()) != 1 {
		t.Fatalf("expected same-zone prefix on b, isolated cold request on a, got %d/%d", len(a()), len(b()))
	}
	p.kv.epoch["b"]++
	serve(p, saltedRequest("a", "new"))
	if len(a()) != 2 {
		t.Fatal("backend reset retained affinity")
	}
}
func TestKVSpillRefreshesPrefixOnlyOnSuccess(t *testing.T) {
	for _, status := range []int{200, 503} {
		edit := isolated(t, "tenant")
		p, _, _ := kvFixture(t, func(c *config.Config) {
			edit(c)
			c.KV.Levels = []string{"session", "prefix"}
		})
		base, _ := p.router.GetBackend("a")
		body := []byte(`{"messages":[{"content":"hello"}]}`)
		s := session.NewSession("s", "a", "")
		first := p.chooseKV(kvRequest("s"), s, base, body, "x", "domain")
		first.finish(first.backend, 200)
		first.release()
		p.kv.active["a"] = 2
		moved := p.chooseKV(kvRequest("s"), s, base, body, "x", "domain")
		if moved.backend.Name != "b" || moved.reason != "spill" {
			t.Fatalf("expected spill, got %s/%s", moved.backend.Name, moved.reason)
		}
		moved.finish(moved.backend, status)
		moved.release()
		p.kv.active["a"] = 0
		next := p.chooseKV(kvRequest("new"), session.NewSession("new", "a", ""), base, body, "x", "domain")
		next.release()
		want := "a"
		if status == 200 {
			want = "b"
		}
		if next.backend.Name != want || next.reason != "prefix" {
			t.Fatalf("after %d got %s/%s, want prefix on %s", status, next.backend.Name, next.reason, want)
		}
	}
}

func TestKVFilteredHintsFallBackToEligiblePrefix(t *testing.T) {
	edit := isolated(t, "tenant")
	p, _, _ := kvFixture(t, func(c *config.Config) {
		edit(c)
		c.KV.Levels = []string{"session", "prefix"}
	})
	base, _ := p.router.GetBackend("a")
	s := session.NewSession("s", "a", "")
	body := []byte(`{"messages":[{"content":"one"},{"content":"two"}]}`)
	first := p.chooseKV(kvRequest("s"), s, base, body, "x", "domain")
	first.release()
	p.kv.remember(kvKey{first.prefix[0], "a"}, "a", 1)
	p.kv.remember(kvKey{first.prefix[1], "b"}, "b", 1)
	p.kv.remember(first.key, "b", 1)
	b, _ := p.router.GetBackend("b")
	b.ContextWindow = 1
	next := p.chooseKV(kvRequest("s"), s, base, body, "x", "domain")
	defer next.release()
	if next.backend != base || next.reason != "prefix" || next.affinity != .4 {
		t.Fatalf("expected shorter eligible prefix, got %s/%s/%v", next.backend.Name, next.reason, next.affinity)
	}
}

func TestKVNoSpillWithoutMove(t *testing.T) {
	p, _, _ := kvFixture(t, nil)
	serve(p, kvRequest("s"))
	p.kv.active["a"] = 2
	p.kv.active["b"] = 3
	serve(p, kvRequest("s"))
	routes := p.manager.ListAll()[0].Snapshot().CacheByBackend["a"].Routes
	if len(routes) != 2 || routes[1].Reason != "load" {
		t.Fatalf("expected load selection on same replica, got %+v", routes)
	}
}

func TestKVPrefixBounds(t *testing.T) {
	k := newKV(config.KVConfig{MaxEntries: 2, FingerprintMessages: 3})
	keys := k.prefixes("domain", "group", "model", []byte(`{"messages":[{"content":"one"},{"content":"two"},{"content":"three"}]}`))
	fork := k.prefixes("domain", "group", "model", []byte(`{"messages":[{"content":"one"},{"content":"branch"}]}`))
	if len(keys) != 3 || len(fork) != 2 || keys[0] != fork[0] || keys[1] == fork[1] {
		t.Fatal("prefix chain lost fork boundary")
	}
	for _, key := range keys {
		k.remember(kvKey{key, "a"}, "a", 1)
	}
	if k.lookup(kvKey{keys[0], "a"}).backend != "" || len(k.hints) != 2 {
		t.Fatal("index cap")
	}
}

func TestKVRouteHistory(t *testing.T) {
	p, _, _ := kvFixture(t, nil)
	for range 2 {
		serve(p, kvRequest("s"))
	}
	c := p.manager.ListAll()[0].Snapshot().CacheByBackend["a"]
	if len(c.Routes) != 2 || c.Routes[0].Reason != "load" || c.Routes[1].Reason != "session" || c.Routes[1].PromptTokens != 120 || c.Routes[1].CachedPromptTokens != nil || c.Routes[0].TTFT != nil {
		t.Fatalf("history: %+v", c)
	}
}
func TestKVFirstText(t *testing.T) {
	rec := &kvObservation{start: time.Now().Add(-time.Second)}
	rec.observe([]byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"cho"))
	if rec.turn.TTFT != nil {
		t.Fatal("role counted as text")
	}
	rec.observe([]byte("ices\":[{\"delta\":{\"content\":\"hi\"}}]}\n"))
	if rec.turn.TTFT == nil || *rec.turn.TTFT < 1000 {
		t.Fatal("missing split first text")
	}
}

func TestKVImplicitGroupSession(t *testing.T) {
	p, _, _ := kvFixture(t, isolated(t, "tenant"))
	for _, name := range []string{"a", "b"} {
		req := saltedRequest("a", "")
		req.Header.Set("X-Backend", name)
		if w := serve(p, req); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	if n := len(p.manager.ListAll()); n != 1 {
		t.Fatalf("%d sessions for one group", n)
	}
}
func TestKVLateCompletion(t *testing.T) {
	p, _, _ := kvFixture(t, nil)
	s := session.NewSession("s", "a", "")
	base, _ := p.router.GetBackend("a")
	pick := func() *kvRoute { return p.chooseKV(kvRequest("s"), s, base, []byte(`{"model":"x"}`), "x", "") }
	early, later := pick(), pick()
	if early.backend == later.backend {
		t.Fatal("fixture did not split overlapping requests")
	}
	later.finish(later.backend, 200)
	later.release()
	early.finish(early.backend, 200)
	early.release()
	next := pick()
	defer next.release()
	if next.backend != later.backend || next.reason != "session" {
		t.Fatalf("late turn reset affinity to %s", next.backend.Name)
	}
}
func TestKVTemporaryFailure(t *testing.T) {
	down, bad := replyingBackend(t, 503, "application/json", `{}`)
	p, _, good := kvFixture(t, nil)
	a, _ := p.router.GetBackend("a")
	a.URL, _ = url.Parse(down.URL)
	for range 4 {
		serve(p, kvRequest("s"))
	}
	if len(bad()) != 1 || len(good()) != 3 {
		t.Fatalf("bad=%d good=%d", len(bad()), len(good()))
	}
}

func TestKVRecoveryProbe(t *testing.T) {
	p, _, _ := kvFixture(t, nil)
	s := session.NewSession("s", "a", "")
	a, _ := p.router.GetBackend("a")
	pick := func() *kvRoute { return p.chooseKV(kvRequest("s"), s, a, []byte(`{"model":"x"}`), "x", "") }
	p.kv.failed("a")
	p.kv.failed("b")
	if pick().backend != nil {
		t.Fatal("no replicas should be available")
	}
	p.kv.retryAfter["a"] = time.Now().Add(-time.Second)
	probe := pick()
	if probe.backend != a || pick().backend != nil {
		t.Fatal("recovery probe was not exclusive")
	}
	probe.finish(a, 200)
	probe.release()
	next := pick()
	if next.backend != a || next.probe || next.reason != "session" {
		t.Fatal("healthy replica did not rejoin")
	}
	next.release()
}

func TestKVImplicitIPSession(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		p, _, _ := kvFixture(t, func(cfg *config.Config) { cfg.KV.Enabled = enabled })
		for _, name := range []string{"a", "b"} {
			req := kvRequest("")
			req.Header.Set("X-Backend", name)
			if w := serve(p, req); w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
		want := 2
		if enabled {
			want = 1
		}
		if n := len(p.manager.ListAll()); n != want {
			t.Fatalf("enabled=%v got %d implicit sessions, want %d", enabled, n, want)
		}
	}
}

func TestKVPressureRefresh(t *testing.T) {
	srv, _ := replyingBackend(t, 200, "text/plain", "# HELP metrics\nvllm:num_requests_waiting NaN\nvllm:kv_cache_usage_perc{}\nvllm:num_requests_waiting 7\nvllm:kv_cache_usage_perc 0.75\n")
	k := newKV(config.KVConfig{MetricsInterval: time.Minute})
	k.active["a"] = 3
	sample := func() (float64, float64) {
		k.Lock()
		defer k.Unlock()
		return k.pressure("a", srv.URL)
	}
	if q, u := sample(); q != 3 || u != .5 {
		t.Fatalf("cold pressure %v %v", q, u)
	}
	k.startMetrics(map[string]config.BackendConfig{"a": {KVGroup: "replicas", MetricsURL: srv.URL}})
	defer k.stopMetrics()
	deadline := time.Now().Add(3 * time.Second)
	for {
		q, u := sample()
		if q == 7 && u == .75 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing sample %v %v", q, u)
		}
		time.Sleep(time.Millisecond)
	}
	k.Lock()
	k.active["a"] = 9
	k.Unlock()
	if q, u := sample(); q != 9 || u != .75 {
		t.Fatalf("local load ignored %v %v", q, u)
	}
	k.Lock()
	m := k.load["a"]
	m.expires = time.Now().Add(-time.Second)
	k.load["a"] = m
	k.Unlock()
	if q, u := sample(); q != 9 || u != .5 {
		t.Fatalf("stale pressure %v %v", q, u)
	}
	unavailable, _ := replyingBackend(t, 503, "text/plain", "unavailable")
	for _, endpoint := range []string{":invalid", "unsupported://metrics", unavailable.URL} {
		if _, _, ok := readLoad(t.Context(), endpoint); ok {
			t.Fatal("invalid metrics accepted")
		}
	}
}

func TestKVAgreementReplicaEligibility(t *testing.T) {
	for _, approved := range []bool{false, true} {
		edit := isolated(t, "tenant")
		p, a, b := kvFixture(t, func(c *config.Config) {
			edit(c)
			c.Session.Agreement.Mode = "enforce"
			replica := c.Backends["b"]
			replica.APIKey = "backend-key"
			c.Backends["b"] = replica
			if approved {
				c.Session.Agreement.FallbackModels = map[string]map[string]string{"alice": {"b": "x"}}
			}
		})
		p.kv.active["a"] = 2
		w := serve(p, saltedRequest("a", "session"))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		if approved {
			if len(a()) != 0 || len(b()) != 1 {
				t.Fatal("approved replica did not take load")
			}
			saltOf(t, b()[0])
		} else {
			if len(a()) != 1 || len(b()) != 0 {
				t.Fatal("unapproved replica received request")
			}
			saltOf(t, a()[0])
			p.kv.failed("a")
			if !p.kv.unavailable("a") {
				t.Fatal("missing cooldown")
			}
			if w := serve(p, saltedRequest("a", "session")); w.Code != 503 || len(a()) != 1 || len(b()) != 0 {
				t.Fatalf("expected no eligible replica, got %d", w.Code)
			}
		}
	}
}

func TestKVIsolatedLocalResponses(t *testing.T) {
	p, a, b := kvFixture(t, isolated(t, "session"))
	req := saltedRequest("a", "")
	if w := serve(p, req); w.Code != 403 {
		t.Fatalf("missing identity: %d", w.Code)
	}
	req = saltedRequest("a", "s")
	req.Method, req.URL.Path = "GET", "/v1/models"
	if w := serve(p, req); w.Code != 200 {
		t.Fatalf("model list: %d", w.Code)
	}
	req = saltedRequest("a", "s")
	req.Body = http.NoBody
	if w := serve(p, req); w.Code != 400 {
		t.Fatalf("missing body: %d", w.Code)
	}
	if len(a())+len(b()) != 0 {
		t.Fatal("local response reached a replica")
	}
}

func TestKVRefreshPreservesNewestHintAndLRU(t *testing.T) {
	k := newKV(config.KVConfig{MaxEntries: 2})
	a, b, c := kvKey{digest: [32]byte{1}}, kvKey{digest: [32]byte{2}}, kvKey{digest: [32]byte{3}}
	k.remember(a, "first", 1)
	k.remember(b, "first", 2)
	k.epoch["second"]++
	k.remember(a, "second", 4)
	k.remember(a, "first", 3)
	k.remember(c, "third", 5)
	if k.lookup(a).backend != "second" || k.lookup(b).backend != "" || k.lookup(c).backend != "third" {
		t.Fatal("refresh lost generation, replica epoch or eviction order")
	}
}
