package cli

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// The background service has one identity on every install channel, so the
// install script, Homebrew and a hand-placed binary all manage the same one.
const (
	launchdLabel = "com.elida.proxy"
	systemdUnit  = "elida.service"
)

//go:embed service_darwin.tmpl
var darwinTemplate string

//go:embed service_linux.tmpl
var linuxTemplate string

// Runner runs an external command. Tests replace it so they never touch the
// real launchctl or systemctl.
type Runner interface {
	Run(name string, args ...string) (output string, err error)
}

type execRunner struct{}

func (execRunner) Run(name string, args ...string) (string, error) {
	out, err := exec.CommandContext(context.Background(), name, args...).CombinedOutput() // #nosec G204 -- fixed service-manager commands
	return string(out), err
}

// Service is ELIDA's per-user background service: a LaunchAgent on macOS, a
// systemd user unit on Linux. It runs `elida -config <home>/config.yaml`.
type Service struct {
	Home     Home
	BinPath  string // absolute path the service executes
	GOOS     string // "darwin" or "linux"
	UserHome string
	UID      int
	Run      Runner
}

// ServiceState is what the service manager reports.
type ServiceState struct {
	Installed bool // the service file exists
	Running   bool // the service manager says the process is up
}

// ErrNoSystemd means this Linux system has no systemd user session, so there
// is nothing to install a service into.
var ErrNoSystemd = errors.New("systemd user services are not available")

// NewService describes the service for the running binary and current user.
func NewService(h Home) (*Service, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("finding your home folder: %w", err)
	}
	bin, err := stableBinPath()
	if err != nil {
		return nil, err
	}
	return &Service{Home: h, BinPath: bin, GOOS: runtime.GOOS, UserHome: userHome, UID: os.Getuid(), Run: execRunner{}}, nil
}

// stableBinPath is the path the service should execute. When the running
// binary is reached through a symlink on PATH (Homebrew links its bin folder
// to a versioned folder), the symlink is the stable name: it survives an
// upgrade, where the resolved path does not.
func stableBinPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("finding the elida binary: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		resolved = exe
	}
	if onPath, err := exec.LookPath("elida"); err == nil {
		if target, err := filepath.EvalSymlinks(onPath); err == nil && target == resolved {
			if abs, err := filepath.Abs(onPath); err == nil {
				return abs, nil
			}
		}
	}
	return exe, nil
}

// UnitPath is where the service file lives.
func (s *Service) UnitPath() string {
	if s.GOOS == "darwin" {
		return filepath.Join(s.UserHome, "Library", "LaunchAgents", launchdLabel+".plist")
	}
	return filepath.Join(s.UserHome, ".config", "systemd", "user", systemdUnit)
}

func (s *Service) supported() error {
	if s.GOOS != "darwin" && s.GOOS != "linux" {
		return fmt.Errorf("a background service is not supported on %s", s.GOOS)
	}
	return nil
}

// Render returns the service file's contents.
func (s *Service) Render() ([]byte, error) {
	if err := s.supported(); err != nil {
		return nil, err
	}
	src := linuxTemplate
	if s.GOOS == "darwin" {
		src = darwinTemplate
	}
	tmpl, err := template.New("service").Funcs(template.FuncMap{
		"xml":        xmlEscape,
		"execArg":    systemdExecArg,
		"envArg":     systemdEnvArg,
		"specifiers": systemdSpecifiers,
	}).Parse(src)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, map[string]string{
		"Label":      launchdLabel,
		"BinPath":    s.BinPath,
		"ConfigPath": s.Home.ConfigPath(),
		"HomeDir":    s.Home.Dir,
		"LogPath":    s.Home.LogPath(),
		"StderrPath": s.Home.StderrLogPath(),
	})
	return buf.Bytes(), err
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

// systemdSpecifiers escapes "%", which systemd expands in every setting.
func systemdSpecifiers(s string) string { return strings.ReplaceAll(s, "%", "%%") }

func systemdQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// systemdExecArg quotes one ExecStart argument. Exec lines also expand "$".
func systemdExecArg(s string) string {
	return systemdQuote(strings.ReplaceAll(systemdSpecifiers(s), "$", "$$"))
}

// systemdEnvArg quotes one Environment= assignment, where "$" is literal.
func systemdEnvArg(s string) string { return systemdQuote(systemdSpecifiers(s)) }

// How long to wait for launchd to finish unloading the service. ELIDA takes
// up to 30 seconds to drain requests in flight when it is asked to stop.
var (
	unloadPoll = 250 * time.Millisecond
	unloadWait = 40 * time.Second
)

func (s *Service) domain() string { return "gui/" + strconv.Itoa(s.UID) }
func (s *Service) target() string { return s.domain() + "/" + launchdLabel }

func (s *Service) systemctl(args ...string) (string, error) {
	return s.Run.Run("systemctl", append([]string{"--user"}, args...)...)
}

func (s *Service) loaded() (output string, ok bool) {
	out, err := s.Run.Run("launchctl", "print", s.target())
	return out, err == nil
}

// bootstrap loads the LaunchAgent. launchd can refuse for a moment while a
// previous instance is still shutting down, so it is tried a few times.
func (s *Service) bootstrap() error {
	var out string
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if out, err = s.Run.Run("launchctl", "bootstrap", s.domain(), s.UnitPath()); err == nil {
			return nil
		}
		time.Sleep(400 * time.Millisecond)
	}
	return fmt.Errorf("loading the service: %w: %s", err, strings.TrimSpace(out))
}

// Install writes the service file and loads it, which also starts ELIDA. If
// a different file is already at the service path (an older install, or the
// developer script's), it is kept beside it as <path>.bak and that path is
// returned, so nothing of the user's is lost silently.
func (s *Service) Install() (backupPath string, err error) {
	want, err := s.Render()
	if err != nil {
		return "", err
	}
	if s.GOOS == "linux" {
		if _, err := s.systemctl("show-environment"); err != nil {
			return "", ErrNoSystemd
		}
	}

	path := s.UnitPath()
	existing, readErr := os.ReadFile(path) // #nosec G304 -- the fixed service file path in the user's own home
	changed := readErr != nil || !bytes.Equal(existing, want)
	if readErr == nil && changed {
		backupPath = path + ".bak"
		if err := os.WriteFile(backupPath, existing, 0o644); err != nil { // #nosec G306 G703 -- the fixed service file path; world-readable by convention
			return "", fmt.Errorf("saving the existing service file: %w", err)
		}
	}
	if changed {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { // #nosec G301 -- standard per-user service folder
			return "", err
		}
		if err := os.WriteFile(path, want, 0o644); err != nil { // #nosec G306 G703 -- the fixed service file path; world-readable by convention
			return "", fmt.Errorf("writing %s: %w", path, err)
		}
	}

	if s.GOOS == "darwin" {
		if _, isLoaded := s.loaded(); isLoaded {
			if !changed {
				return backupPath, nil
			}
			// The old instance may take a while to drain its requests;
			// launchd refuses to load the new file until it is gone.
			_, _ = s.Run.Run("launchctl", "bootout", s.target())
			s.waitUnloaded()
		}
		return backupPath, s.bootstrap()
	}
	if out, err := s.systemctl("daemon-reload"); err != nil {
		return backupPath, fmt.Errorf("reloading systemd: %w: %s", err, strings.TrimSpace(out))
	}
	if out, err := s.systemctl("enable", "--now", systemdUnit); err != nil {
		return backupPath, fmt.Errorf("enabling the service: %w: %s", err, strings.TrimSpace(out))
	}
	if backupPath != "" {
		// Enabling a unit that is already running leaves the old process
		// in place, so a replaced file needs an explicit restart.
		if out, err := s.systemctl("restart", systemdUnit); err != nil {
			return backupPath, fmt.Errorf("restarting the service: %w: %s", err, strings.TrimSpace(out))
		}
	}
	return backupPath, nil
}

// waitUnloaded waits for launchd to finish unloading the service and
// reports whether it did.
func (s *Service) waitUnloaded() bool {
	for deadline := time.Now().Add(unloadWait); ; {
		if _, isLoaded := s.loaded(); !isLoaded {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(unloadPoll)
	}
}

// stale reports whether the service file is not the one this ELIDA writes:
// left by the developer script or an older install, or pointing at a binary
// or home folder that has since moved.
func (s *Service) stale() bool {
	want, err := s.Render()
	if err != nil {
		return false
	}
	have, err := os.ReadFile(s.UnitPath())
	return err == nil && !bytes.Equal(have, want)
}

func (s *Service) fileExists() bool {
	_, err := os.Stat(s.UnitPath())
	return err == nil
}

func (s *Service) systemdUnitAbsent() bool {
	out, err := s.systemctl("show", "--property=LoadState,ActiveState", systemdUnit)
	if err != nil {
		return false
	}
	properties := strings.Split(out, "\n")
	return slices.Contains(properties, "LoadState=not-found") && slices.Contains(properties, "ActiveState=inactive")
}

// Uninstall stops the service and removes its file. It is not an error if
// the service was never installed.
func (s *Service) Uninstall() error {
	if err := s.supported(); err != nil {
		return err
	}
	installed := s.fileExists()
	if s.GOOS == "darwin" {
		// A bootout can be in progress or the service can already be gone.
		// Only a confirmed missing job makes it safe to remove the plist.
		out, stopErr := s.Run.Run("launchctl", "bootout", s.target())
		for deadline := time.Now().Add(unloadWait); ; {
			status, err := s.Run.Run("launchctl", "print", s.target())
			if err != nil {
				if strings.Contains(status, "Could not find service") {
					break
				}
				return fmt.Errorf("checking service shutdown: %w: %s", err, strings.TrimSpace(status))
			}
			if time.Now().After(deadline) {
				if stopErr != nil {
					return fmt.Errorf("stopping the service: %w: %s", stopErr, strings.TrimSpace(out))
				}
				return fmt.Errorf("service is still loaded after bootout")
			}
			time.Sleep(unloadPoll)
		}
	} else if installed {
		// A failed enable can leave a file outside the user manager's
		// search path. Only a confirmed absent, inactive unit is safe to ignore.
		if out, err := s.systemctl("disable", "--now", systemdUnit); err != nil && !s.systemdUnitAbsent() {
			return fmt.Errorf("disabling the service: %w: %s", err, strings.TrimSpace(out))
		}
	}
	if err := os.Remove(s.UnitPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing %s: %w", s.UnitPath(), err)
	}
	if s.GOOS == "linux" && installed {
		if out, err := s.systemctl("daemon-reload"); err != nil {
			return fmt.Errorf("reloading service manager: %w: %s", err, strings.TrimSpace(out))
		}
	}
	return nil
}

// Start starts the service, installing it first when it is missing.
func (s *Service) Start() error {
	if err := s.supported(); err != nil {
		return err
	}
	if !s.fileExists() || s.stale() {
		_, err := s.Install()
		return err
	}
	if s.GOOS == "darwin" {
		if _, isLoaded := s.loaded(); !isLoaded {
			return s.bootstrap()
		}
		if out, err := s.Run.Run("launchctl", "kickstart", s.target()); err != nil {
			return fmt.Errorf("starting the service: %w: %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	if out, err := s.systemctl("start", systemdUnit); err != nil {
		return fmt.Errorf("starting the service: %w: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// Stop stops the service until the next `elida start` or login.
func (s *Service) Stop() error {
	if err := s.supported(); err != nil {
		return err
	}
	if s.GOOS == "darwin" {
		// A KeepAlive agent restarts when killed, so stopping means
		// unloading it; the file stays, and login loads it again.
		// bootout can return "in progress" while ELIDA drains its requests.
		if out, err := s.Run.Run("launchctl", "bootout", s.target()); err != nil && !s.waitUnloaded() {
			return fmt.Errorf("stopping the service: %w: %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	if out, err := s.systemctl("stop", systemdUnit); err != nil {
		return fmt.Errorf("stopping the service: %w: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// Restart restarts the service, starting it if it was stopped.
func (s *Service) Restart() error {
	if err := s.supported(); err != nil {
		return err
	}
	if !s.fileExists() || s.stale() {
		// Installing over a stale file reloads the service, which restarts it.
		return s.Start()
	}
	if s.GOOS == "darwin" {
		if _, isLoaded := s.loaded(); !isLoaded {
			return s.bootstrap()
		}
		if out, err := s.Run.Run("launchctl", "kickstart", "-k", s.target()); err != nil {
			return fmt.Errorf("restarting the service: %w: %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	if out, err := s.systemctl("restart", systemdUnit); err != nil {
		return fmt.Errorf("restarting the service: %w: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// State reports whether the service is installed and running.
func (s *Service) State() (ServiceState, error) {
	if err := s.supported(); err != nil {
		return ServiceState{}, err
	}
	st := ServiceState{Installed: s.fileExists()}
	if !st.Installed {
		return st, nil
	}
	if s.GOOS == "darwin" {
		out, isLoaded := s.loaded()
		st.Running = isLoaded && strings.Contains(out, "state = running")
		return st, nil
	}
	out, _ := s.systemctl("is-active", systemdUnit)
	st.Running = strings.TrimSpace(out) == "active"
	return st, nil
}
