package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeControl is a stand-in for ELIDA's control listener.
type fakeControl struct {
	healthStatus, statsStatus int
	statsBody                 string
}

func (f fakeControl) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/control/health":
			w.WriteHeader(f.healthStatus)
			_, _ = fmt.Fprint(w, `{"status":"ok"}`)
		case "/control/stats":
			w.WriteHeader(f.statsStatus)
			_, _ = fmt.Fprint(w, f.statsBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// statusHome writes a home whose config points at the given control address
// and at a proxy listener that counts every connection it receives.
func statusHome(t *testing.T, controlAddr string) (Home, *atomic.Int64) {
	t.Helper()
	clearElidaEnv(t)
	var proxyHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxyHits.Add(1) }))
	t.Cleanup(proxy.Close)

	h := Home{Dir: t.TempDir()}
	cfg := fmt.Sprintf("listen: %q\ncontrol:\n  enabled: true\n  listen: %q\n", proxy.Listener.Addr().String(), controlAddr)
	if err := os.WriteFile(h.ConfigPath(), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, &proxyHits
}

// useFakeService makes commands build a Service backed by a fake runner, so
// no test reaches the real launchctl or systemctl.
func useFakeService(t *testing.T) {
	t.Helper()
	r := &fakeRunner{replies: map[string]fakeReply{}}
	userHome := t.TempDir()
	prev := newService
	newService = func(h Home) (*Service, error) {
		return &Service{Home: h, BinPath: "/x/elida", GOOS: "linux", UserHome: userHome, UID: 501, Run: r}, nil
	}
	t.Cleanup(func() { newService = prev })
}

func addrOf(srv *httptest.Server) string { return srv.Listener.Addr().String() }

const realStatsBody = `{"total":7,"active":3,"completed":4,"killed":0,"timed_out":0,"total_requests":20,"total_bytes_in":1,"total_bytes_out":2,"capabilities":{}}`

func TestStatusHealthy(t *testing.T) {
	srv := fakeControl{healthStatus: 200, statsStatus: 200, statsBody: realStatsBody}.serve(t)
	h, _ := statusHome(t, addrOf(srv))
	st := GetStatus(h, nil, "1.2.3", srv.Client())
	if !st.Healthy || !st.SessionsKnown || st.ActiveSessions != 3 {
		t.Fatalf("status = %+v", st)
	}
	if st.Version != "1.2.3" || st.ControlAddr != addrOf(srv) || st.ProxyAddr == "" {
		t.Errorf("status = %+v", st)
	}
}

func TestStatusAuthEnabled(t *testing.T) {
	srv := fakeControl{healthStatus: 200, statsStatus: 401, statsBody: `{"error":"unauthorized"}`}.serve(t)
	h, _ := statusHome(t, addrOf(srv))
	st := GetStatus(h, nil, "1.2.3", srv.Client())
	if !st.Healthy || st.SessionsKnown {
		t.Fatalf("status = %+v; want healthy with sessions unknown", st)
	}

	useFakeService(t)
	t.Setenv("ELIDA_HOME", h.Dir)
	var out, errOut bytes.Buffer
	handled, code := Main([]string{"status"}, "1.2.3", &out, &errOut)
	if !handled || code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "control API key") {
		t.Errorf("output does not explain the missing session count:\n%s", out.String())
	}
}

func TestStatusDown(t *testing.T) {
	// A listener that is closed again: nothing answers on its address.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()

	h, _ := statusHome(t, dead)
	if st := GetStatus(h, nil, "1.2.3", http.DefaultClient); st.Healthy {
		t.Fatalf("status = %+v; want unhealthy", st)
	}

	useFakeService(t)
	t.Setenv("ELIDA_HOME", h.Dir)
	var out, errOut bytes.Buffer
	_, code := Main([]string{"status"}, "1.2.3", &out, &errOut)
	if code != 1 {
		t.Errorf("code = %d; want 1 when ELIDA is not answering", code)
	}
	if !strings.Contains(out.String()+errOut.String(), "elida doctor") {
		t.Errorf("output does not point at elida doctor:\n%s%s", out.String(), errOut.String())
	}
}

func TestStatusNeverCallsProxy(t *testing.T) {
	srv := fakeControl{healthStatus: 200, statsStatus: 200, statsBody: realStatsBody}.serve(t)
	h, proxyHits := statusHome(t, addrOf(srv))
	useFakeService(t)
	t.Setenv("ELIDA_HOME", h.Dir)
	var out, errOut bytes.Buffer
	if _, code := Main([]string{"status"}, "1.2.3", &out, &errOut); code != 0 {
		t.Fatalf("code = %d: %s", code, errOut.String())
	}
	if n := proxyHits.Load(); n != 0 {
		t.Errorf("status sent %d request(s) to the proxy; it forwards every path to the backend and must never be probed", n)
	}
	for _, want := range []string{"1.2.3", "3 active", addrOf(srv)} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestStatusWithoutConfig(t *testing.T) {
	clearElidaEnv(t)
	t.Setenv("ELIDA_HOME", t.TempDir())
	useFakeService(t)
	var out, errOut bytes.Buffer
	_, code := Main([]string{"status"}, "1.2.3", &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "elida init") {
		t.Errorf("code = %d, stderr = %q; want 1 and a pointer to elida init", code, errOut.String())
	}
}

func TestDashboardPrintsURLWhenNoOpener(t *testing.T) {
	srv := fakeControl{healthStatus: 200}.serve(t)
	h, _ := statusHome(t, addrOf(srv))
	t.Setenv("ELIDA_HOME", h.Dir)
	prev := openURL
	var asked string
	openURL = func(url string) error { asked = url; return errors.New("no browser") }
	t.Cleanup(func() { openURL = prev })

	var out, errOut bytes.Buffer
	_, code := Main([]string{"dashboard"}, "1.2.3", &out, &errOut)
	want := "http://" + addrOf(srv) + "/"
	if code != 0 || asked != want || !strings.Contains(out.String(), want) {
		t.Errorf("code=%d asked=%q out=%q; want the URL %q opened and printed", code, asked, out.String(), want)
	}
}

func TestLogsPrintsFile(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	if err := os.MkdirAll(h.LogDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.LogPath()+".1", []byte("older\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.LogPath(), []byte("newer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	_, code := Main([]string{"logs"}, "1.2.3", &out, &errOut)
	if code != 0 || out.String() != "older\nnewer\n" {
		t.Errorf("code=%d out=%q; want the previous file then the current one", code, out.String())
	}
}

func TestLogsMissingFile(t *testing.T) {
	clearElidaEnv(t)
	dir := t.TempDir()
	t.Setenv("ELIDA_HOME", dir)
	var out, errOut bytes.Buffer
	_, code := Main([]string{"logs"}, "1.2.3", &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), filepath.Join(dir, "logs", "elida.log")) {
		t.Errorf("code=%d stderr=%q; want 1 and the path that is missing", code, errOut.String())
	}
}

// downClient is an HTTP client whose every request fails, as when nothing
// is listening.
func downClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A service that dies at startup (a config that does not load) writes its
// reason to elida.stderr.log, before the main log exists.
func TestLogsShowsWhyTheServiceFailedToStart(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	if err := os.MkdirAll(h.LogDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.StderrLogPath(), []byte("failed to load config: yaml: line 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := runLogs(nil, "1.0.0", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "failed to load config: yaml: line 3") {
		t.Errorf("elida logs did not show the startup error: %q", out.String())
	}
}
