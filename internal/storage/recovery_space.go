//go:build linux || darwin

package storage

import "golang.org/x/sys/unix"

func (q *recoveryQueue) hasSpace() bool {
	var fs unix.Statfs_t
	if err := unix.Statfs(q.dir, &fs); err != nil {
		return false
	}
	size := fs.Bsize
	if size <= 0 {
		return false
	}
	return q.aboveReserve(fs.Bavail, uint64(size))
}
