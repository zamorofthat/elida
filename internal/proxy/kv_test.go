package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
)

func kvFixture(t *testing.T, edit func(*config.Config)) (*Proxy, func() []sentRequest, func() []sentRequest) {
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
	p, err := New(cfg, store, session.NewManager(store, time.Minute))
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
	if q, u, ok := readLoad(srv.URL); !ok || q != 17 || u != .75 {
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
func TestKVPrefixBounds(t *testing.T) {
	k := newKV(config.KVConfig{MaxEntries: 2, FingerprintMessages: 3})
	keys := k.prefixes("domain", "group", "model", []byte(`{"messages":[{"content":"one"},{"content":"two"},{"content":"three"}]}`))
	fork := k.prefixes("domain", "group", "model", []byte(`{"messages":[{"content":"one"},{"content":"branch"}]}`))
	if len(keys) != 3 || len(fork) != 2 || keys[0] != fork[0] || keys[1] == fork[1] {
		t.Fatal("prefix chain lost fork boundary")
	}
	for _, key := range keys {
		k.remember(key, "a")
	}
	if k.lookup(keys[0]) != "" || len(k.hints) != 2 {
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
