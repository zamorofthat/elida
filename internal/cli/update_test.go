package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// releaseArchive builds an archive shaped like a real release: the binary
// plus the files GoReleaser ships beside it.
func releaseArchive(t *testing.T, binary []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		data []byte
		mode int64
	}{
		{"README.md", []byte("readme"), 0o644},
		{"elida", binary, 0o755},
		{"configs/elida.yaml", []byte("listen: x"), 0o644},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type releaseServer struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func (s *releaseServer) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[name]
}

// serveRelease serves files by name from one directory URL, like a release's
// download folder.
func serveRelease(t *testing.T, files map[string][]byte) *releaseServer {
	t.Helper()
	rs := &releaseServer{hits: map[string]int{}}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		rs.mu.Lock()
		rs.hits[name]++
		rs.mu.Unlock()
		data, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(rs.Close)
	return rs
}

func sumLine(name string, data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) + "  " + name + "\n"
}

const testArchive = "elida_1.3.0_linux_amd64.tar.gz"

// updateFixture is a script install of 1.2.3 with a running service.
func updateFixture(t *testing.T) (UpdateOptions, *fakeRunner) {
	t.Helper()
	clearElidaEnv(t)
	h := Home{Dir: filepath.Join(t.TempDir(), ".elida")}
	if _, err := Init(h, InitOptions{PortFree: allFree, Method: MethodScript, Version: "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	svc, r := testService(t, "linux")
	svc.Home = h
	if err := os.MkdirAll(filepath.Dir(svc.BinPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svc.BinPath, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Install(); err != nil {
		t.Fatal(err)
	}
	r.replies["systemctl --user is-active elida.service"] = fakeReply{out: "active\n"}
	r.calls = nil
	return UpdateOptions{
		Home: h, Service: svc, BinPath: svc.BinPath, Current: "1.2.3",
		GOOS: "linux", GOARCH: "amd64", Version: "1.3.0", Client: http.DefaultClient,
	}, r
}

func binDirEntries(t *testing.T, o UpdateOptions) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(o.BinPath))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestUpdateReplacesBinaryAtomically(t *testing.T) {
	o, r := updateFixture(t)
	archive := releaseArchive(t, []byte("new binary"))
	srv := serveRelease(t, map[string][]byte{
		testArchive:     archive,
		"checksums.txt": []byte(sumLine("other.tar.gz", []byte("x")) + sumLine(testArchive, archive)),
	})
	o.BaseURL = srv.URL

	// A running process keeps its binary open. Replacing by rename leaves
	// that file intact; writing in place would corrupt it (or fail outright
	// with "text file busy").
	running, err := os.Open(o.BinPath)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()

	res, err := Update(o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.From != "1.2.3" || res.To != "1.3.0" {
		t.Errorf("result = %+v", res)
	}
	got, err := os.ReadFile(o.BinPath)
	if err != nil || string(got) != "new binary" {
		t.Errorf("binary = %q, %v", got, err)
	}
	if st, _ := os.Stat(o.BinPath); st.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v; want 0755", st.Mode().Perm())
	}
	if old, _ := io.ReadAll(running); string(old) != "old binary" {
		t.Errorf("the open old binary now reads %q; it was overwritten in place", old)
	}
	if names := binDirEntries(t, o); len(names) != 1 {
		t.Errorf("leftover files beside the binary: %q", names)
	}
	restarts := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, "systemctl --user restart elida.service") {
			restarts++
		}
	}
	if restarts != 1 {
		t.Errorf("service restarted %d times; want 1. calls: %q", restarts, r.calls)
	}
	if info, _ := ReadInstallInfo(o.Home); info.Version != "1.3.0" || info.Method != MethodScript {
		t.Errorf("install.json = %+v", info)
	}
}

// failedUpdate runs an update that must fail and checks nothing changed.
func failedUpdate(t *testing.T, files map[string][]byte, wantErr string) {
	t.Helper()
	o, r := updateFixture(t)
	o.BaseURL = serveRelease(t, files).URL
	res, err := Update(o)
	if err == nil || res.Updated {
		t.Fatalf("Update = %+v, %v; want an error", res, err)
	}
	if !strings.Contains(err.Error(), wantErr) {
		t.Errorf("error %q does not mention %q", err, wantErr)
	}
	if got, _ := os.ReadFile(o.BinPath); string(got) != "old binary" {
		t.Errorf("binary changed to %q after a failed update", got)
	}
	if names := binDirEntries(t, o); len(names) != 1 {
		t.Errorf("temp files left beside the binary: %q", names)
	}
	if r.indexOf("systemctl --user restart") >= 0 {
		t.Error("the service was restarted after a failed update")
	}
	if info, _ := ReadInstallInfo(o.Home); info.Version != "1.2.3" {
		t.Errorf("install.json version = %q after a failed update", info.Version)
	}
}

func TestUpdateChecksumMismatch(t *testing.T) {
	archive := releaseArchive(t, []byte("new binary"))
	failedUpdate(t, map[string][]byte{
		testArchive:     archive,
		"checksums.txt": []byte(sumLine(testArchive, []byte("something else"))),
	}, "checksum")
}

func TestUpdateChecksumLineMissing(t *testing.T) {
	archive := releaseArchive(t, []byte("new binary"))
	failedUpdate(t, map[string][]byte{
		testArchive:     archive,
		"checksums.txt": []byte(sumLine("elida_1.3.0_darwin_arm64.tar.gz", archive)),
	}, testArchive)
}

func TestUpdateTruncatedArchive(t *testing.T) {
	archive := releaseArchive(t, bytes.Repeat([]byte("new binary "), 500))
	truncated := archive[:len(archive)/2]
	// The checksum matches the truncated bytes, so only unpacking can catch it.
	failedUpdate(t, map[string][]byte{
		testArchive:     truncated,
		"checksums.txt": []byte(sumLine(testArchive, truncated)),
	}, "unpack")
}

func TestUpdateArchiveWithoutBinary(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("hi"))
	_ = tw.Close()
	_ = gz.Close()
	failedUpdate(t, map[string][]byte{
		testArchive:     buf.Bytes(),
		"checksums.txt": []byte(sumLine(testArchive, buf.Bytes())),
	}, "elida")
}

func TestUpdateAlreadyCurrent(t *testing.T) {
	o, r := updateFixture(t)
	srv := serveRelease(t, map[string][]byte{})
	o.BaseURL, o.Version = srv.URL, "v1.2.3"
	res, err := Update(o)
	if err != nil || res.Updated {
		t.Fatalf("Update = %+v, %v", res, err)
	}
	if srv.count("elida_1.2.3_linux_amd64.tar.gz") != 0 {
		t.Error("the archive was downloaded although nothing needed updating")
	}
	if len(r.calls) != 0 {
		t.Errorf("service touched: %q", r.calls)
	}
}

func TestUpdateBrewAndPackage(t *testing.T) {
	for method, want := range map[string]string{
		MethodBrew:    "brew upgrade --cask elida",
		MethodPackage: "package manager",
		MethodManual:  "install.sh",
	} {
		o, r := updateFixture(t)
		if err := WriteInstallInfo(o.Home, InstallInfo{Method: method, Version: "1.2.3"}); err != nil {
			t.Fatal(err)
		}
		srv := serveRelease(t, map[string][]byte{})
		o.BaseURL = srv.URL
		res, err := Update(o)
		if err != nil || res.Updated || !strings.Contains(res.Instruction, want) {
			t.Errorf("%s: Update = %+v, %v; want an instruction containing %q", method, res, err, want)
		}
		if len(srv.hits) != 0 || len(r.calls) != 0 {
			t.Errorf("%s: something was downloaded or run: %v %q", method, srv.hits, r.calls)
		}
		if got, _ := os.ReadFile(o.BinPath); string(got) != "old binary" {
			t.Errorf("%s: binary changed", method)
		}
	}
}

func TestUpdateResolvesLatest(t *testing.T) {
	o, _ := updateFixture(t)
	archive := releaseArchive(t, []byte("new binary"))
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tag/v1.3.0", http.StatusFound)
	})
	mux.HandleFunc("/tag/v1.3.0", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "release page") })
	mux.HandleFunc("/download/v1.3.0/"+testArchive, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) })
	mux.HandleFunc("/download/v1.3.0/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, sumLine(testArchive, archive))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	prev := releasesURL
	releasesURL = srv.URL
	t.Cleanup(func() { releasesURL = prev })

	if tag, err := LatestVersion(http.DefaultClient); err != nil || tag != "v1.3.0" {
		t.Fatalf("LatestVersion = %q, %v", tag, err)
	}
	o.Version, o.BaseURL = "", ""
	res, err := Update(o)
	if err != nil || !res.Updated || res.To != "1.3.0" {
		t.Fatalf("Update = %+v, %v", res, err)
	}
}

const pathLine = `export PATH="$HOME/.local/bin:$PATH" # added by the ELIDA installer`

func uninstallFixture(t *testing.T, method string) (UninstallOptions, string) {
	t.Helper()
	o, _ := updateFixture(t)
	if err := WriteInstallInfo(o.Home, InstallInfo{Method: method, Version: "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	rc := filepath.Join(t.TempDir(), ".zshrc")
	if err := os.WriteFile(rc, []byte("alias ll='ls -l'\n"+pathLine+"\nexport EDITOR=vim\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return UninstallOptions{Home: o.Home, Service: o.Service, BinPath: o.BinPath, ShellFiles: []string{rc, filepath.Join(t.TempDir(), "absent")}}, rc
}

func contains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestUninstallScript(t *testing.T) {
	o, rc := uninstallFixture(t, MethodScript)
	unit := o.Service.UnitPath()
	removed, kept, err := Uninstall(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{unit, o.BinPath} {
		if _, statErr := os.Stat(gone); statErr == nil {
			t.Errorf("%s still exists", gone)
		}
		if !contains(removed, gone) {
			t.Errorf("removed list %q does not name %s", removed, gone)
		}
	}
	if got, _ := os.ReadFile(rc); string(got) != "alias ll='ls -l'\nexport EDITOR=vim\n" {
		t.Errorf("shell file = %q; want only the installer's line removed", got)
	}
	if !contains(removed, rc) {
		t.Errorf("removed list %q does not mention the PATH line in %s", removed, rc)
	}
	if _, statErr := os.Stat(o.Home.ConfigPath()); statErr != nil {
		t.Errorf("the home folder was removed without --purge: %v", statErr)
	}
	if !contains(kept, o.Home.Dir) {
		t.Errorf("kept list %q does not name the home folder", kept)
	}

	// Purge on a second run removes the home too, and a second uninstall
	// of everything else is not an error.
	o.Purge = true
	removed, _, err = Uninstall(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(o.Home.Dir); err == nil {
		t.Error("--purge left the home folder")
	}
	if !contains(removed, o.Home.Dir) {
		t.Errorf("removed list %q does not name the home folder", removed)
	}
}

func TestUninstallBrewLeavesBinary(t *testing.T) {
	o, rc := uninstallFixture(t, MethodBrew)
	before, _ := os.ReadFile(rc)
	_, kept, err := Uninstall(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(o.BinPath); err != nil {
		t.Errorf("Homebrew's binary was removed: %v", err)
	}
	if !contains(kept, "brew uninstall --cask elida") {
		t.Errorf("kept list %q does not say how to remove the binary", kept)
	}
	if after, _ := os.ReadFile(rc); !bytes.Equal(before, after) {
		t.Error("a shell file was edited for an install the script did not make")
	}
	if _, err := os.Stat(o.Service.UnitPath()); err == nil {
		t.Error("the service file was left behind")
	}
}
