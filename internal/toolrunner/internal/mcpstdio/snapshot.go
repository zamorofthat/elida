//go:build darwin || linux

package mcpstdio

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Hash the exact private copies the child will use. Replacing either source
// pathname after validation cannot redirect this generation.
func snapshot(path, dest, pin string, executable bool) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	src, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- absolute runner-owned path, verified before use
	if err != nil {
		return false
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode()&(0222|os.ModeSetuid|os.ModeSetgid) != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || (stat.Uid != 0 && int(stat.Uid) != os.Geteuid()) {
		return false
	}
	mode, limit := os.FileMode(0400), int64(1<<20)
	if executable {
		if info.Mode().Perm()&0100 == 0 {
			return false
		}
		mode, limit = 0500, 128<<20
	}
	if info.Size() <= 0 || info.Size() > limit {
		return false
	}
	dst, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) // #nosec G304 -- private temporary directory and fixed name
	if err != nil {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, limit+1))
	return dst.Close() == nil && err == nil && n == info.Size() && hex.EncodeToString(h.Sum(nil)) == pin
}
