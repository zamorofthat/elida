package cli

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type runFunc = func(args []string, version string, stdout, stderr io.Writer) int

// commandHome is a set-up home whose control listener answers (or not), with
// every service command going to a fake runner and every path under temp
// folders, so these tests never reach launchctl, systemctl or a real home.
func commandHome(t *testing.T, healthy bool) (Home, *fakeRunner) {
	t.Helper()
	status := http.StatusOK
	if !healthy {
		status = http.StatusServiceUnavailable
	}
	srv := fakeControl{healthStatus: status, statsStatus: http.StatusOK, statsBody: realStatsBody}.serve(t)
	h, _ := statusHome(t, addrOf(srv))
	t.Setenv("ELIDA_HOME", h.Dir)
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)

	r := &fakeRunner{replies: map[string]fakeReply{}}
	prev, prevWait := newService, startWait
	newService = func(h Home) (*Service, error) {
		return &Service{Home: h, BinPath: "/x/elida", GOOS: "linux", UserHome: userHome, UID: 501, Run: r}, nil
	}
	startWait = 10 * time.Millisecond
	t.Cleanup(func() { newService, startWait = prev, prevWait })
	return h, r
}

func TestStartInstallsTheServiceAndReportsTheDashboard(t *testing.T) {
	_, r := commandHome(t, true)
	var out, errOut bytes.Buffer
	if code := runStart(nil, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	for _, want := range []string{"Installed the background service.", "ELIDA is running. Dashboard: http://127.0.0.1:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q lacks %q", out.String(), want)
		}
	}
	if r.indexOf("systemctl --user enable") < 0 {
		t.Errorf("the service was never enabled: %v", r.calls)
	}
}

func TestStartSaysWhenElidaDoesNotAnswer(t *testing.T) {
	commandHome(t, false)
	var out, errOut bytes.Buffer
	if code := runStart(nil, "v1", &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), "not answering yet") || !strings.Contains(out.String(), "elida doctor") {
		t.Errorf("output %q does not send the user to doctor", out.String())
	}
}

func TestStartWithoutSystemdExplainsHowToRunByHand(t *testing.T) {
	h, r := commandHome(t, true)
	r.replies["systemctl --user show-environment"] = fakeReply{err: errors.New("no bus")}
	var out, errOut bytes.Buffer
	if code := runStart(nil, "v1", &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no systemd user session") || !strings.Contains(errOut.String(), h.ConfigPath()) {
		t.Errorf("stderr %q does not explain running by hand", errOut.String())
	}
}

func TestServiceCommandsNeedASetUpHome(t *testing.T) {
	commandHome(t, true)
	t.Setenv("ELIDA_HOME", t.TempDir())
	for name, run := range map[string]runFunc{"start": runStart, "stop": runStop, "restart": runRestart, "update": runUpdate} {
		var out, errOut bytes.Buffer
		if code := run(nil, "v1", &out, &errOut); code != 1 {
			t.Errorf("%s: exit %d, want 1", name, code)
		}
		if !strings.Contains(errOut.String(), "fix: elida init") {
			t.Errorf("%s: stderr %q does not point at elida init", name, errOut.String())
		}
	}
}

func TestStopStopsTheService(t *testing.T) {
	_, r := commandHome(t, true)
	var out, errOut bytes.Buffer
	if code := runStop(nil, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "ELIDA is stopped.") {
		t.Errorf("output %q", out.String())
	}
	if r.indexOf("systemctl --user stop") < 0 {
		t.Errorf("stop never reached systemctl: %v", r.calls)
	}
}

func TestRestartReportsTheDashboard(t *testing.T) {
	commandHome(t, true)
	var out, errOut bytes.Buffer
	if code := runRestart(nil, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "ELIDA is running.") {
		t.Errorf("output %q", out.String())
	}
}

func TestRestartWithoutSystemdFails(t *testing.T) {
	_, r := commandHome(t, true)
	r.replies["systemctl --user show-environment"] = fakeReply{err: errors.New("no bus")}
	var out, errOut bytes.Buffer
	if code := runRestart(nil, "v1", &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no systemd user session") {
		t.Errorf("stderr %q", errOut.String())
	}
}

func TestServiceInstallThenUninstall(t *testing.T) {
	h, _ := commandHome(t, true)
	svc, err := newService(h)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := runService([]string{"install"}, "v1", &out, &errOut); code != 0 {
		t.Fatalf("install: exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "starts when you log in") {
		t.Errorf("install output %q", out.String())
	}
	if _, statErr := os.Stat(svc.UnitPath()); statErr != nil {
		t.Fatalf("no service file after install: %v", statErr)
	}

	out.Reset()
	if code := runService([]string{"uninstall"}, "v1", &out, &errOut); code != 0 {
		t.Fatalf("uninstall: exit %d, stderr %q", code, errOut.String())
	}
	if _, statErr := os.Stat(svc.UnitPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("service file still there after uninstall: %v", statErr)
	}
}

func TestServiceInstallWithoutSystemdStillSucceeds(t *testing.T) {
	_, r := commandHome(t, true)
	r.replies["systemctl --user show-environment"] = fakeReply{err: errors.New("no bus")}
	var out, errOut bytes.Buffer
	if code := runService([]string{"install"}, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, want 0 so the install script can finish; stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Run it yourself instead") {
		t.Errorf("output %q", out.String())
	}
}

func TestServiceInstallReportsAReplacedFile(t *testing.T) {
	h, _ := commandHome(t, true)
	svc, err := newService(h)
	if err != nil {
		t.Fatal(err)
	}
	staleFile(t, svc)
	var out, errOut bytes.Buffer
	if code := runService([]string{"install"}, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "saved as "+svc.UnitPath()+".bak") {
		t.Errorf("output %q does not name the backup", out.String())
	}
}

func TestServiceUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"install", "extra"}} {
		var out, errOut bytes.Buffer
		if code := runService(args, "v1", &out, &errOut); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestCommandsRejectUnknownFlags(t *testing.T) {
	for name, run := range map[string]runFunc{"doctor": runDoctor, "update": runUpdate, "uninstall": runUninstall} {
		var out, errOut bytes.Buffer
		if code := run([]string{"-no-such-flag"}, "v1", &out, &errOut); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
}

func TestDoctorCommandPrintsItsChecks(t *testing.T) {
	h, _ := commandHome(t, true)
	var out, errOut bytes.Buffer
	code := runDoctor(nil, "v1", &out, &errOut)
	if code != 0 && code != 1 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), h.ConfigPath()) {
		t.Errorf("doctor output does not mention the config it checked:\n%s", out.String())
	}
}

func TestUpdateCommandTellsOtherInstallsHowToUpdate(t *testing.T) {
	cases := []struct {
		name string
		info *InstallInfo
		want string
	}{
		{"no install record", nil, "run the installer again"},
		{"homebrew", &InstallInfo{Method: MethodBrew}, "brew upgrade --cask elida"},
		{"another copy", &InstallInfo{Method: MethodScript, Bin: "/somewhere/else/elida"}, "/somewhere/else/elida update"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := commandHome(t, true)
			if c.info != nil {
				if err := WriteInstallInfo(h, *c.info); err != nil {
					t.Fatal(err)
				}
			}
			var out, errOut bytes.Buffer
			if code := runUpdate(nil, "v1", &out, &errOut); code != 0 {
				t.Fatalf("exit %d, stderr %q", code, errOut.String())
			}
			if !strings.Contains(out.String(), c.want) {
				t.Errorf("output %q lacks %q", out.String(), c.want)
			}
		})
	}
}

func TestUninstallCommandRemovesTheInstalledCopyAndKeepsTheHome(t *testing.T) {
	h, _ := commandHome(t, true)
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Everything this command may remove must sit in a temp folder.
	for _, dir := range []string{h.Dir, userHome} {
		if !within(dir, os.TempDir()) && !within(dir, "/private"+os.TempDir()) {
			t.Fatalf("%s is not a temp folder; refusing to run uninstall against it", dir)
		}
	}
	bin := filepath.Join(t.TempDir(), "elida")
	if err = os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = WriteInstallInfo(h, InstallInfo{Method: MethodScript, Bin: bin}); err != nil {
		t.Fatal(err)
	}
	rc := filepath.Join(userHome, ".zshrc")
	if err = os.WriteFile(rc, []byte("alias ll='ls -l'\nexport PATH=\"/x:$PATH\" # added by the ELIDA installer\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if code := runUninstall(nil, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if _, statErr := os.Stat(bin); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the installed binary is still there: %v", statErr)
	}
	if _, statErr := os.Stat(h.ConfigPath()); statErr != nil {
		t.Errorf("uninstall without --purge removed the config: %v", statErr)
	}
	left, err := os.ReadFile(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(left) != "alias ll='ls -l'\n" {
		t.Errorf(".zshrc = %q, want only the user's own line", left)
	}
	for _, want := range []string{"Removed:", bin, "the PATH line in " + rc, "Kept:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestInitCommandRejectsAnUnknownMethod(t *testing.T) {
	commandHome(t, true)
	var out, errOut bytes.Buffer
	if code := runInit([]string{"--method", "floppy"}, "v1", &out, &errOut); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), `unknown --method "floppy"`) {
		t.Errorf("stderr %q", errOut.String())
	}
}

func TestInitCommandKeepsAnExistingConfig(t *testing.T) {
	h, _ := commandHome(t, true)
	var out, errOut bytes.Buffer
	if code := runInit(nil, "v1", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Kept your existing "+h.ConfigPath()) {
		t.Errorf("output %q", out.String())
	}
}

func TestDashboardAndLogsWithoutASetUpHome(t *testing.T) {
	commandHome(t, true)
	t.Setenv("ELIDA_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := runDashboard(nil, "v1", &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "elida init") {
		t.Errorf("dashboard: exit %d, stderr %q", code, errOut.String())
	}
	if code := runLogs([]string{"-no-such-flag"}, "v1", &out, &errOut); code != 2 {
		t.Errorf("logs: exit %d, want 2", code)
	}
}

func TestUpdateCommandSaysWhenAlreadyCurrent(t *testing.T) {
	h, _ := commandHome(t, true)
	bin, err := stableBinPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteInstallInfo(h, InstallInfo{Method: MethodScript, Bin: bin}); err != nil {
		t.Fatal(err)
	}
	// The same version as the running one: update returns before it
	// downloads or replaces anything.
	t.Setenv("ELIDA_INSTALL_VERSION", "v1.2.3")
	var out, errOut bytes.Buffer
	if code := runUpdate(nil, "1.2.3", &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "ELIDA 1.2.3 is already the latest version.") {
		t.Errorf("output %q", out.String())
	}
}

func TestPortHolderSeesAListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, isTCP := ln.Addr().(*net.TCPAddr)
	if !isTCP {
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	port := tcp.Port
	if _, _, ok := portHolder(port); !ok {
		t.Errorf("portHolder(%d) saw nothing while a listener was open", port)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := portHolder(port); ok {
		t.Errorf("portHolder(%d) still sees a listener after it closed", port)
	}
}

func TestNewServiceDescribesThisUserAndBinary(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	h := Home{Dir: filepath.Join(userHome, ".elida")}
	svc, err := NewService(h)
	if err != nil {
		t.Fatal(err)
	}
	if svc.UserHome != userHome || svc.UID != os.Getuid() || svc.Home != h {
		t.Errorf("service = %+v", svc)
	}
	if !filepath.IsAbs(svc.BinPath) {
		t.Errorf("BinPath %q is not absolute", svc.BinPath)
	}
}

func TestExecRunnerReturnsOutputAndFailure(t *testing.T) {
	out, err := execRunner{}.Run("echo", "hello")
	if err != nil || strings.TrimSpace(out) != "hello" {
		t.Errorf("echo: %q, %v", out, err)
	}
	if _, err := (execRunner{}).Run("false"); err == nil {
		t.Error("a failing command reported no error")
	}
}
