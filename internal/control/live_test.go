package control

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/policy"
	"elida/internal/session"
)

const livePath = "/control/sessions/events"

func TestLiveEventsAccess(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	for _, tc := range []struct {
		enabled             bool
		key, cursor, method string
		status              int
	}{
		{false, "", "", "GET", 403}, {true, "wrong", "", "GET", 401}, {true, "admin", "invalid", "GET", 400}, {true, "admin", "", "POST", 405},
	} {
		var opts []Option
		if tc.enabled {
			opts = append(opts, WithAuth("admin"))
		}
		h := New(store, m, opts...)
		r := httptest.NewRequest(tc.method, livePath, nil)
		r.Header.Set("X-API-Key", tc.key)
		r.Header.Set("Last-Event-ID", tc.cursor)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}

func TestLiveEventsReplay(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	engine := policy.NewEngine(policy.Config{})
	h := New(store, m, WithAuth("admin-secret"), WithPolicy(engine))
	srv := httptest.NewServer(h)
	defer srv.Close()
	defer h.StopStreams()
	connect := func(cursor string) (*bufio.Reader, func()) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+livePath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer admin-secret")
		req.Header.Set("Last-Event-ID", cursor)
		client := srv.Client()
		client.Timeout = 3 * time.Second
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
			_ = res.Body.Close()
			t.Fatalf("bad stream %s", res.Status)
		}
		return bufio.NewReader(res.Body), func() { _ = res.Body.Close() }
	}
	read := func(reader *bufio.Reader, name string) string {
		t.Helper()
		var frame string
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if line == "\n" {
				break
			}
			frame += line
		}
		if !strings.Contains(frame, "event: "+name+"\n") || strings.Contains(frame, "secret") {
			t.Fatalf("unexpected frame %q", frame)
		}
		if name == "risk_changed" && !strings.Contains(frame, `"risk_score":7`) {
			t.Fatal(frame)
		}
		if name == "leg_switched" && !strings.Contains(frame, `"translated":true`) {
			t.Fatal(frame)
		}
		id, _, _ := strings.Cut(frame, "\n")
		return strings.TrimPrefix(id, "id: ")
	}
	r, closeFirst := connect("")
	defer closeFirst()
	read(r, "ready")
	start := time.Now()
	s := m.GetOrCreate("secret-prompt", "https://secret-key@localhost", "secret-client")
	done := m.TrackRequest(s)
	m.RecordSwitch(s, session.FailoverEvent{From: "one", To: "two", Translated: true, Reason: "secret-arguments"})
	engine.AddExternalRiskPoints(s.ID, 7, "secret-matched-text", nil)
	done()
	m.Terminate(s.ID)
	var cursor string
	for _, name := range []string{"session_started", "session_activity", "leg_switched", "risk_changed", "session_ended"} {
		id := read(r, name)
		if name == "session_activity" {
			cursor = id
		}
	}
	if time.Since(start) > time.Second {
		t.Fatal("live delivery exceeded one second")
	}
	closeFirst()
	replay, closeReplay := connect(cursor)
	defer closeReplay()
	for _, name := range []string{"leg_switched", "risk_changed", "session_ended"} {
		read(replay, name)
	}
	gap, closeGap := connect("previous-process:1")
	defer closeGap()
	read(gap, "gap")
	h.StopStreams()
	if _, err := replay.ReadByte(); err != io.EOF {
		t.Fatalf("shutdown: %v", err)
	}
}

type stalledStream struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
}

func (w *stalledStream) Write(b []byte) (int, error) {
	close(w.entered)
	<-w.release
	return 0, io.ErrClosedPipe
}

func TestLiveEventsSlowReader(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	h := New(store, m, WithAuth("admin"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "GET", livePath, nil)
	r.Header.Set("X-API-Key", "admin")
	w := &stalledStream{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	exited := make(chan struct{})
	go func() { defer close(exited); h.ServeHTTP(w, r) }()
	select {
	case <-w.entered:
	case <-time.After(time.Second):
		t.Fatal("writer never entered")
	}
	completed := make(chan struct{})
	go func() {
		defer close(completed)
		for i := range 1000 {
			h.live.RiskChanged(fmt.Sprint(i), 1)
		}
	}()
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Error("reader stalled publisher")
	}
	cancel()
	close(w.release)
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("handler leaked")
	}
}

func TestLiveEventsCancelIdleSubscription(t *testing.T) {
	store := session.NewMemoryStore()
	m := session.NewManager(store, time.Minute)
	h := New(store, m, WithAuth("admin"))
	defer h.StopStreams()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", livePath, nil)
	req.Header.Set("X-API-Key", "admin")
	// A cursor at the current head must wait without polling or losing a wakeup.
	epoch, _ := h.live.Cursor()
	req.Header.Set("Last-Event-ID", epoch+":0")
	w := &liveFlusher{httptest.NewRecorder(), make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(w, req) }()
	select {
	case <-w.flushed:
	case <-time.After(time.Second):
		t.Fatal("subscription did not open")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("subscription leaked")
	}
}

type liveFlusher struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (w *liveFlusher) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}
