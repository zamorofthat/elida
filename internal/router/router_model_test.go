package router

import (
	"testing"

	"elida/internal/config"
)

func TestRouterBackendCarriesModel(t *testing.T) {
	r, err := NewRouter(map[string]config.BackendConfig{
		"nemo": {URL: "http://127.0.0.1:1", Type: "openai", Model: "nvidia/llama-3.3-nemotron-super-49b-v1", Default: true},
	}, config.RoutingConfig{Methods: []string{"default"}})
	if err != nil {
		t.Fatal(err)
	}
	b, ok := r.GetBackend("nemo")
	if !ok || b.Model != "nvidia/llama-3.3-nemotron-super-49b-v1" {
		t.Fatalf("router backend lost the model field: %+v", b)
	}
}

func TestModelMatchStableWithinKVGroup(t *testing.T) {
	for _, tc := range []struct{ fallback, want string }{{"z", "z"}, {"other", "a"}} {
		backends := map[string]config.BackendConfig{}
		for _, name := range []string{"a", "b", "z", "other"} {
			b := config.BackendConfig{URL: "http://localhost", Type: "openai", Default: name == tc.fallback}
			if name != "other" {
				b.Models = []string{"x"}
				b.KVGroup = "replicas"
			}
			backends[name] = b
		}
		r, err := NewRouter(backends, config.RoutingConfig{})
		if err != nil {
			t.Fatal(err)
		}
		for range 100 {
			b := r.matchByModel([]byte(`{"model":"x"}`))
			if b == nil || b.Name != tc.want {
				t.Fatalf("want stable base %q, got %v", tc.want, b)
			}
		}
	}
}
