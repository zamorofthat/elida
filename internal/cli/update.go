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
const maxBinaryBytes = 1 << 30

// LatestVersion returns the tag of the latest release, such as "v1.2.3". It
// follows the redirect GitHub serves at /releases/latest, which needs no API
// token and is not rate-limited like the API.
func LatestVersion(client *http.Client) (string, error) {
	resp, err := client.Get(releasesURL + "/latest")
	if err != nil {
		return "", fmt.Errorf("asking GitHub for the latest release: %w", err)
	}
	defer resp.Body.Close()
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
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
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
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("the download holds no elida binary")
		}
		if err != nil {
			return fmt.Errorf("cannot unpack the download: %w", err)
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
	if _, err = io.Copy(tmp, io.LimitReader(tr, maxBinaryBytes)); err != nil {
		return fmt.Errorf("cannot unpack the download: %w", err)
	}
	// Reading to the end of the gzip stream verifies its checksum, which a
	// cut-off download fails even when the binary's bytes came out whole.
	if _, err = io.Copy(io.Discard, tr); err != nil {
		return fmt.Errorf("cannot unpack the download: %w", err)
	}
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
		if err := os.Remove(o.BinPath); err == nil {
			removed = append(removed, o.BinPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return removed, kept, fmt.Errorf("removing %s: %w", o.BinPath, err)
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
		if err := os.RemoveAll(o.Home.Dir); err != nil {
			return removed, kept, fmt.Errorf("removing %s: %w", o.Home.Dir, err)
		}
		removed = append(removed, o.Home.Dir+" (config and history)")
	} else if _, statErr := os.Stat(o.Home.Dir); statErr == nil {
		kept = append(kept, o.Home.Dir+" (config and history; remove with: elida uninstall --purge)")
	}
	return removed, kept, nil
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
	return true, os.WriteFile(file, []byte(strings.Join(out, "")), st.Mode().Perm())
}

// downloadClient fetches releases. It also understands file:// so the
// installer's tests can serve a locally built release from disk.
func downloadClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.RegisterProtocol("file", http.NewFileTransport(http.Dir("/")))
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
		fmt.Fprintf(stderr, "elida update: %v\n", err)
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
		fmt.Fprintf(stderr, "elida update: %v\n", err)
		return 1
	case res.Instruction != "":
		fmt.Fprintf(stdout, "This ELIDA was not installed by the install script, so update it this way:\n  %s\n", res.Instruction)
	case !res.Updated:
		fmt.Fprintf(stdout, "ELIDA %s is already the latest version.\n", res.To)
	default:
		fmt.Fprintf(stdout, "Updated ELIDA from %s to %s.\n", res.From, res.To)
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
		fmt.Fprintf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	svc, err := newService(h)
	if err != nil {
		fmt.Fprintf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	bin, err := stableBinPath()
	if err != nil {
		fmt.Fprintf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	removed, kept, err := Uninstall(UninstallOptions{Home: h, Service: svc, BinPath: bin, Purge: *purge, ShellFiles: shellStartupFiles()})
	if len(removed) > 0 {
		fmt.Fprintln(stdout, "Removed:")
		for _, r := range removed {
			fmt.Fprintf(stdout, "  %s\n", r)
		}
	}
	if len(kept) > 0 {
		fmt.Fprintln(stdout, "Kept:")
		for _, k := range kept {
			fmt.Fprintf(stdout, "  %s\n", k)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "elida uninstall: %v\n", err)
		return 1
	}
	return 0
}
