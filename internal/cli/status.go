package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// newService builds the service for a command. Tests replace it.
var newService = NewService

// openURL opens a URL in the user's browser. Tests replace it.
var openURL = func(url string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	return exec.CommandContext(context.Background(), opener, url).Run() // #nosec G204 -- fixed opener, URL built from the local config
}

// localClient talks to ELIDA's own control listener on loopback.
var localClient = &http.Client{Timeout: 2 * time.Second}

// Status is what `elida status` reports.
type Status struct {
	Version                string
	Service                ServiceState
	ProxyAddr, ControlAddr string
	Healthy                bool
	ActiveSessions         int
	SessionsKnown          bool // false when the control API needs a key
}

// GetStatus asks the control listener, and only the control listener, how
// ELIDA is doing. The proxy listener is never probed: it forwards every
// path, /health included, to the backend. svc may be nil.
func GetStatus(h Home, svc *Service, version string, client *http.Client) Status {
	st := Status{Version: version}
	if svc != nil {
		st.Service, _ = svc.State()
	}
	proxy, control, err := LoadAddrs(h)
	if err != nil {
		return st
	}
	st.ProxyAddr, st.ControlAddr = proxy, control

	// Health is served without a key even when the control API has one.
	resp, err := httpGet(client, "http://"+control+"/control/health")
	if err != nil {
		return st
	}
	_ = resp.Body.Close()
	st.Healthy = resp.StatusCode == http.StatusOK
	if !st.Healthy {
		return st
	}

	resp, err = httpGet(client, "http://"+control+"/control/stats")
	if err != nil {
		return st
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return st
	}
	var stats struct {
		Active int `json:"active"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&stats) == nil {
		st.ActiveSessions, st.SessionsKnown = stats.Active, true
	}
	return st
}

// waitHealthy polls until ELIDA answers or the timeout passes.
func waitHealthy(h Home, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if GetStatus(h, nil, "", localClient).Healthy {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func runStatus(_ []string, version string, stdout, stderr io.Writer) int {
	h, svc, ok := serviceEnv("status", stderr)
	if !ok {
		return 1
	}
	st := GetStatus(h, svc, version, localClient)

	state := "running"
	switch {
	case !st.Healthy && st.Service.Running:
		state = "started, but not answering"
	case !st.Healthy:
		state = "not running"
	}
	outf(stdout, "ELIDA %s is %s\n", st.Version, state)
	outf(stdout, "  AI tools connect to  http://%s\n", st.ProxyAddr)
	outf(stdout, "  Dashboard            http://%s\n", st.ControlAddr)
	switch {
	case st.Service.Installed:
		outln(stdout, "  Background service   installed (starts at login)")
	default:
		outln(stdout, "  Background service   not installed")
	}
	if st.Healthy {
		if st.SessionsKnown {
			outf(stdout, "  Sessions             %d active\n", st.ActiveSessions)
		} else {
			outln(stdout, "  Sessions             not shown: the control API key is needed to read them")
		}
		return 0
	}
	outln(stdout, "\nTo find out why, run: elida doctor")
	return 1
}

func runDashboard(_ []string, _ string, stdout, stderr io.Writer) int {
	h, err := ResolveHome()
	if err != nil {
		outf(stderr, "elida dashboard: %v\n", err)
		return 1
	}
	_, control, err := LoadAddrs(h)
	if err != nil {
		outf(stderr, "elida dashboard: %v\n", err)
		return 1
	}
	url := "http://" + control + "/"
	if err := openURL(url); err != nil {
		outf(stdout, "Open this address in your browser:\n  %s\n", url)
		return 0
	}
	outf(stdout, "Opened %s\n", url)
	return 0
}

func runLogs(args []string, _ string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	follow := fs.Bool("f", false, "keep printing new log lines until interrupted")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	h, err := ResolveHome()
	if err != nil {
		outf(stderr, "elida logs: %v\n", err)
		return 1
	}
	path := h.LogPath()
	startup := startupErrors(h)
	if _, statErr := os.Stat(path); statErr != nil {
		if len(startup) > 0 {
			// ELIDA never got as far as opening its log: show why.
			outf(stdout, "ELIDA stopped while starting. It said (%s):\n%s", h.StderrLogPath(), startup)
			return 0
		}
		outf(stderr, "elida logs: no log at %s yet.\n  The background service writes it; start it with: elida start\n", path)
		return 1
	}
	if prev, readErr := os.ReadFile(path + ".1"); readErr == nil { // #nosec G304 -- the log file inside ELIDA's own home folder
		_, _ = stdout.Write(prev)
	}
	offset, err := copyFrom(stdout, path, 0)
	if err != nil {
		outf(stderr, "elida logs: %v\n", err)
		return 1
	}
	if len(startup) > 0 && !*follow {
		outf(stdout, "\nPrinted outside the log, at startup or in a crash (%s):\n%s", h.StderrLogPath(), startup)
	}
	for *follow {
		time.Sleep(500 * time.Millisecond)
		st, statErr := os.Stat(path)
		if statErr != nil {
			continue // between a rotation's rename and the new file
		}
		if st.Size() < offset {
			offset = 0 // the log was rotated: start the new file from the top
		}
		if offset, err = copyFrom(stdout, path, offset); err != nil && !errors.Is(err, os.ErrNotExist) {
			outf(stderr, "elida logs: %v\n", err)
			return 1
		}
	}
	return 0
}

// startupErrors returns the end of the background service's stderr file:
// what ELIDA printed before its log was open, such as a config that fails to
// load, or a crash. Nothing else shows the user that text.
func startupErrors(h Home) []byte {
	const keep = 16 << 10
	data, err := os.ReadFile(h.StderrLogPath())
	if err != nil {
		return nil
	}
	if len(data) > keep {
		data = data[len(data)-keep:]
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	return data
}

// copyFrom writes path's contents from offset on and returns the new offset.
func copyFrom(w io.Writer, path string, offset int64) (int64, error) {
	f, err := os.Open(path) // #nosec G304 -- the log file in ELIDA's own home folder
	if err != nil {
		return offset, err
	}
	defer func() { _ = f.Close() }()
	if _, seekErr := f.Seek(offset, io.SeekStart); seekErr != nil {
		return offset, seekErr
	}
	n, err := io.Copy(w, f)
	return offset + n, err
}
