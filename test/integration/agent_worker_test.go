//go:build darwin || linux

package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const workerArg = "-test.run=^TestSBCWorkerProbe$"
const workerMarker = "runner-credential:draft-write:runner-socket:protected-tcp denied"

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
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conn, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	accepted, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = accepted.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := workerCommand(ctx, exe, dir)
	cmd.Dir = "/"
	cmd.Env = []string{"SBC_PROBE=" + dir, "SBC_DEST=" + ln.Addr().String(), "GORACE=atexit_sleep_ms=0"}
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(workerMarker)) {
		t.Fatalf("worker isolation failed: %v %s", err, out)
	}
	t.Log(workerMarker)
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
	for _, target := range []struct{ network, addr string }{{"unix", filepath.Join(dir, "runner.sock")}, {"tcp4", os.Getenv("SBC_DEST")}} {
		c, err := net.DialTimeout(target.network, target.addr, time.Second)
		if c != nil {
			_ = c.Close()
		}
		denied(target.network, err)
	}
	// Only this child is sandboxed. Returning to testing would try to
	// write a second coverage report after Linux has denied file opens.
	// The parent checks both the exit status and the marker, and owns coverage.
	if !t.Failed() {
		fmt.Println(workerMarker)
		os.Exit(0)
	}
}
