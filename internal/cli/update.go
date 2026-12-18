package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// releasesURL is where ELIDA's releases live. Tests point it at a local
// server.
var releasesURL = "https://github.com/zamorofthat/elida/releases"

// installScriptURL is the installer a manual install is told to re-run.
const installScriptURL = "https://raw.githubusercontent.com/zamorofthat/elida/main/scripts/install.sh"

// pathMarker ends the one line the install script adds to a shell startup
// file, so uninstall can remove exactly that line and nothing else.
const pathMarker = "# added by the ELIDA installer"

// maxBinaryBytes bounds what update will unpack, so a malformed archive
// cannot fill the disk.
var maxBinaryBytes int64 = 1 << 30

// LatestVersion returns the tag of the latest release, such as "v1.2.3". It
// follows the redirect GitHub serves at /releases/latest, which needs no API
// token and is not rate-limited like the API.
func LatestVersion(client *http.Client) (string, error) {
	resp, err := httpGet(client, releasesURL+"/latest")
	if err != nil {
		return "", fmt.Errorf("asking GitHub for the latest release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("asking GitHub for the latest release: %s", resp.Status)
	}
	tag := path.Base(resp.Request.URL.Path)
	if tag == "" || tag == "latest" || tag == "releases" {
		return "", errors.New("there is no published release yet")
	}
	return tag, nil
}

// UpdateOptions describes one update.
type UpdateOptions struct {
	Home         Home
	Service      *Service
	BinPath      string
	Current      string // the running version
	GOOS, GOARCH string
	BaseURL      string // "" means the release's download folder on GitHub
	Version      string // "" means the latest release
	Client       *http.Client
}

// UpdateResult says what Update did.
type UpdateResult struct {
	From, To    string
	Updated     bool
	Instruction string // set when this install is updated some other way
}

// Update replaces the binary with a release's, for an install the script
// made. Homebrew and package installs own their binary, so for those it
// changes nothing and returns the command to run instead.
//
// The new binary is downloaded beside the old one, checked against the
// release's checksums.txt, and moved into place by rename. A running ELIDA
// keeps its old file until it restarts, and any failure leaves the old
// binary exactly as it was.
func Update(o UpdateOptions) (UpdateResult, error) {
	res := UpdateResult{From: o.Current}
	info, err := ReadInstallInfo(o.Home)
	if err != nil {
		return res, err
	}
	switch info.Method {
	case MethodScript:
		// Only the binary the installer placed is ever replaced: not a
		// checkout's build or Homebrew's copy that happens to be running.
		if !samePath(info.Bin, o.BinPath) {
			if info.Bin == "" {
				res.Instruction = "run the installer again: curl -fsSL " + installScriptURL + " | sh"
			} else {
				res.Instruction = info.Bin + " update    (the installed ELIDA; this is another copy, at " + o.BinPath + ")"
			}
			return res, nil
		}
	case MethodManual:
		res.Instruction = "run the installer again: curl -fsSL " + installScriptURL + " | sh"
		return res, nil
	default:
		res.Instruction = updateInstruction(info.Method)
		return res, nil
	}

	tag := o.Version
	if tag == "" {
		if tag, err = LatestVersion(o.Client); err != nil {
			return res, err
		}
	}
	version := strings.TrimPrefix(tag, "v")
	res.To = version
	if version == strings.TrimPrefix(o.Current, "v") {
		return res, nil
	}
	base := o.BaseURL
	if base == "" {
		base = releasesURL + "/download/v" + version
	}
	archive := fmt.Sprintf("elida_%s_%s_%s.tar.gz", version, o.GOOS, o.GOARCH)

	sums, err := fetch(o.Client, base+"/checksums.txt")
	if err != nil {
		return res, err
	}
	want, ok := checksumFor(sums, archive)
	if !ok {
		return res, fmt.Errorf("checksums.txt has no entry for %s; this release may not support your system", archive)
	}
	data, err := fetch(o.Client, base+"/"+archive)
	if err != nil {
		return res, err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != want {
		return res, fmt.Errorf("the download of %s does not match its checksum; nothing was changed", archive)
	}
	if err := installBinary(data, o.BinPath); err != nil {
		return res, err
	}
	res.Updated = true

	info.Version = version
	if err := WriteInstallInfo(o.Home, info); err != nil {
		return res, err
	}
	if o.Service != nil {
		if st, _ := o.Service.State(); st.Running {
			if err := o.Service.Restart(); err != nil {
				return res, fmt.Errorf("the new version is installed, but restarting failed: %w", err)
			}
		}
	}
	return res, nil
}

func fetch(client *http.Client, url string) ([]byte, error) {
	resp, err := httpGet(client, url)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBinaryBytes))
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	return data, nil
}

// checksumFor finds a file's sha256 in a checksums.txt ("<hash>  <name>").
func checksumFor(sums []byte, name string) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0]), true
		}
	}
	return "", false
}

// installBinary unpacks the "elida" member of a release archive into a temp
// file beside target and renames it over target.
func installBinary(archive []byte, target string) (err error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("cannot unpack the download: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			return errors.New("the download holds no elida binary")
		}
		if nextErr != nil {
			return fmt.Errorf("cannot unpack the download: %w", nextErr)
		}
		if hdr.Typeflag == tar.TypeReg && path.Base(hdr.Name) == "elida" && path.Dir(hdr.Name) == "." {
			break
		}
	}

	tmp, err := os.CreateTemp(filepath.Dir(target), ".elida-update-*")
	if err != nil {
		return fmt.Errorf("cannot write beside %s: %w", target, err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	// One byte past the cap is enough to tell an oversized binary from one
	// that fits; it is refused rather than installed cut short.
	n, err := io.CopyN(tmp, tr, maxBinaryBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("cannot unpack the download: %w", err)
	}
	if n > maxBinaryBytes {
		return fmt.Errorf("the elida binary in the download is larger than %d bytes", maxBinaryBytes)
	}
	// Reading to the end of the gzip stream verifies its checksum, which a
	// cut-off download fails even when the binary's bytes came out whole.
	for {
		if _, err = tr.Next(); err != nil {
			break
		}
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("cannot unpack the download: %w", err)
	}
	if err = tmp.Chmod(0o755); err != nil { // #nosec G302 -- an executable
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), target); err != nil {
		return fmt.Errorf("cannot replace %s: %w", target, err)
	}
	return nil
}

// UninstallOptions describes one uninstall.
type UninstallOptions struct {
	Home       Home
	Service    *Service
	BinPath    string
	Purge      bool
	ShellFiles []string
	UserHome   string // the user's home folder, which --purge must never remove
}

// Uninstall removes the background service, and for a script install the
// binary and the PATH line the installer added. The home folder (config and
// history) is kept unless Purge is set. It returns what it removed and what
// it left, so the command can tell the user both.
func Uninstall(o UninstallOptions) (removed, kept []string, err error) {
	info, err := ReadInstallInfo(o.Home)
	if err != nil {
		return nil, nil, err
	}
	if o.Purge {
		// Before anything is removed, so a refusal leaves the install whole.
		for _, bin := range []string{o.BinPath, info.Bin} {
			if err := purgeRefusal(o.Home.Dir, o.UserHome, bin); err != nil {
				return nil, nil, err
			}
		}
		if err := checkPurgeHome(o.Home); err != nil {
			return nil, nil, err
		}
	}
	if o.Service != nil {
		existed := o.Service.fileExists()
		if err := o.Service.Uninstall(); err != nil {
			return removed, kept, err
		}
		if existed {
			removed = append(removed, o.Service.UnitPath()+" (background service)")
		}
	}

	switch info.Method {
	case MethodScript:
		// Remove the binary the installer placed, and only that one.
		if info.Bin != "" {
			if err := os.Remove(info.Bin); err == nil {
				removed = append(removed, info.Bin)
			} else if !errors.Is(err, os.ErrNotExist) {
				return removed, kept, fmt.Errorf("removing %s: %w", info.Bin, err)
			}
		}
		if !samePath(info.Bin, o.BinPath) {
			kept = append(kept, o.BinPath+" (not the copy the installer placed; delete it yourself if you want it gone)")
		}
		for _, file := range o.ShellFiles {
			changed, err := removeMarkedLines(file)
			if err != nil {
				return removed, kept, err
			}
			if changed {
				removed = append(removed, "the PATH line in "+file)
			}
		}
	case MethodBrew:
		kept = append(kept, o.BinPath+" (Homebrew owns it; remove with: brew uninstall --cask elida)")
	case MethodPackage:
		kept = append(kept, o.BinPath+" (remove the elida package with your package manager)")
	default:
		kept = append(kept, o.BinPath+" (you placed this binary; delete it yourself if you want it gone)")
	}

	if o.Purge {
		left, err := purgeHome(o.Home)
		if err != nil {
			return removed, kept, err
		}
		if left {
			removed = append(removed, "ELIDA's config and history in "+o.Home.Dir)
			kept = append(kept, o.Home.Dir+" (it holds files ELIDA did not create)")
		} else {
			removed = append(removed, o.Home.Dir+" (config and history)")
		}
		return removed, kept, nil
	}
	if info.Method == MethodScript {
		// The record of this install goes with the binary, so a later
		// install by another route is not mistaken for this one.
		if err := os.Remove(o.Home.InstallInfoPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, kept, fmt.Errorf("removing %s: %w", o.Home.InstallInfoPath(), err)
		}
	}
	if _, statErr := os.Stat(o.Home.Dir); statErr == nil {
		kept = append(kept, o.Home.Dir+" (config and history; remove with: elida uninstall --purge)")
	}
	return removed, kept, nil
}

// Check the home before stopping the service or removing the installed binary.
// The generated config survives a previous uninstall that removed install.json.
func checkPurgeHome(h Home) error {
	for _, dir := range []string{h.Dir, h.DataDir(), h.LogDir()} {
		st, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("refusing to purge ELIDA_HOME: %s is not a real directory", dir)
		}
	}
	if _, err := os.Lstat(h.Dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if st, err := os.Lstat(h.ConfigPath()); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("refusing to purge ELIDA_HOME: expected a regular file at %s", h.ConfigPath())
	}
	file, err := os.Open(h.ConfigPath()) // #nosec G304 G703 -- the selected ELIDA home
	if err != nil {
		return fmt.Errorf("cannot verify ELIDA_HOME: %w", err)
	}
	defer func() { _ = file.Close() }()
	const marker = "# ELIDA configuration for this computer."
	header := make([]byte, len(marker))
	if _, err := io.ReadFull(file, header); err != nil || string(header) != marker {
		return fmt.Errorf("refusing to purge ELIDA_HOME: %s lacks the elida init header", h.ConfigPath())
	}
	return nil
}

// Never recursively delete a shared data or logs directory.
func purgeHome(h Home) (left bool, err error) {
	db := h.DBPath()
	for _, file := range []string{db, db + "-wal", db + "-shm", db + "-journal", h.LogPath(), h.LogPath() + ".1", h.StderrLogPath(), h.InstallInfoPath(), h.SettingsPath(), h.ConfigPath()} {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("removing %s: %w", file, err)
		}
	}
	for _, dir := range []string{h.DataDir(), h.LogDir(), h.Dir} {
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
				left = true
				continue
			}
			return left, fmt.Errorf("removing %s: %w", dir, err)
		}
	}
	return left, nil
}

// samePath reports whether two paths name the same file. An empty path
// names nothing.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// within reports whether path is dir or lies inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeMarkedLines deletes the installer's line from a shell startup file.
func removeMarkedLines(file string) (bool, error) {
	data, err := os.ReadFile(file) // #nosec G304 -- the user's own shell startup files
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lines := strings.SplitAfter(string(data), "\n")
	out := lines[:0]
	changed := false
	for _, line := range lines {
		if strings.Contains(line, pathMarker) {
			changed = true
			continue
		}
		out = append(out, line)
	}
	if !changed {
		return false, nil
	}
	st, err := os.Stat(file)
	if err != nil {
		return false, err
	}
	return true, os.WriteFile(file, []byte(strings.Join(out, "")), st.Mode().Perm()) // #nosec G703 -- the user's own shell startup files
}

// downloadClient fetches releases. It also understands file:// so the
// installer's tests can serve a locally built release from disk.
func downloadClient() *http.Client {
	t := &http.Transport{Proxy: http.ProxyFromEnvironment}
	t.RegisterProtocol("file", http.NewFileTransport(http.Dir("/"))) // #nosec G111 -- a client the user runs against their own disk, not a server
	return &http.Client{Transport: t, Timeout: 5 * time.Minute}
}

func runUpdate(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	h, svc, ok := serviceEnv("update", stderr)
	if !ok {
		return 1
	}
	bin, err := stableBinPath()
	if err != nil {
		outf(stderr, "elida update: %v\n", err)
		return 1
	}
	res, err := Update(UpdateOptions{
		Home: h, Service: svc, BinPath: bin, Current: version,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		BaseURL: os.Getenv("ELIDA_INSTALL_BASE_URL"), Version: os.Getenv("ELIDA_INSTALL_VERSION"),
		Client: downloadClient(),
	})
	switch {
	case err != nil:
		outf(stderr, "elida update: %v\n", err)
		return 1
	case res.Instruction != "":
		outf(stdout, "This ELIDA was not installed by the install script, so update it this way:\n  %s\n", res.Instruction)
	case !res.Updated:
		outf(stdout, "ELIDA %s is already the latest version.\n", res.To)
	default:
		outf(stdout, "Updated ELIDA from %s to %s.\n", res.From, res.To)
	}
	return 0
}

func runUninstall(args []string, _ string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	purge := fs.Bool("purge", false, "also delete the home folder (config and history)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	h, err := ResolveHome()
	if err != nil {
		outf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	svc, err := newService(h)
	if err != nil {
		outf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	bin, err := stableBinPath()
	if err != nil {
		outf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		outf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	removed, kept, err := Uninstall(UninstallOptions{Home: h, Service: svc, BinPath: bin, Purge: *purge, ShellFiles: shellStartupFiles(), UserHome: userHome})
	if len(removed) > 0 {
		outln(stdout, "Removed:")
		for _, r := range removed {
			outf(stdout, "  %s\n", r)
		}
	}
	if len(kept) > 0 {
		outln(stdout, "Kept:")
		for _, k := range kept {
			outf(stdout, "  %s\n", k)
		}
	}
	if err != nil {
		outf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	return 0
}

// purgeRefusal says why `uninstall --purge` must not empty dir, or nil.
//
// ELIDA_HOME is easily set to the folder .elida should go in rather than to
// the ELIDA folder itself. A home that is the root folder, the user's home
// folder or any folder above it, or a folder holding the elida binary, is
// never ELIDA's alone.
func purgeRefusal(dir, userHome, bin string) error {
	refuse := func(why string) error {
		return fmt.Errorf("refusing to purge %q: ELIDA_HOME %s, so it holds more than ELIDA.\n"+
			"  Delete ELIDA's files there yourself: config.yaml, install.json, and ELIDA's database and log files", dir, why)
	}
	if !filepath.IsAbs(dir) {
		return refuse("is not a full path")
	}
	dir = filepath.Clean(dir)
	switch {
	case dir == filepath.Dir(dir):
		return refuse("is the root folder")
	case userHome != "" && within(filepath.Clean(userHome), dir):
		return refuse("is your home folder or a folder above it")
	case bin != "" && within(filepath.Clean(bin), dir):
		return refuse("holds the elida command")
	}
	return nil
}
