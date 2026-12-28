//go:build unix

package toolrunner

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// The operator provisions a private directory outside the worker's mount
// namespace. SQLite may also place temporary journal files beside the DB.
func prepareDraftFile(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errUnavailable
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0700 || !owned(dir, false) {
		return errUnavailable
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		return file.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		return errUnavailable
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !owned(info, true) {
		return errUnavailable
	}
	return nil
}

func owned(info os.FileInfo, singleLink bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && (!singleLink || stat.Nlink == 1)
}
