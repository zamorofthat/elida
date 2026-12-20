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
	servers := map[string]*httptest.Server{"a": a, "b": b}
	rt := newE2EFailoverRouter(t, cfg.Backends, servers)
	store := session.NewMemoryStore()
	p, err := New(cfg, store, session.NewManager(store, time.Minute), WithRouter(rt))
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
