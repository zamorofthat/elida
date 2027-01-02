package router

import (
	"net/http/httptest"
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
			b := r.matchByModel("x")
			if b == nil || b.Name != tc.want {
				t.Fatalf("want stable base %q, got %v", tc.want, b)
			}
		}
	}
}

func TestSelectWithModelPreservesPolicy(t *testing.T) {
	r, err := NewRouter(map[string]config.BackendConfig{
		"primary": {URL: "http://localhost:8000", Default: true, Models: []string{"allowed-*"}, Model: "fallback-only"},
	}, config.RoutingConfig{Methods: []string{"header", "model", "default"}, BlockedModels: []string{"blocked-*"}, StrictModelMatching: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model, header string
		wantErr       error
	}{
		{"allowed-x", "", nil},
		{"blocked-x", "primary", ErrModelBlocked},
		{"unknown", "", ErrModelNotAllowed},
		{"other", "primary", nil},
	} {
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		if tc.header != "" {
			req.Header.Set("X-Backend", tc.header)
		}
		backend, model, err := r.SelectWithModel(req, []byte(`{"model":"`+tc.model+`"}`))
		if err != tc.wantErr {
			t.Fatalf("model %q: got %v want %v", tc.model, err, tc.wantErr)
		}
		if err == nil && (model != tc.model || backend.Name != "primary") {
			t.Fatalf("lost client model %q, got %q", tc.model, model)
		}
	}
}
