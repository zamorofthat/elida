// Package cli holds the lifecycle commands of an installed ELIDA: the home
// folder, the background service, and the commands that inspect, update and
// remove it. The server itself stays in cmd/elida.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Home is the folder an installed ELIDA keeps its config, history and logs
// in: ~/.elida unless ELIDA_HOME says otherwise.
type Home struct{ Dir string }

// ResolveHome returns ELIDA_HOME when it is set to a non-empty value (an
// empty ELIDA_* value counts as unset, as everywhere else in ELIDA), and
// ~/.elida otherwise.
func ResolveHome() (Home, error) {
	if dir := os.Getenv("ELIDA_HOME"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return Home{}, fmt.Errorf("resolving ELIDA_HOME: %w", err)
		}
		return Home{Dir: abs}, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return Home{}, fmt.Errorf("finding your home folder: %w", err)
	}
	return Home{Dir: filepath.Join(userHome, ".elida")}, nil
}

func (h Home) ConfigPath() string      { return filepath.Join(h.Dir, "config.yaml") }
func (h Home) DataDir() string         { return filepath.Join(h.Dir, "data") }
func (h Home) DBPath() string          { return filepath.Join(h.DataDir(), "elida.db") }
func (h Home) LogDir() string          { return filepath.Join(h.Dir, "logs") }
func (h Home) LogPath() string         { return filepath.Join(h.LogDir(), "elida.log") }
func (h Home) InstallInfoPath() string { return filepath.Join(h.Dir, "install.json") }

// SettingsPath is where the server keeps settings saved from the dashboard:
// beside the config file it was started with.
func (h Home) SettingsPath() string { return filepath.Join(h.Dir, "settings.yaml") }

// StderrLogPath is where the background service's own stderr goes: what
// ELIDA prints before its log file is open, such as a config that fails to
// load.
func (h Home) StderrLogPath() string { return filepath.Join(h.LogDir(), "elida.stderr.log") }

// Install methods recorded in install.json. They decide what `elida update`
// and `elida uninstall` may touch.
const (
	MethodScript  = "script"  // scripts/install.sh put the binary in the user's bin folder
	MethodBrew    = "brew"    // Homebrew owns the binary
	MethodPackage = "package" // a .deb or .rpm owns the binary
	MethodManual  = "manual"  // unknown: the user placed the binary
)

// InstallInfo records how this ELIDA was installed.
type InstallInfo struct {
	Method  string `json:"method"`
	Version string `json:"version"`
	// Bin is the elida binary this record is about. update and uninstall
	// replace or remove that file only, never whichever binary happens to
	// be running them.
	Bin string `json:"bin,omitempty"`
}

// ReadInstallInfo reads install.json. A missing file is not an error: the
// install is then treated as manual, the most conservative method.
func ReadInstallInfo(h Home) (InstallInfo, error) {
	data, err := os.ReadFile(h.InstallInfoPath())
	if errors.Is(err, os.ErrNotExist) {
		return InstallInfo{Method: MethodManual}, nil
	}
	if err != nil {
		return InstallInfo{}, fmt.Errorf("reading %s: %w", h.InstallInfoPath(), err)
	}
	var info InstallInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return InstallInfo{}, fmt.Errorf("parsing %s: %w", h.InstallInfoPath(), err)
	}
	if info.Method == "" {
		info.Method = MethodManual
	}
	return info, nil
}

// WriteInstallInfo writes install.json.
func WriteInstallInfo(h Home, info InstallInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(h.InstallInfoPath(), append(data, '\n'), 0o600)
}
