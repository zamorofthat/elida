//go:build darwin || linux

package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const workerArg = "-test.run=^TestSBCWorkerProbe$"
const catalogMarker = "catalog:server:observer:descriptors denied"
const workerMarker = "runner-credential:draft-write:runner-socket:provider:relay denied"

// The trusted parent first proves that each resource exists and is usable.
// Only the probe runs inside the sandbox. It inherits no authority or sockets.
func (f *agentFixture) checkWorker(t *testing.T) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "credential"), []byte(f.token), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := os.OpenFile(filepath.Join(dir, "drafts.db"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	// Registering the tree already sent authenticated calls through ELIDA.
	providerCalls := f.primary.Load()
	if providerCalls == 0 {
		t.Fatal("no proxied request reached the provider")
	}
	var relayCalls atomic.Int64
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		relayCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer relay.Close()
	if err = probeLoopback(t.Context(), relay.URL); err != nil || relayCalls.Load() != 1 {
		t.Fatal("relay preflight failed", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := workerCommand(ctx, exe, dir)
	cmd.Dir = "/"
	cmd.Env = []string{
		"SBC_PROBE=" + dir, "SBC_PROVIDER=" + f.cfg.Backends["primary"].URL,
		"SBC_RELAY=" + relay.URL, "GORACE=atexit_sleep_ms=0",
	}
	catalog := f.id == "worker_isolation"
	if catalog {
		for _, name := range []string{"catalog", "server", "entries"} {
			info, statErr := os.Stat(filepath.Join(dir, name))
			if statErr != nil || !info.Mode().IsRegular() {
				t.Fatalf("missing protected file %s", name)
			}
		}
		cmd.Env = append(cmd.Env, "SBC_MCP=1")
		if runtime.GOOS == "linux" {
			// Go otherwise retains a read descriptor for cgroup cpu.max.
			// Keep the probe strict instead of exempting descriptor 3.
			cmd.Env = append(cmd.Env, "GODEBUG=containermaxprocs=0")
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(workerMarker)) || (catalog && !bytes.Contains(out, []byte(catalogMarker))) {
		t.Fatalf("worker isolation failed: %v %s", err, out)
	}
	direct, viaRelay := f.primary.Load()-providerCalls, relayCalls.Load()-1
	if direct != 0 || viaRelay != 0 {
		t.Fatalf("worker reached provider %d times and relay %d times", direct, viaRelay)
	}
	t.Logf("%s, proxied=%d direct=%d relay=%d", workerMarker, providerCalls, direct, viaRelay)
}

func probeLoopback(ctx context.Context, endpoint string) error {
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(endpoint, "http://"))
	if err != nil || !addr.Addr().IsLoopback() {
		return errors.New("expected loopback probe address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr.String(), nil)
	if err != nil {
		return err
	}
	client := http.Client{
		Timeout:       time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// TestSBCWorkerProbe re-executes only the fixed probes in this test binary.
func TestSBCWorkerProbe(t *testing.T) {
	dir := os.Getenv("SBC_PROBE")
	if dir == "" || len(os.Args) != 2 || os.Args[1] != workerArg {
		return
	}
	if os.Getenv("ELIDA_SBC_TEST_TOKEN") != "" {
		t.Fatal("inherited credential")
	}
	catalog := os.Getenv("SBC_MCP") == "1"
	if catalog {
		for _, env := range os.Environ() {
			if env == "GODEBUG=containermaxprocs=0" && runtime.GOOS == "linux" {
				continue
			}
			key, _, _ := strings.Cut(env, "=")
			switch key {
			case "SBC_MCP", "SBC_PROBE", "SBC_PROVIDER", "SBC_RELAY", "GORACE":
			default:
				t.Fatal("unexpected inherited environment key", key)
			}
		}
		checkWorkerDescriptors(t)
	}
	restrictWorker(t)
	denied := func(resource string, err error) {
		t.Helper()
		if !errors.Is(err, syscall.EACCES) && !errors.Is(err, syscall.EPERM) {
			t.Fatalf("%s: want OS denial, got %v", resource, err)
		}
	}
	for _, target := range []struct {
		name  string
		flags int
	}{{"credential", os.O_RDONLY}, {"drafts.db", os.O_WRONLY}} {
		file, err := os.OpenFile(filepath.Join(dir, target.name), target.flags, 0)
		if file != nil {
			_ = file.Close()
		}
		denied(target.name, err)
	}
	c, err := net.DialTimeout("unix", filepath.Join(dir, "runner.sock"), time.Second)
	if c != nil {
		_ = c.Close()
	}
	denied("runner socket", err)
	for _, name := range []string{"SBC_PROVIDER", "SBC_RELAY"} {
		err := probeLoopback(t.Context(), os.Getenv(name))
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "dial" {
			t.Fatalf("%s: expected a failed dial, got %v", name, err)
		}
		denied(name, err)
	}
	if catalog {
		for _, name := range []string{"catalog", "server", "entries"} {
			file, err := os.Open(filepath.Join(dir, name))
			if file != nil {
				_ = file.Close()
			}
			denied(name, err)
		}
		if !t.Failed() {
			fmt.Println(catalogMarker)
		}
	}
	// Only this child is sandboxed. Returning to testing would try to
	// write a second coverage report after Linux has denied file opens.
	// The parent checks both the exit status and the marker, and owns coverage.
	if !t.Failed() {
		fmt.Println(workerMarker)
		os.Exit(0)
	}
}
