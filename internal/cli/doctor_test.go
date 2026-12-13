package cli

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// healthyEnv is a DoctorEnv in which every check passes: a real config in a
// temp home, a fake control listener that answers, an installed and running
// fake service, and stubs for everything outside the process.
func healthyEnv(t *testing.T) (DoctorEnv, *fakeRunner) {
	t.Helper()
	srv := fakeControl{healthStatus: 200, statsStatus: 200, statsBody: realStatsBody}.serve(t)
	h, _ := statusHome(t, addrOf(srv))
	if err := os.MkdirAll(h.DataDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteInstallInfo(h, InstallInfo{Method: MethodScript, Version: "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	svc, r := testService(t, "linux")
	svc.Home = h
	if _, err := svc.Install(); err != nil {
		t.Fatal(err)
	}
	r.replies["systemctl --user is-active elida.service"] = fakeReply{out: "active\n"}
	return DoctorEnv{
		Home:       h,
		Service:    svc,
		Version:    "1.2.3",
		LookPath:   func(string) (string, error) { return "/home/u/.local/bin/elida", nil },
		PortHolder: func(int) (int, string, bool) { return 100, "elida", true },
		FreeBytes:  func(string) (uint64, error) { return 50 << 30, nil },
		Dial:       func(string) error { return nil },
		Client:     srv.Client(),
		Latest:     func() (string, error) { t.Error("Latest called without --online"); return "", nil },
	}, r
}

func findCheck(t *testing.T, checks []Check, name string) Check {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check named %q; have %q", name, checkNames(checks))
	return Check{}
}

func checkNames(checks []Check) []string {
	var names []string
	for _, c := range checks {
		names = append(names, c.Name)
	}
	return names
}

func wantFailure(t *testing.T, c Check, problemHas, fixHas string) {
	t.Helper()
	if c.OK {
		t.Fatalf("check %q passed; want it to fail", c.Name)
	}
	if !strings.Contains(c.Problem, problemHas) {
		t.Errorf("%q problem = %q; want it to contain %q", c.Name, c.Problem, problemHas)
	}
	if !strings.Contains(c.Fix, fixHas) {
		t.Errorf("%q fix = %q; want it to contain %q", c.Name, c.Fix, fixHas)
	}
}

func controlPort(t *testing.T, h Home) int {
	t.Helper()
	_, control, err := LoadAddrs(h)
	if err != nil {
		t.Fatal(err)
	}
	_, p, _ := net.SplitHostPort(control)
	port, _ := strconv.Atoi(p)
	return port
}

func TestDoctorAllGreen(t *testing.T) {
	env, _ := healthyEnv(t)
	for _, c := range RunDoctor(env) {
		if !c.OK {
			t.Errorf("check %q failed: %s (fix: %s)", c.Name, c.Problem, c.Fix)
		}
	}
}

func TestDoctorBinaryNotOnPath(t *testing.T) {
	env, _ := healthyEnv(t)
	env.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	wantFailure(t, findCheck(t, RunDoctor(env), "elida command"), "PATH", "export PATH=")
}

func TestDoctorConfigMissing(t *testing.T) {
	env, _ := healthyEnv(t)
	if err := os.Remove(env.Home.ConfigPath()); err != nil {
		t.Fatal(err)
	}
	checks := RunDoctor(env)
	wantFailure(t, findCheck(t, checks, "config"), env.Home.ConfigPath(), "elida init")
	// Nothing downstream can be judged without a config, and reporting it
	// as a string of failures would bury the one real problem.
	if len(checks) > 3 {
		t.Errorf("with no config, later checks should be skipped; got %q", checkNames(checks))
	}
}

func TestDoctorConfigInvalid(t *testing.T) {
	env, _ := healthyEnv(t)
	if err := os.WriteFile(env.Home.ConfigPath(), []byte("listen: \"not an address\"\npolicy:\n  mode: sideways\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := findCheck(t, RunDoctor(env), "config")
	wantFailure(t, c, "", env.Home.ConfigPath())
	if c.Problem == "" {
		t.Error("an invalid config must say what is wrong")
	}
}

func TestDoctorServiceNotInstalled(t *testing.T) {
	env, _ := healthyEnv(t)
	if err := os.Remove(env.Service.UnitPath()); err != nil {
		t.Fatal(err)
	}
	wantFailure(t, findCheck(t, RunDoctor(env), "background service"), "not installed", "elida service install")
}

func TestDoctorServiceStopped(t *testing.T) {
	env, r := healthyEnv(t)
	r.replies["systemctl --user is-active elida.service"] = fakeReply{out: "inactive\n", err: errors.New("exit status 3")}
	env.Client = downClient()
	env.PortHolder = func(int) (int, string, bool) { return 0, "", false }
	wantFailure(t, findCheck(t, RunDoctor(env), "background service"), "not running", "elida start")
}

// Someone running `elida -config ...` by hand has a stopped service and a
// working ELIDA. That is a choice, not a fault.
func TestDoctorServiceStoppedButAnswering(t *testing.T) {
	env, r := healthyEnv(t)
	r.replies["systemctl --user is-active elida.service"] = fakeReply{out: "inactive\n", err: errors.New("exit status 3")}
	if c := findCheck(t, RunDoctor(env), "background service"); !c.OK {
		t.Errorf("check failed while ELIDA is answering: %+v", c)
	}
}

func TestDoctorPortHeldByOther(t *testing.T) {
	env, _ := healthyEnv(t)
	// ELIDA does not answer, and something else is listening on its port.
	port := controlPort(t, env.Home)
	env.Client = downClient()
	env.PortHolder = func(p int) (int, string, bool) {
		if p == port {
			return 4242, "nginx", true
		}
		return 0, "", false
	}
	c := findCheck(t, RunDoctor(env), "ports")
	wantFailure(t, c, strconv.Itoa(port), "elida init")
	for _, want := range []string{"4242", "nginx"} {
		if !strings.Contains(c.Problem, want) {
			t.Errorf("problem %q does not name %q", c.Problem, want)
		}
	}
	// The health check must not also fire with a generic message.
	if h := findCheck(t, RunDoctor(env), "health"); !h.OK && strings.Contains(h.Fix, "elida restart") {
		t.Errorf("health check suggests a restart while another program holds the port: %q", h.Fix)
	}
}

func TestDoctorHealthFailsPortFree(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Client = downClient()
	env.PortHolder = func(int) (int, string, bool) { return 0, "", false }
	checks := RunDoctor(env)
	if c := findCheck(t, checks, "ports"); !c.OK {
		t.Errorf("ports check failed with free ports: %s", c.Problem)
	}
	c := findCheck(t, checks, "health")
	wantFailure(t, c, "not answering", "elida restart")
	if !strings.Contains(c.Fix, "elida logs") {
		t.Errorf("fix %q does not mention elida logs", c.Fix)
	}
}

func TestDoctorDatabaseNotWritable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	env, _ := healthyEnv(t)
	if err := os.Chmod(env.Home.DataDir(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(env.Home.DataDir(), 0o700) })
	wantFailure(t, findCheck(t, RunDoctor(env), "history database"), env.Home.DataDir(), "chmod")
}

func TestDoctorLowDisk(t *testing.T) {
	env, _ := healthyEnv(t)
	env.FreeBytes = func(string) (uint64, error) { return 200 << 20, nil }
	wantFailure(t, findCheck(t, RunDoctor(env), "disk space"), "200 MB", "")
}

func TestDoctorBackendUnreachable(t *testing.T) {
	env, _ := healthyEnv(t)
	var dialed string
	env.Dial = func(hostport string) error { dialed = hostport; return errors.New("no route to host") }
	c := findCheck(t, RunDoctor(env), "backend")
	if c.OK || !strings.Contains(c.Problem, dialed) || dialed == "" {
		t.Errorf("check = %+v, dialed %q; want a failure naming the host", c, dialed)
	}
}

func TestDoctorOldShellExport(t *testing.T) {
	env, _ := healthyEnv(t)
	rc := filepath.Join(t.TempDir(), ".zshrc")
	// Exactly what the old developer script appended.
	content := "alias ll='ls -l'\n\n# ELIDA proxy - Route AI tools through ELIDA\nexport ANTHROPIC_BASE_URL=http://localhost:8080\n# export OPENAI_BASE_URL=http://localhost:8080\n"
	if err := os.WriteFile(rc, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	env.ShellFiles = []string{rc, filepath.Join(t.TempDir(), "missing")}
	c := findCheck(t, RunDoctor(env), "shell startup files")
	wantFailure(t, c, "8080", rc)
	if !strings.Contains(c.Fix, "export ANTHROPIC_BASE_URL=http://localhost:8080") {
		t.Errorf("fix does not list the line to delete: %q", c.Fix)
	}
	if got, _ := os.ReadFile(rc); string(got) != content {
		t.Error("doctor edited the shell startup file; it must only report")
	}
}

// A commented-out export does nothing, so it is not worth a warning.
func TestDoctorCommentedShellExportIsFine(t *testing.T) {
	env, _ := healthyEnv(t)
	rc := filepath.Join(t.TempDir(), ".zshrc")
	if err := os.WriteFile(rc, []byte("# export ANTHROPIC_BASE_URL=http://localhost:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.ShellFiles = []string{rc}
	if c := findCheck(t, RunDoctor(env), "shell startup files"); !c.OK {
		t.Errorf("check failed on a commented-out line: %+v", c)
	}
}

func TestDoctorOnline(t *testing.T) {
	env, _ := healthyEnv(t)
	env.Online = true
	env.Latest = func() (string, error) { return "v1.3.0", nil }
	wantFailure(t, findCheck(t, RunDoctor(env), "version"), "1.3.0", "elida update")

	if err := WriteInstallInfo(env.Home, InstallInfo{Method: MethodBrew}); err != nil {
		t.Fatal(err)
	}
	wantFailure(t, findCheck(t, RunDoctor(env), "version"), "1.3.0", "brew upgrade --cask elida")

	env.Latest = func() (string, error) { return "v1.2.3", nil }
	if c := findCheck(t, RunDoctor(env), "version"); !c.OK {
		t.Errorf("up to date, but the check failed: %+v", c)
	}
}

func TestDoctorOfflineSkipsVersion(t *testing.T) {
	env, _ := healthyEnv(t) // its Latest fails the test if called
	for _, c := range RunDoctor(env) {
		if c.Name == "version" {
			t.Error("the version check ran without --online")
		}
	}
}

func TestDoctorCommandExitCode(t *testing.T) {
	var out bytes.Buffer
	if code := printChecks(&out, []Check{{Name: "a", OK: true}, {Name: "b", OK: false, Problem: "broken", Fix: "elida fix-it"}}); code != 1 {
		t.Errorf("code = %d; want 1 when a check fails", code)
	}
	for _, want := range []string{"✓ a", "✗ b: broken", "fix: elida fix-it"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if code := printChecks(&out, []Check{{Name: "a", OK: true}}); code != 0 {
		t.Errorf("code = %d; want 0 when every check passes", code)
	}
}

func TestNewerVersion(t *testing.T) {
	for _, tc := range []struct {
		latest, current string
		want            bool
	}{
		{"v1.3.0", "1.2.3", true},
		{"1.2.10", "1.2.9", true},
		{"v1.2.3", "1.2.3", false},
		{"v1.2.3", "v1.3.0", false},
		{"v1.3.0", "dev", false}, // a development build is never "out of date"
		{"garbage", "1.2.3", false},
	} {
		if got := newerVersion(tc.latest, tc.current); got != tc.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}
