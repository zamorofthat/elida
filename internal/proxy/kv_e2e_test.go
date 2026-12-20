package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/session"
)

// TestKVReplayHarness exercises the same CLI used against an operator's
// deployment. Each test replica simulates reuse by cache salt and prompt.
func TestKVReplayHarness(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for replay harness")
	}
	var mu sync.Mutex
	counters := map[string]int{}
	replica := func(name string) string {
		cache := map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Salt     string          `json:"cache_salt"`
				Messages json.RawMessage `json:"messages"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Salt) != 64 {
				http.Error(w, "missing salt", http.StatusBadRequest)
				return
			}
			mu.Lock()
			counters[name]++
			key := body.Salt + string(body.Messages)
			hit := cache[key]
			cache[key] = true
			mu.Unlock()
			cached := 0
			if hit {
				cached = 128
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n")
			_, _ = fmt.Fprintf(w, "data: {\"usage\":{\"prompt_tokens\":160,\"completion_tokens\":1,\"prompt_tokens_details\":{\"cached_tokens\":%d}}}\n\ndata: [DONE]\n\n", cached)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	tmp := t.TempDir()
	t.Setenv("KV_EXAMPLE_SECRET", strings.Repeat("k", 32))
	t.Setenv("KV_KEY_A", "alice-key-for-benchmark")
	t.Setenv("KV_KEY_B", "bob-key-for-benchmark")
	data := fmt.Sprintf(`
proxy:
  auth:
    enabled: true
    keys:
      - {name: alice, key: "${KV_KEY_A}"}
      - {name: bob, key: "${KV_KEY_B}"}
backends:
  a: {url: "%s", type: openai, models: [x], default: true, kv_group: pool, cache_salt_verified: true}
  b: {url: "%s", type: openai, models: [x], kv_group: pool, cache_salt_verified: true}
kv_routing:
  enabled: true
  levels: [session, prefix]
cache_isolation:
  enabled: true
  deployment: lab
  mode: tenant
  salt_secret_ref: env:KV_EXAMPLE_SECRET
  clients:
    alice: {tenant: one}
    bob: {tenant: two}
session:
  header: X-Session-ID
  generate_if_missing: true
`, replica("a"), replica("b"))
	path := filepath.Join(tmp, "config.yaml")
	if err = os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewMemoryStore()
	p, err := New(cfg, store, session.NewManager(store, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	run := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), python, append([]string{"-B", "../../scripts/kv_bench.py"}, args...)...)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("harness: %v %s", runErr, out)
		}
		return string(out)
	}
	if result := run("isolate", srv.URL, "x", "--backend", "a", "--backend", "b"); strings.Count(result, `"pass"`) != 2 {
		t.Fatal(result)
	}
	mu.Lock()
	if counters["a"] != 4 || counters["b"] != 4 {
		t.Errorf("wrong replica totals: %v", counters)
	}
	mu.Unlock()
	input := filepath.Join(tmp, "replay.jsonl")
	row := `{"session_id":"s","body":{"model":"x","messages":[{"role":"user","content":"hi"}]}}` + "\n"
	if err = os.WriteFile(input, []byte(row+row), 0600); err != nil {
		t.Fatal(err)
	}
	if result := run("replay", srv.URL, input, "--label", "fixture"); !strings.Contains(result, `"token_hit_ratio": 0.4`) {
		t.Fatal(result)
	}
}
