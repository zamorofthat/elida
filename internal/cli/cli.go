package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// CapabilityMarker is a string scripts/install.sh looks for inside a
// downloaded binary before installing it. A release from before these
// commands existed treats every word as a server start, so the installer
// cannot safely run it to ask; it greps for this instead. Change it only
// together with the installer.
const CapabilityMarker = "elida-cli-capability:lifecycle-v1"

// command is one lifecycle subcommand.
type command struct {
	name, summary string
	run           func(args []string, version string, stdout, stderr io.Writer) int
}

// commands lists every subcommand, in the order help prints them.
func commands() []command {
	return []command{
		{"init", "Create the ELIDA home folder and its config", runInit},
		{"setup", "Enable named client keys for Claude Code and Codex and restart ELIDA", runSetup},
		{"run", "Launch claude or codex through local ELIDA", runClient},
		{"a2a", "Inspect a public Agent Card without sending tasks (experimental)", runA2A},
		{"eval", "Verify an agent task and record its outcome (--help for usage)", runEval},
		{"start", "Start ELIDA in the background (and at every login)", runStart},
		{"stop", "Stop the background ELIDA", runStop},
		{"restart", "Restart the background ELIDA", runRestart},
		{"status", "Show whether ELIDA is running and where to reach it", runStatus},
		{"doctor", "Check the install and say how to fix what is wrong (--online: also check for updates)", runDoctor},
		{"dashboard", "Open the dashboard in your browser", runDashboard},
		{"logs", "Print the background service's log (-f to follow)", runLogs},
		{"update", "Update ELIDA to the latest release", runUpdate},
		{"uninstall", "Remove ELIDA (--purge: also delete config and history)", runUninstall},
		{"service", "service install | uninstall: add or remove the background service", runService},
	}
}

// Main handles the lifecycle subcommands of an installed ELIDA.
//
// handled is false when there are no arguments, when the first argument is a
// flag, or when it is "export-sessions": the caller then runs the server path
// exactly as before these commands existed. Any other word is handled here;
// an unknown one prints the command list and exits 2, so a typo never starts
// a server by accident.
func Main(args []string, version string, stdout, stderr io.Writer) (handled bool, exit int) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") || args[0] == "export-sessions" {
		return false, 0
	}
	switch args[0] {
	case "help":
		printHelp(stdout)
		return true, 0
	case "version":
		outf(stdout, "elida %s\n", version)
		return true, 0
	case "__capabilities":
		outln(stdout, CapabilityMarker)
		return true, 0
	}
	for _, c := range commands() {
		if c.name == args[0] {
			return true, c.run(args[1:], version, stdout, stderr)
		}
	}
	outf(stderr, "elida: unknown command %q\n\n", args[0])
	printHelp(stderr)
	return true, 2
}

// outf and outln write user-facing output. A failed write to the terminal
// has nowhere better to be reported, so the error is dropped on purpose.
func outf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
func outln(w io.Writer, a ...any)               { _, _ = fmt.Fprintln(w, a...) }

// httpGet is client.Get with a context, for requests with no caller context
// to inherit: these are one-shot commands bounded by the client's timeout.
func httpGet(client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func printHelp(w io.Writer) {
	outln(w, "Usage: elida <command>")
	outln(w)
	outln(w, "Commands:")
	for _, c := range commands() {
		outf(w, "  %-18s %s\n", c.name, c.summary)
	}
	outf(w, "  %-18s %s\n", "version", "Print the version")
	outf(w, "  %-18s %s\n", "help", "Show this list")
	outln(w)
	outln(w, "Run the server directly:  elida -config <file>")
}
