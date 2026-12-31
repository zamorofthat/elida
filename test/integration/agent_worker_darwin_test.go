package integration

import (
	"context"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

func workerCommand(ctx context.Context, exe, dir string) *exec.Cmd {
	const profile = `(version 1)
	(allow default)
	(deny file-read* file-write* (subpath (param "PRIVATE")))
	(deny network-outbound)`
	return exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-D", "PRIVATE="+dir, "-p", profile, exe, workerArg)
}

// sandbox-exec installs the profile before the test process starts.
func restrictWorker(*testing.T) {}

func checkWorkerDescriptors(t *testing.T) {
	t.Helper()
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	for fd := 3; uint64(fd) < limit.Cur; fd++ {
		var st unix.Stat_t
		err := unix.Fstat(fd, &st)
		if err == unix.EBADF {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG, unix.S_IFSOCK, unix.S_IFIFO, unix.S_IFDIR:
			t.Fatal("unexpected open worker descriptor", fd)
		}
	}
}
