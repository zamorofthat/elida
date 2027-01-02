package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"elida/internal/config"
)

func TestKVTokenBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tokenize" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected tokenizer request")
		}
		_, _ = io.WriteString(w, `{"tokens":[1,2,3,4,5],"count":5}`)
	}))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	k := newKV(config.KVConfig{TokenizerSocket: path, BlockSize: 2, TokenizerTimeout: time.Second})
	body := []byte(`{"model":"x","messages":[]}`)
	first := k.tokenPrefixes(t.Context(), "d", "g", "x", body)
	other := k.tokenPrefixes(t.Context(), "other", "g", "x", body)
	if len(first) != 2 || len(other) != 2 || first[0] == first[1] || first[0] == other[0] {
		t.Fatal("incorrect block boundaries or domain")
	}
	srv.Close()
	if len(k.tokenPrefixes(t.Context(), "d", "g", "x", body)) != 0 {
		t.Fatal("failed tokenizer contributed hints")
	}
}

func TestKVTokenizerUnavailableKeepsIsolation(t *testing.T) {
	edit := isolated(t, "")
	socket := filepath.Join(t.TempDir(), "missing.sock")
	p, a, b := kvFixture(t, func(c *config.Config) {
		edit(c)
		c.KV.Levels = []string{"tokens", "prefix"}
		c.KV.BlockSize = 16
		c.KV.TokenizerSocket = socket
	})
	defer p.StopKV()
	p.kv.active["a"] = 2
	for _, id := range []string{"first", "next"} {
		if w := serve(p, saltedRequest("a", id)); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		p.kv.active["a"] = 0
	}
	if len(a()) != 0 || len(b()) != 2 || saltOf(t, b()[0]) != saltOf(t, b()[1]) {
		t.Fatal("lost prefix fallback or tenant isolation")
	}
}

func TestKVWarmTurnSkipsPrefixWorkButStillSpills(t *testing.T) {
	edit := isolated(t, "tenant")
	p, a, b := kvFixture(t, func(c *config.Config) {
		edit(c)
		c.KV.Levels = []string{"session", "tokens", "prefix"}
		c.KV.TokenizerSocket = filepath.Join(t.TempDir(), "unused.sock")
		c.KV.BlockSize = 2
	})
	var calls atomic.Int64
	p.kv.tokenizer = &http.Client{Transport: tokenizerCounter{&calls}}
	defer p.StopKV()
	send := func() {
		t.Helper()
		if w := serve(p, saltedRequest("a", "s")); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	send()
	send()
	if calls.Load() != 1 {
		t.Fatal("stable warm turn contacted tokenizer")
	}
	p.kv.active["a"] = 2
	send()
	p.kv.active["a"] = 0
	send()
	if calls.Load() != 2 || len(a()) != 2 || len(b()) != 2 {
		t.Fatalf("tokenizer=%d a=%d b=%d", calls.Load(), len(a()), len(b()))
	}
	p.kv.failed("b")
	send()
	if calls.Load() != 3 || len(a()) != 3 {
		t.Fatal("failed replica retained its session hint")
	}
}

type tokenizerCounter struct{ calls *atomic.Int64 }

func (t tokenizerCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	_ = req.Body.Close()
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"tokens":[1,2],"count":2}`))}, nil
}
