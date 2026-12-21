package proxy

import (
	"strings"
	"testing"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
)

// Measure model selection, KV scoring and recording on a 40-message conversation.
// Exclude transport and backend time so the routing cost is visible.
func BenchmarkKVTurn(b *testing.B) {
	cfg := &config.Config{Backends: map[string]config.BackendConfig{
		"a": {Type: "openai", URL: "http://localhost:18000", Default: true, KVGroup: "g", Models: []string{"x"}},
		"b": {Type: "openai", URL: "http://localhost:18001", KVGroup: "g", Models: []string{"x"}},
	}}
	rt, err := router.NewRouter(cfg.Backends, config.RoutingConfig{Methods: []string{"model", "default"}})
	if err != nil {
		b.Fatal(err)
	}
	body := []byte(`{"model":"x","messages":[` + strings.Repeat(`{"role":"user","content":"`+strings.Repeat("word ", 80)+`"},`, 39) + `{"role":"user","content":"end"}]}`)
	req := kvRequest("session")
	s := session.NewSession("session", "a", "")
	for _, levels := range [][]string{{"session"}, {"session", "prefix"}} {
		b.Run(strings.Join(levels, "+"), func(b *testing.B) {
			p := &Proxy{config: cfg, router: rt, kv: newKV(config.KVConfig{Levels: levels})}
			b.ReportAllocs()
			for b.Loop() {
				base, model, err := rt.SelectWithModel(req, body)
				if err != nil {
					b.Fatal(err)
				}
				r := p.chooseKV(req, s, base, body, model, "tenant")
				target := requestTarget{backend: r.backend, routed: r.backend, model: model}
				if target.model != "x" {
					b.Fatal("missing model")
				}
				r.finish(target.backend, 200)
				r.release()
			}
		})
	}
}
