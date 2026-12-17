package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"elida/internal/config"
)

// minFreeBytes is the least free disk space doctor accepts. A full disk
// makes ELIDA fail to save flagged sessions while still proxying, so it is
// worth warning well before zero.
const minFreeBytes = 1 << 30

// Check is one thing doctor looked at.
type Check struct {
	Name         string
	OK           bool
	Problem, Fix string // set when !OK; Fix is an exact command or the lines to delete
}

// DoctorEnv is everything doctor needs from outside the process, so tests
// can stand in for the machine.
type DoctorEnv struct {
	Home       Home
	Service    *Service
	Version    string
	Online     bool
	LookPath   func(string) (string, error)
	PortHolder func(port int) (pid int, name string, ok bool)
	FreeBytes  func(dir string) (uint64, error)
	Dial       func(hostport string) error
	Client     *http.Client
	ShellFiles []string
	Latest     func() (string, error) // used only when Online
}

// RunDoctor runs every check, in the order a person would fix them.
func RunDoctor(env DoctorEnv) []Check {
	checks := []Check{checkCommand(env)}

	cfg, cfgCheck := checkConfig(env)
	checks = append(checks, cfgCheck)
	if cfg == nil {
		// Without a config nothing below can be judged; listing it all as
		// failed would bury the one real problem.
		return checks
	}

	st := GetStatus(env.Home, env.Service, env.Version, env.Client)
	portsCheck := checkPorts(env, st)
	checks = append(checks,
		checkService(st),
		portsCheck,
		checkHealth(st, portsCheck.OK),
		checkDatabase(env),
		checkDisk(env),
		checkBackend(env, cfg),
		checkShellFiles(env),
	)
	if env.Online {
		checks = append(checks, checkVersion(env))
	}
	return checks
}

func checkCommand(env DoctorEnv) Check {
	c := Check{Name: "elida command"}
	if _, err := env.LookPath("elida"); err == nil {
		c.OK = true
		return c
	}
	dir := "$HOME/.local/bin"
	if exe, err := os.Executable(); err == nil {
		dir = filepath.Dir(exe)
	}
	c.Problem = "the elida command is not on your PATH, so a new terminal will not find it"
	c.Fix = fmt.Sprintf("add this line to your shell startup file: export PATH=\"%s:$PATH\"", dir)
	return c
}

func checkConfig(env DoctorEnv) (*config.Config, Check) {
	c := Check{Name: "config"}
	path := env.Home.ConfigPath()
	if _, err := os.Stat(path); err != nil {
		c.Problem = "there is no config at " + path
		c.Fix = "elida init"
		return nil, c
	}
	cfg, err := config.Load(path)
	if err != nil {
		c.Problem = "the config cannot be read: " + err.Error()
		c.Fix = "correct " + path + ", or move it aside and run: elida init"
		return nil, c
	}
	if res := cfg.Validate(); !res.Valid {
		first := res.Errors[0]
		c.Problem = fmt.Sprintf("the config is not valid: %s: %s", first.Field, first.Message)
		c.Fix = "correct " + path + ", or move it aside and run: elida init"
		return nil, c
	}
	c.OK = true
	return cfg, c
}

func checkService(st Status) Check {
	c := Check{Name: "background service"}
	switch {
	case !st.Service.Installed:
		c.Problem = "the background service is not installed, so ELIDA will not start at login"
		c.Fix = "elida service install"
	case !st.Service.Running && !st.Healthy:
		c.Problem = "the background service is installed but not running"
		c.Fix = "elida start"
	default:
		c.OK = true
	}
	return c
}

// checkPorts looks for another program on ELIDA's ports. It only matters
// when ELIDA is not answering: a healthy ELIDA is by definition the holder.
func checkPorts(env DoctorEnv, st Status) Check {
	c := Check{Name: "ports", OK: true}
	if st.Healthy {
		return c
	}
	for _, addr := range []string{st.ControlAddr, st.ProxyAddr} {
		_, p, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		port, _ := strconv.Atoi(p)
		pid, name, held := env.PortHolder(port)
		if !held || strings.Contains(strings.ToLower(name), "elida") {
			continue
		}
		who := "another program"
		if name != "" {
			who = fmt.Sprintf("%s (process %d)", name, pid)
		}
		c.OK = false
		c.Problem = fmt.Sprintf("port %d is in use by %s, so ELIDA cannot start on it", port, who)
		c.Fix = fmt.Sprintf("stop that program, or give ELIDA new ports: mv %s %s.old && elida init && elida restart",
			env.Home.ConfigPath(), env.Home.ConfigPath())
		return c
	}
	return c
}

func checkHealth(st Status, portsOK bool) Check {
	c := Check{Name: "health"}
	switch {
	case st.Healthy:
		c.OK = true
	case !portsOK:
		c.Problem = "ELIDA is not answering on http://" + st.ControlAddr
		c.Fix = "free the port named above first"
	default:
		c.Problem = "ELIDA is not answering on http://" + st.ControlAddr
		c.Fix = "elida restart   (if it still fails, the reason is in: elida logs)"
	}
	return c
}

func checkDatabase(env DoctorEnv) Check {
	c := Check{Name: "history database"}
	dir := env.Home.DataDir()
	probe, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		c.Problem = "ELIDA cannot write its history in " + dir
		c.Fix = "chmod u+rwx " + dir
		return c
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	c.OK = true
	return c
}

func checkDisk(env DoctorEnv) Check {
	c := Check{Name: "disk space", OK: true}
	free, err := env.FreeBytes(env.Home.Dir)
	if err != nil || free >= minFreeBytes {
		return c // an unreadable figure is not a finding
	}
	c.OK = false
	c.Problem = fmt.Sprintf("only %d MB free on the disk holding %s; when it fills up, ELIDA cannot save its history", free>>20, env.Home.Dir)
	c.Fix = "free up disk space (at least 1 GB)"
	return c
}

func checkBackend(env DoctorEnv, cfg *config.Config) Check {
	c := Check{Name: "backend", OK: true}
	var raw string
	for _, b := range cfg.Backends {
		if b.Default {
			raw = b.URL
		}
	}
	if raw == "" {
		raw = cfg.Backend
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return c
	}
	hostport := u.Host
	if u.Port() == "" {
		port := "80"
		if u.Scheme == "https" {
			port = "443"
		}
		hostport = net.JoinHostPort(u.Hostname(), port)
	}
	if err := env.Dial(hostport); err != nil {
		c.OK = false
		c.Problem = fmt.Sprintf("cannot reach the default backend %s: %v", hostport, err)
		c.Fix = "check your internet connection, or the backend's url in " + env.Home.ConfigPath()
	}
	return c
}

// checkShellFiles finds the block the old developer install script wrote,
// which points AI tools at port 8080. An installed ELIDA does not listen
// there, so those tools would fail. Doctor reports it and edits nothing.
func checkShellFiles(env DoctorEnv) Check {
	c := Check{Name: "shell startup files", OK: true}
	var fixes []string
	for _, file := range env.ShellFiles {
		data, err := os.ReadFile(file) // #nosec G304 -- the user's own shell startup files
		if err != nil {
			continue
		}
		var stale []string
		active := false // a live export, as opposed to a commented-out one
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			points8080 := strings.Contains(trimmed, "_BASE_URL=") && strings.Contains(trimmed, "localhost:8080")
			if strings.HasPrefix(trimmed, "# ELIDA proxy") || points8080 {
				stale = append(stale, "    "+trimmed)
			}
			active = active || (points8080 && !strings.HasPrefix(trimmed, "#"))
		}
		if active {
			fixes = append(fixes, fmt.Sprintf("delete these lines from %s:\n%s", file, strings.Join(stale, "\n")))
		}
	}
	if len(fixes) > 0 {
		c.OK = false
		c.Problem = "an older ELIDA setup points your AI tools at port 8080, which this install does not use"
		c.Fix = strings.Join(fixes, "\n")
	}
	return c
}

func checkVersion(env DoctorEnv) Check {
	c := Check{Name: "version", OK: true}
	latest, err := env.Latest()
	if err != nil || !newerVersion(latest, env.Version) {
		return c // not being able to ask is not a problem with this install
	}
	info, _ := ReadInstallInfo(env.Home)
	c.OK = false
	c.Problem = fmt.Sprintf("ELIDA %s is available; you have %s", strings.TrimPrefix(latest, "v"), env.Version)
	c.Fix = updateInstruction(info.Method)
	return c
}

// updateInstruction is the command that updates an install of this method.
func updateInstruction(method string) string {
	switch method {
	case MethodBrew:
		return "brew upgrade --cask elida"
	case MethodPackage:
		return "update the elida package with your package manager (apt or dnf)"
	default:
		return "elida update"
	}
}

// newerVersion reports whether latest is a later x.y.z than current. A
// version that is not x.y.z (a development build) is never out of date.
func newerVersion(latest, current string) bool {
	l, okL := parseVersion(latest)
	c, okC := parseVersion(current)
	if !okL || !okC {
		return false
	}
	for i := range l {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// printChecks prints one line per check and returns the exit code.
func printChecks(w io.Writer, checks []Check) int {
	code := 0
	for _, c := range checks {
		if c.OK {
			outf(w, "✓ %s\n", c.Name)
			continue
		}
		code = 1
		outf(w, "✗ %s: %s\n", c.Name, c.Problem)
		if c.Fix != "" {
			outf(w, "  fix: %s\n", strings.ReplaceAll(c.Fix, "\n", "\n  "))
		}
	}
	return code
}

// portHolder asks lsof who is listening on a port. Without lsof it can only
// say whether something is.
func portHolder(port int) (pid int, name string, ok bool) {
	out, err := exec.CommandContext(context.Background(), "lsof", "-nP", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN", "-Fpc").Output() // #nosec G204 -- fixed command, numeric port
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			switch {
			case strings.HasPrefix(line, "p"):
				pid, _ = strconv.Atoi(line[1:])
			case strings.HasPrefix(line, "c"):
				name = line[1:]
			}
		}
		return pid, name, pid != 0
	}
	conn, dialErr := dialTCP(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if dialErr != nil {
		return 0, "", false
	}
	_ = conn.Close()
	return 0, "", true
}

func dialTCP(hostport string, timeout time.Duration) (net.Conn, error) {
	return (&net.Dialer{Timeout: timeout}).DialContext(context.Background(), "tcp", hostport)
}

func shellStartupFiles() []string {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var files []string
	for _, name := range []string{".zshrc", ".zprofile", ".bashrc", ".bash_profile", ".bash_login", ".profile"} {
		files = append(files, filepath.Join(userHome, name))
	}
	return files
}

func runDoctor(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	online := fs.Bool("online", false, "also check GitHub for a newer release")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	h, err := ResolveHome()
	if err != nil {
		outf(stderr, "elida doctor: %v\n", err)
		return 1
	}
	svc, err := newService(h)
	if err != nil {
		outf(stderr, "elida doctor: %v\n", err)
		return 1
	}
	code := printChecks(stdout, RunDoctor(DoctorEnv{
		Home:       h,
		Service:    svc,
		Version:    version,
		Online:     *online,
		LookPath:   exec.LookPath,
		PortHolder: portHolder,
		FreeBytes:  freeBytes,
		Dial: func(hostport string) error {
			conn, err := dialTCP(hostport, 3*time.Second)
			if err != nil {
				return err
			}
			return conn.Close()
		},
		Client:     localClient,
		ShellFiles: shellStartupFiles(),
		Latest:     func() (string, error) { return LatestVersion(&http.Client{Timeout: 10 * time.Second}) },
	}))
	if code == 0 {
		outln(stdout, "\nEverything looks good.")
	}
	return code
}
