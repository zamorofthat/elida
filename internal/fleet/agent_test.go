package fleet

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPollGuardrails(t *testing.T) {
	t.Setenv("ALPHA_TOKEN", alphaToken)
	const current = `{"id":"alpha","revision":3,"suspended":false,"allowed_models":[]}`
	var response atomic.Value
	var redirected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != syncPath {
			redirected.Store(true)
			return
		}
		var h heartbeat
		if r.Method != "POST" || !decode(r.Body, maxMessage, &h) || h.ID != "alpha" || h.AppliedRevision == nil || r.Header.Get("Authorization") != "Bearer "+alphaToken || r.URL.RawQuery != "" {
			t.Error("unexpected heartbeat contents")
		}
		body, _ := response.Load().(string)
		switch body {
		case "redirect":
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		case "offline":
			w.WriteHeader(503)
		case "revoked":
			w.WriteHeader(401)
		default:
			_, _ = io.WriteString(w, body)
		}
	}))
	defer server.Close()
	ctx := t.Context()
	a := mustNew(t, agentConfig(server.URL))
	for _, body := range []string{"redirect", "revoked", openAlpha, suspendAlpha,
		strings.Replace(current, "alpha", "beta", 1), strings.Replace(current, "false", "true", 1),
		`{"id":"alpha","revision":4}`, current + strings.Repeat(" ", maxMessage)} {
		response.Store(current)
		if !a.agent.poll(ctx) || !a.Allow("any") {
			t.Fatal("expected unrestricted fresh grant")
		}
		response.Store(body)
		if a.agent.poll(ctx) || a.Allow("any") || redirected.Load() {
			t.Fatal("invalid sync failed to close admission")
		}
	}
	response.Store(current)
	a.agent.poll(ctx)
	expires := a.agent.expires
	response.Store("offline")
	if a.agent.poll(ctx) || !a.Allow("any") || a.agent.expires != expires {
		t.Fatal("transient outage should preserve policy without extending validity")
	}
	a.agent.expires = time.Now().Add(-time.Second)
	if a.Allow("any") {
		t.Fatal("stale policy accepted")
	}
}

func TestRunStopsOnCancellation(t *testing.T) {
	t.Setenv("ALPHA_TOKEN", alphaToken)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	a := mustNew(t, agentConfig(server.URL))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("initial pull was not immediate")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt poll")
	}
}
