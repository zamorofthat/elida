package cli

import (
	"bytes"
	"encoding/xml"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files")

// fakeRunner records every command and answers from canned replies keyed by
// a prefix of the command line.
type fakeRunner struct {
	calls   []string
	replies map[string]fakeReply
	// hook, when set, answers first; ok false falls through to replies.
	hook func(line string) (reply fakeReply, ok bool)
}

type fakeReply struct {
	out string
	err error
}

func (f *fakeRunner) Run(name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, line)
	if f.hook != nil {
		if r, ok := f.hook(line); ok {
			return r.out, r.err
		}
	}
	for prefix, r := range f.replies {
		if strings.HasPrefix(line, prefix) {
			return r.out, r.err
		}
	}
	return "", nil
}

func (f *fakeRunner) indexOf(prefix string) int {
	for i, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func testService(t *testing.T, goos string) (*Service, *fakeRunner) {
	t.Helper()
	userHome := t.TempDir()
	r := &fakeRunner{replies: map[string]fakeReply{}}
	// The fake launchd never unloads anything on its own: do not wait the
	// real 40 seconds for it.
	prevPoll, prevWait := unloadPoll, unloadWait
	unloadPoll, unloadWait = time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { unloadPoll, unloadWait = prevPoll, prevWait })
	return &Service{
		Home:     Home{Dir: filepath.Join(userHome, ".elida")},
		BinPath:  filepath.Join(userHome, ".local", "bin", "elida"),
		GOOS:     goos,
		UserHome: userHome,
		UID:      501,
		Run:      r,
	}, r
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading golden (run with -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from golden.\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func fixedService(goos string) *Service {
	return &Service{Home: Home{Dir: "/h/.elida"}, BinPath: "/opt/x/bin/elida", GOOS: goos, UserHome: "/h", UID: 501}
}

func TestRenderDarwinGolden(t *testing.T) {
	got, err := fixedService("darwin").Render()
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "service_darwin.golden", got)
	for _, want := range []string{
		"<string>com.elida.proxy</string>",
		"<string>/opt/x/bin/elida</string>",
		"<string>-config</string>",
		"<string>/h/.elida/config.yaml</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>KeepAlive</key>\n\t<true/>",
		"<key>WorkingDirectory</key>\n\t<string>/h/.elida</string>",
		"<key>ELIDA_LOG_FILE</key>\n\t\t<string>/h/.elida/logs/elida.log</string>",
		"<key>StandardErrorPath</key>\n\t<string>/h/.elida/logs/elida.stderr.log</string>",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
}

func TestRenderLinuxGolden(t *testing.T) {
	got, err := fixedService("linux").Render()
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "service_linux.golden", got)
	for _, want := range []string{
		`ExecStart="/opt/x/bin/elida" "-config" "/h/.elida/config.yaml"`,
		"Restart=on-failure",
		"WorkingDirectory=/h/.elida",
		`Environment="ELIDA_LOG_FILE=/h/.elida/logs/elida.log"`,
		"WantedBy=default.target",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
}

// plistStrings returns the text of every <string> element, decoded.
func plistStrings(t *testing.T, plist []byte) []string {
	t.Helper()
	var out []string
	dec := xml.NewDecoder(bytes.NewReader(plist))
	dec.Strict = false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("plist is not well-formed XML: %v", err)
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "string" {
			var s string
			if err := dec.DecodeElement(&s, &se); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
	}
}

// systemdSplit splits an Exec line the way systemd does: whitespace
// separates words, double quotes group, backslash escapes inside quotes.
func systemdSplit(line string) []string {
	var words []string
	var cur strings.Builder
	inQuote, have := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inQuote && c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
		case c == '"':
			inQuote = !inQuote
			have = true
		case !inQuote && (c == ' ' || c == '\t'):
			if have {
				words = append(words, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteByte(c)
			have = true
		}
	}
	if have {
		words = append(words, cur.String())
	}
	return words
}

func unitValue(unit []byte, key string) string {
	for _, line := range strings.Split(string(unit), "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return v
		}
	}
	return ""
}

func TestRenderPathWithSpaces(t *testing.T) {
	const (
		home = `/Users/a b & "c"/.elida`
		bin  = `/Users/a b & "c"/.local/bin/elida`
	)
	for _, goos := range []string{"darwin", "linux"} {
		s := &Service{Home: Home{Dir: home}, BinPath: bin, GOOS: goos, UserHome: `/Users/a b & "c"`, UID: 501}
		got, err := s.Render()
		if err != nil {
			t.Fatal(err)
		}
		if goos == "darwin" {
			strs := plistStrings(t, got)
			for _, want := range []string{bin, home + "/config.yaml", home, home + "/logs/elida.log"} {
				found := false
				for _, s := range strs {
					found = found || s == want
				}
				if !found {
					t.Errorf("plist has no <string> equal to %q; strings: %q", want, strs)
				}
			}
			continue
		}
		words := systemdSplit(unitValue(got, "ExecStart"))
		want := []string{bin, "-config", home + "/config.yaml"}
		if len(words) != 3 || words[0] != want[0] || words[1] != want[1] || words[2] != want[2] {
			t.Errorf("ExecStart splits to %q; want %q", words, want)
		}
		env := systemdSplit(unitValue(got, "Environment"))
		if len(env) != 1 || env[0] != "ELIDA_LOG_FILE="+home+"/logs/elida.log" {
			t.Errorf("Environment splits to %q", env)
		}
	}
}

func TestRenderEscapesSystemdSpecifiers(t *testing.T) {
	s := &Service{Home: Home{Dir: "/h/100%/$x/.elida"}, BinPath: "/b/elida", GOOS: "linux", UserHome: "/h", UID: 1}
	got, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	exec := unitValue(got, "ExecStart")
	if !strings.Contains(exec, "100%%") || !strings.Contains(exec, "$$x") {
		t.Errorf("ExecStart does not escape %% and $: %s", exec)
	}
}

func TestInstallWritesAndLoads(t *testing.T) {
	t.Run("darwin", func(t *testing.T) {
		s, r := testService(t, "darwin")
		backup, err := s.Install()
		if err != nil || backup != "" {
			t.Fatalf("Install = %q, %v", backup, err)
		}
		want := filepath.Join(s.UserHome, "Library", "LaunchAgents", "com.elida.proxy.plist")
		if s.UnitPath() != want {
			t.Fatalf("UnitPath = %q, want %q", s.UnitPath(), want)
		}
		st, err := os.Stat(want)
		if err != nil || st.Mode().Perm() != 0o644 {
			t.Fatalf("plist: %v, mode %v", err, st.Mode())
		}
		if r.indexOf("launchctl bootstrap gui/501 "+want) < 0 {
			t.Errorf("no bootstrap call; calls: %q", r.calls)
		}
	})
	t.Run("linux", func(t *testing.T) {
		s, r := testService(t, "linux")
		if _, err := s.Install(); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(s.UserHome, ".config", "systemd", "user", "elida.service")
		if s.UnitPath() != want {
			t.Fatalf("UnitPath = %q, want %q", s.UnitPath(), want)
		}
		if _, err := os.Stat(want); err != nil {
			t.Fatal(err)
		}
		reload, enable := r.indexOf("systemctl --user daemon-reload"), r.indexOf("systemctl --user enable --now elida.service")
		if reload < 0 || enable < 0 || reload > enable {
			t.Errorf("want daemon-reload then enable --now; calls: %q", r.calls)
		}
	})
}

func TestInstallBacksUpForeignFile(t *testing.T) {
	s, _ := testService(t, "darwin")
	if err := os.MkdirAll(filepath.Dir(s.UnitPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := []byte("<plist>points at a checkout</plist>\n")
	if err := os.WriteFile(s.UnitPath(), foreign, 0o644); err != nil {
		t.Fatal(err)
	}
	backup, err := s.Install()
	if err != nil {
		t.Fatal(err)
	}
	if backup != s.UnitPath()+".bak" {
		t.Fatalf("backup = %q", backup)
	}
	if got, _ := os.ReadFile(backup); !bytes.Equal(got, foreign) {
		t.Errorf("backup does not hold the old file: %q", got)
	}
	want, _ := s.Render()
	if got, _ := os.ReadFile(s.UnitPath()); !bytes.Equal(got, want) {
		t.Error("the service file was not replaced")
	}

	// Installing again over our own file: no backup, and the backup from
	// before is left alone.
	backup, err = s.Install()
	if err != nil || backup != "" {
		t.Fatalf("second Install = %q, %v; want no backup", backup, err)
	}
	if got, _ := os.ReadFile(s.UnitPath() + ".bak"); !bytes.Equal(got, foreign) {
		t.Error("the earlier backup was overwritten")
	}
}

func TestInstallNoSystemd(t *testing.T) {
	s, r := testService(t, "linux")
	r.replies["systemctl --user show-environment"] = fakeReply{err: errors.New("Failed to connect to bus")}
	_, err := s.Install()
	if !errors.Is(err, ErrNoSystemd) {
		t.Fatalf("err = %v; want ErrNoSystemd", err)
	}
	if _, statErr := os.Stat(s.UnitPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("a unit file was written without systemd")
	}
}

func TestStartInstallsWhenMissing(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		s, _ := testService(t, goos)
		if err := s.Start(); err != nil {
			t.Fatalf("%s: %v", goos, err)
		}
		if _, err := os.Stat(s.UnitPath()); err != nil {
			t.Errorf("%s: Start did not install the service file: %v", goos, err)
		}
	}
}

func TestStartWhenInstalled(t *testing.T) {
	s, r := testService(t, "linux")
	if _, err := s.Install(); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if r.indexOf("systemctl --user start elida.service") < 0 {
		t.Errorf("calls: %q", r.calls)
	}

	d, dr := testService(t, "darwin")
	if _, err := d.Install(); err != nil {
		t.Fatal(err)
	}
	// Installed but not loaded (after `elida stop`): start must load it again.
	dr.replies["launchctl print"] = fakeReply{err: errors.New("Could not find service")}
	dr.calls = nil
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if dr.indexOf("launchctl bootstrap gui/501 "+d.UnitPath()) < 0 {
		t.Errorf("calls: %q", dr.calls)
	}
}

func TestStopAndRestart(t *testing.T) {
	d, dr := testService(t, "darwin")
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	if dr.indexOf("launchctl bootout gui/501/com.elida.proxy") < 0 {
		t.Errorf("stop calls: %q", dr.calls)
	}
	if _, err := d.Install(); err != nil {
		t.Fatal(err)
	}
	dr.replies["launchctl print"] = fakeReply{out: "state = running"}
	dr.calls = nil
	if err := d.Restart(); err != nil {
		t.Fatal(err)
	}
	if dr.indexOf("launchctl kickstart -k gui/501/com.elida.proxy") < 0 {
		t.Errorf("restart calls: %q", dr.calls)
	}

	l, lr := testService(t, "linux")
	if _, err := l.Install(); err != nil {
		t.Fatal(err)
	}
	lr.calls = nil
	if err := l.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := l.Restart(); err != nil {
		t.Fatal(err)
	}
	if lr.indexOf("systemctl --user stop elida.service") < 0 || lr.indexOf("systemctl --user restart elida.service") < 0 {
		t.Errorf("calls: %q", lr.calls)
	}
}

func TestUninstallRemovesFile(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		s, r := testService(t, goos)
		if _, err := s.Install(); err != nil {
			t.Fatal(err)
		}
		r.calls = nil
		r.replies["launchctl print"] = fakeReply{out: "Could not find service", err: errors.New("exit status 113")}
		if err := s.Uninstall(); err != nil {
			t.Fatalf("%s: %v", goos, err)
		}
		if _, err := os.Stat(s.UnitPath()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: service file still present", goos)
		}
		stop := "launchctl bootout gui/501/com.elida.proxy"
		if goos == "linux" {
			stop = "systemctl --user disable --now elida.service"
		}
		if r.indexOf(stop) < 0 {
			t.Errorf("%s: calls: %q", goos, r.calls)
		}
		// Uninstalling what is not installed is not an error.
		if err := s.Uninstall(); err != nil {
			t.Errorf("%s: second Uninstall: %v", goos, err)
		}
	}
}

func TestStateParsing(t *testing.T) {
	d, dr := testService(t, "darwin")
	st, err := d.State()
	if err != nil || st.Installed || st.Running {
		t.Fatalf("nothing installed: %+v, %v", st, err)
	}
	if _, err := d.Install(); err != nil {
		t.Fatal(err)
	}
	dr.replies["launchctl print gui/501/com.elida.proxy"] = fakeReply{out: "com.elida.proxy = {\n\tstate = running\n\tpid = 42\n}"}
	if st, _ := d.State(); !st.Installed || !st.Running {
		t.Errorf("running: %+v", st)
	}
	dr.replies["launchctl print gui/501/com.elida.proxy"] = fakeReply{out: "com.elida.proxy = {\n\tstate = waiting\n}"}
	if st, _ := d.State(); !st.Installed || st.Running {
		t.Errorf("waiting: %+v", st)
	}
	dr.replies["launchctl print gui/501/com.elida.proxy"] = fakeReply{err: errors.New("Could not find service")}
	if st, _ := d.State(); !st.Installed || st.Running {
		t.Errorf("not loaded: %+v", st)
	}

	l, lr := testService(t, "linux")
	if _, err := l.Install(); err != nil {
		t.Fatal(err)
	}
	lr.replies["systemctl --user is-active elida.service"] = fakeReply{out: "active\n"}
	if st, _ := l.State(); !st.Installed || !st.Running {
		t.Errorf("active: %+v", st)
	}
	lr.replies["systemctl --user is-active elida.service"] = fakeReply{out: "inactive\n", err: errors.New("exit status 3")}
	if st, _ := l.State(); !st.Installed || st.Running {
		t.Errorf("inactive: %+v", st)
	}
}

func TestUnsupportedOS(t *testing.T) {
	s, _ := testService(t, "windows")
	if _, err := s.Install(); err == nil {
		t.Error("Install on an unsupported system must fail")
	}
}

// staleFile puts a service file at the service path that is not the one
// this ELIDA would write: an older install's, or the developer script's.
func staleFile(t *testing.T, s *Service) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.UnitPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := []byte("points at a checkout on port 8080\n")
	if err := os.WriteFile(s.UnitPath(), stale, 0o644); err != nil {
		t.Fatal(err)
	}
	return stale
}

func TestStartAndRestartReplaceAStaleServiceFile(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		for name, act := range map[string]func(*Service) error{"start": (*Service).Start, "restart": (*Service).Restart} {
			t.Run(goos+"/"+name, func(t *testing.T) {
				s, _ := testService(t, goos)
				stale := staleFile(t, s)
				if err := act(s); err != nil {
					t.Fatal(err)
				}
				want, _ := s.Render()
				if got, _ := os.ReadFile(s.UnitPath()); !bytes.Equal(got, want) {
					t.Errorf("the stale service file is still in place: %q", got)
				}
				if got, _ := os.ReadFile(s.UnitPath() + ".bak"); !bytes.Equal(got, stale) {
					t.Errorf("the stale file was not kept as .bak: %q", got)
				}
			})
		}
	}
}

// On Linux, enabling an already-running unit does not restart it, so a
// changed unit file would keep the old process.
func TestInstallRestartsARunningLinuxServiceWhenTheFileChanged(t *testing.T) {
	s, r := testService(t, "linux")
	staleFile(t, s)
	if _, err := s.Install(); err != nil {
		t.Fatal(err)
	}
	reload, restart := r.indexOf("systemctl --user daemon-reload"), r.indexOf("systemctl --user restart elida.service")
	if reload < 0 || restart < 0 || reload > restart {
		t.Errorf("want daemon-reload then restart; calls: %q", r.calls)
	}
}

// launchdDraining makes the fake launchd keep the service loaded for n
// `print` calls after a bootout, as it does while ELIDA drains requests.
func launchdDraining(r *fakeRunner, n int) {
	loaded, left := true, -1
	r.hook = func(line string) (fakeReply, bool) {
		switch {
		case strings.HasPrefix(line, "launchctl bootout"):
			left = n
			return fakeReply{out: "Operation now in progress", err: errors.New("exit status 36")}, true
		case strings.HasPrefix(line, "launchctl print"):
			if left > 0 {
				left--
			} else if left == 0 {
				loaded = false
			}
			if !loaded {
				return fakeReply{err: errors.New("exit status 113")}, true
			}
			return fakeReply{out: "state = running"}, true
		case strings.HasPrefix(line, "launchctl bootstrap"):
			if loaded {
				return fakeReply{out: "Bootstrap failed: 5: Input/output error", err: errors.New("exit status 5")}, true
			}
			loaded, left = true, -1
		}
		return fakeReply{}, false
	}
}

// patientUnload gives the fake launchd time to finish draining. Call it
// after testService, which sets a wait too short for that.
func patientUnload() { unloadPoll, unloadWait = time.Millisecond, 5*time.Second }

func TestInstallWaitsForTheOldInstanceToFinish(t *testing.T) {
	s, r := testService(t, "darwin")
	patientUnload()
	staleFile(t, s)
	launchdDraining(r, 20) // far more than bootstrap's own few retries
	if _, err := s.Install(); err != nil {
		t.Fatalf("Install failed while the old instance was still shutting down: %v", err)
	}
}

func TestStopWaitsForTheServiceToUnload(t *testing.T) {
	s, r := testService(t, "darwin")
	patientUnload()
	if _, err := s.Install(); err != nil {
		t.Fatal(err)
	}
	launchdDraining(r, 20)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop reported a failure while ELIDA was shutting down: %v", err)
	}
	if _, isLoaded := s.loaded(); isLoaded {
		t.Error("Stop returned before the service was unloaded")
	}
}

func TestUninstallKeepsUnitOnStopFailure(t *testing.T) {
	for _, osName := range []string{"linux", "darwin"} {
		s, r := testService(t, osName)
		if _, err := s.Install(); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{"launchctl bootout", "systemctl --user disable"} {
			r.replies[cmd] = fakeReply{err: errors.New("denied")}
		}
		if err := s.Uninstall(); err == nil {
			t.Errorf("%s ignored stop failure", osName)
		}
		if _, err := os.Stat(s.UnitPath()); err != nil {
			t.Error(err)
		}
	}
}

func TestUninstallRequiresConfirmedShutdown(t *testing.T) {
	s, r := testService(t, "darwin")
	if _, err := s.Install(); err != nil {
		t.Fatal(err)
	}
	r.replies["launchctl bootout"] = fakeReply{err: errors.New("denied")}
	r.replies["launchctl print"] = fakeReply{err: errors.New("denied")}
	if err := s.Uninstall(); err == nil {
		t.Fatal("treated an inaccessible service as unloaded")
	}
}

// The installer smoke test uses a temporary HOME. The systemd user manager
// still searches the login home, so the file can exist without a loaded unit.
func TestUninstallAfterSystemdCouldNotEnableUnit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       fakeReply
		wantRemoved bool
	}{
		{"missing and inactive", fakeReply{out: "LoadState=not-found\nActiveState=inactive\n"}, true},
		{"still active", fakeReply{out: "ActiveState=active\nLoadState=not-found\n"}, false},
		{"loaded", fakeReply{out: "LoadState=loaded\nActiveState=inactive\n"}, false},
		{"manager unavailable", fakeReply{err: errors.New("no bus")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, r := testService(t, "linux")
			r.replies["systemctl --user enable --now elida.service"] = fakeReply{out: "Failed to enable unit: Unit elida.service does not exist", err: errors.New("exit status 1")}
			if _, err := svc.Install(); err == nil || !svc.fileExists() {
				t.Fatalf("expected a failed install with a unit file, got %v", err)
			}
			r.replies["systemctl --user disable --now elida.service"] = fakeReply{out: "Failed to disable unit: Unit elida.service does not exist", err: errors.New("exit status 1")}
			r.replies["systemctl --user show --property=LoadState,ActiveState elida.service"] = tc.state
			err := svc.Uninstall()
			if (err == nil) != tc.wantRemoved || svc.fileExists() == tc.wantRemoved {
				t.Fatalf("uninstall error = %v, unit remains = %v", err, svc.fileExists())
			}
		})
	}
}
