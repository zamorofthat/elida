//go:build unix

package runnerapi

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func checkDirectory(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("require absolute runner socket path")
	}
	info, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || int(stat.Uid) != os.Geteuid() {
		return errors.New("runner socket directory must be owned by ELIDA and mode 0700")
	}
	return nil
}
