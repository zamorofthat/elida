package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// serviceEnv resolves the home and service for a command, reporting a
// missing config in plain words.
func serviceEnv(name string, stderr io.Writer) (Home, *Service, bool) {
	h, err := ResolveHome()
	if err != nil {
		fmt.Fprintf(stderr, "elida %s: %v\n", name, err)
		return Home{}, nil, false
	}
	if _, err := os.Stat(h.ConfigPath()); err != nil {
		fmt.Fprintf(stderr, "elida %s: ELIDA is not set up yet (no %s).\n  fix: elida init\n", name, h.ConfigPath())
		return Home{}, nil, false
	}
	svc, err := newService(h)
	if err != nil {
		fmt.Fprintf(stderr, "elida %s: %v\n", name, err)
		return Home{}, nil, false
	}
	return h, svc, true
}

func printNoSystemd(w io.Writer, h Home) {
	fmt.Fprintln(w, "This system has no systemd user session, so ELIDA cannot be installed as a background service.")
	fmt.Fprintf(w, "Run it yourself instead:\n  elida -config %s\n", h.ConfigPath())
}

func reportBackup(w io.Writer, svc *Service, backup string) {
	if backup != "" {
		fmt.Fprintf(w, "A different service file was already at %s.\n  It was saved as %s and replaced.\n", svc.UnitPath(), backup)
	}
}

func runService(args []string, _ string, stdout, stderr io.Writer) int {
	if len(args) != 1 || (args[0] != "install" && args[0] != "uninstall") {
		fmt.Fprintln(stderr, "Usage: elida service install | uninstall")
		return 2
	}
	if args[0] == "uninstall" {
		h, err := ResolveHome()
		if err != nil {
			fmt.Fprintf(stderr, "elida service uninstall: %v\n", err)
			return 1
		}
		svc, err := newService(h)
		if err != nil {
			fmt.Fprintf(stderr, "elida service uninstall: %v\n", err)
			return 1
		}
		if err := svc.Uninstall(); err != nil {
			fmt.Fprintf(stderr, "elida service uninstall: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Removed the background service (%s).\n", svc.UnitPath())
		return 0
	}

	h, svc, ok := serviceEnv("service install", stderr)
	if !ok {
		return 1
	}
	backup, err := svc.Install()
	if errors.Is(err, ErrNoSystemd) {
		// Not a failure of the install as a whole: ELIDA still works when
		// started by hand, and the install script must be able to finish.
		printNoSystemd(stdout, h)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "elida service install: %v\n", err)
		return 1
	}
	reportBackup(stdout, svc, backup)
	fmt.Fprintln(stdout, "ELIDA now runs in the background and starts when you log in.")
	// Installing the service also starts it; wait so that "installed" means
	// it is answering, and the next command the user runs sees it up.
	return reportStarted(h, stdout)
}

func runStart(_ []string, _ string, stdout, stderr io.Writer) int {
	h, svc, ok := serviceEnv("start", stderr)
	if !ok {
		return 1
	}
	wasInstalled := svc.fileExists()
	err := svc.Start()
	if errors.Is(err, ErrNoSystemd) {
		printNoSystemd(stderr, h)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "elida start: %v\n  for details: elida doctor\n", err)
		return 1
	}
	if !wasInstalled {
		fmt.Fprintln(stdout, "Installed the background service.")
	}
	return reportStarted(h, stdout)
}

func runStop(_ []string, _ string, stdout, stderr io.Writer) int {
	_, svc, ok := serviceEnv("stop", stderr)
	if !ok {
		return 1
	}
	if err := svc.Stop(); err != nil {
		fmt.Fprintf(stderr, "elida stop: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "ELIDA is stopped. AI tools pointed at it will fail until you run: elida start")
	return 0
}

func runRestart(_ []string, _ string, stdout, stderr io.Writer) int {
	h, svc, ok := serviceEnv("restart", stderr)
	if !ok {
		return 1
	}
	err := svc.Restart()
	if errors.Is(err, ErrNoSystemd) {
		printNoSystemd(stderr, h)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "elida restart: %v\n  for details: elida doctor\n", err)
		return 1
	}
	return reportStarted(h, stdout)
}

// startWait is how long start and restart wait for ELIDA to answer.
var startWait = 15 * time.Second

// reportStarted waits for ELIDA to answer, so "started" means it works.
func reportStarted(h Home, stdout io.Writer) int {
	if !waitHealthy(h, startWait) {
		fmt.Fprintln(stdout, "ELIDA was started but is not answering yet.\nTo find out why, run: elida doctor")
		return 1
	}
	_, control, _ := LoadAddrs(h)
	fmt.Fprintf(stdout, "ELIDA is running. Dashboard: http://%s\n", control)
	return 0
}
