package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
