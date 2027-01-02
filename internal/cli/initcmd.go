package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"elida/internal/config"
)

// Default ports for an installed ELIDA. They are loopback-only and away from
// 8080/9090, which a developer machine very often has in use already. Only
// Init reads them: every other command takes addresses from the config.
const (
	defaultProxyPort   = 8421
	defaultControlPort = 9421
	portSearchSpan     = 50
)

// InitOptions controls Init. The zero value is what `elida init` uses.
type InitOptions struct {
	ProxyPort, ControlPort int                 // 0 means the default
	PortFree               func(port int) bool // nil means try to listen on 127.0.0.1
	Method, Version        string              // recorded in install.json; empty Method means detect
	BinPath                string              // the elida binary, recorded in install.json
}

// InitResult reports what Init found or made.
type InitResult struct {
	Created                bool // false when config.yaml already existed
	ProxyAddr, ControlAddr string
}

// Init creates the home folder and, only if there is none, its config.yaml.
// It never overwrites an existing config, so it is safe to run again.
func Init(h Home, opts InitOptions) (InitResult, error) {
	for _, dir := range []string{h.Dir, h.DataDir(), h.LogDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return InitResult{}, fmt.Errorf("creating %s: %w", dir, err)
		}
	}

	created := false
	if _, err := os.Stat(h.ConfigPath()); errors.Is(err, os.ErrNotExist) {
		proxyPort, controlPort, portErr := choosePorts(opts)
		if portErr != nil {
			return InitResult{}, portErr
		}
		if writeErr := os.WriteFile(h.ConfigPath(), []byte(renderConfig(h, proxyPort, controlPort)), 0o600); writeErr != nil {
			return InitResult{}, fmt.Errorf("writing %s: %w", h.ConfigPath(), writeErr)
		}
		created = true
	} else if err != nil {
		return InitResult{}, fmt.Errorf("checking %s: %w", h.ConfigPath(), err)
	}

	_, infoErr := os.Stat(h.InstallInfoPath())
	if created || opts.Method != "" || errors.Is(infoErr, os.ErrNotExist) {
		info := InstallInfo{Method: opts.Method, Version: opts.Version, Bin: opts.BinPath}
		if info.Method == "" {
			info.Method = detectMethod()
		}
		if err := WriteInstallInfo(h, info); err != nil {
			return InitResult{}, fmt.Errorf("writing %s: %w", h.InstallInfoPath(), err)
		}
	}

	proxy, control, err := LoadAddrs(h)
	if err != nil {
		return InitResult{}, err
	}
	return InitResult{Created: created, ProxyAddr: proxy, ControlAddr: control}, nil
}

// LoadAddrs reads the proxy and control addresses from the home's config.
func LoadAddrs(h Home) (proxy, control string, err error) {
	if _, statErr := os.Stat(h.ConfigPath()); statErr != nil {
		return "", "", fmt.Errorf("no config at %s (run: elida init)", h.ConfigPath())
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		return "", "", fmt.Errorf("loading %s: %w", h.ConfigPath(), err)
	}
	return loopbackAddr(cfg.Listen), loopbackAddr(cfg.Control.Listen), nil
}

// loopbackAddr turns a listen address into one a local client can dial:
// ":8080" and "0.0.0.0:8080" both become "127.0.0.1:8080".
func loopbackAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func choosePorts(opts InitOptions) (proxyPort, controlPort int, err error) {
	free := opts.PortFree
	if free == nil {
		free = portFree
	}
	start := func(v, def int) int {
		if v == 0 {
			return def
		}
		return v
	}
	proxyPort, err = nextFreePort(start(opts.ProxyPort, defaultProxyPort), free)
	if err != nil {
		return 0, 0, err
	}
	controlPort, err = nextFreePort(start(opts.ControlPort, defaultControlPort), func(p int) bool {
		return p != proxyPort && free(p)
	})
	if err != nil {
		return 0, 0, err
	}
	return proxyPort, controlPort, nil
}

func nextFreePort(from int, free func(int) bool) (int, error) {
	for p := from; p < from+portSearchSpan && p <= 65535; p++ {
		if free(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port between %d and %d", from, from+portSearchSpan-1)
}

func portFree(port int) bool {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// detectMethod guesses how the running binary was installed from where it
// lives. The install script and the Homebrew cask both say so explicitly;
// this covers `elida init` run by hand.
func detectMethod() string {
	exe, err := os.Executable()
	if err != nil {
		return MethodManual
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	switch {
	case strings.Contains(exe, "/Cellar/"), strings.Contains(exe, "/Caskroom/"):
		return MethodBrew
	case filepath.Dir(exe) == "/usr/bin":
		return MethodPackage
	default:
		return MethodManual
	}
}

// renderConfig is the config an installed ELIDA starts with. It states only
// what differs from the built-in defaults, plus the backends, so a newer
// binary's defaults still apply to an older home.
func renderConfig(h Home, proxyPort, controlPort int) string {
	return fmt.Sprintf(`# ELIDA configuration for this computer.
# "elida init" keeps existing files. "elida setup" configures named keys.
# After editing, run "elida restart". If something stops working, run
# "elida doctor". Every setting is documented at
# https://github.com/zamorofthat/elida/blob/main/configs/elida.yaml

# Where your AI tools connect. Loopback only: nothing off this computer can
# reach it.
listen: "127.0.0.1:%d"

# The dashboard and control API ("elida dashboard" opens it).
control:
  enabled: true
  listen: "127.0.0.1:%d"

# Where requests are sent, chosen by the model name in each request.
backends:
  anthropic:
    url: "https://api.anthropic.com"
    type: anthropic
    models: ["claude-*"]
    default: true
  openai:
    url: "https://api.openai.com"
    type: openai
    models: ["gpt-*", "o1*", "o3*", "o4*"]
  mistral:
    url: "https://api.mistral.ai"
    type: mistral
    models: ["mistral-*", "codestral-*"]

# Session history, shown in the dashboard.
storage:
  enabled: true
  path: %s

# Watch only: risky requests are flagged and recorded, never blocked.
# The coding-agent preset is tuned for tools like Claude Code and Codex.
policy:
  enabled: true
  mode: audit
  preset: coding-agent
`, proxyPort, controlPort, strconv.Quote(h.DBPath()))
}

func runInit(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	method := fs.String("method", "", "how ELIDA was installed: script, brew, package or manual (default: detect)")
	label := fs.String("version-label", "", "version to record (default: this binary's version)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch *method {
	case "", MethodScript, MethodBrew, MethodPackage, MethodManual:
	default:
		outf(stderr, "elida init: unknown --method %q (use script, brew, package or manual)\n", *method)
		return 2
	}
	if *label == "" {
		*label = version
	}

	h, err := ResolveHome()
	if err != nil {
		outf(stderr, "elida init: %v\n", err)
		return 1
	}
	bin, _ := stableBinPath() // an unknown path is recorded as none
	res, err := Init(h, InitOptions{Method: *method, Version: *label, BinPath: bin})
	if err != nil {
		outf(stderr, "elida init: %v\n", err)
		return 1
	}
	if res.Created {
		outf(stdout, "Created %s\n", h.ConfigPath())
	} else {
		outf(stdout, "Kept your existing %s\n", h.ConfigPath())
	}
	outf(stdout, "  AI tools connect to  http://%s\n", res.ProxyAddr)
	outf(stdout, "  Dashboard            http://%s\n", res.ControlAddr)
	outf(stdout, "Next: elida start\n")
	outln(stdout, "For named Claude Code and Codex keys, run elida setup.")
	return 0
}
