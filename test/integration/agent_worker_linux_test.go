package integration

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

const launcherArg = "-test.run=^TestSBCWorkerLauncher$"

func workerCommand(ctx context.Context, exe, _ string) *exec.Cmd {
	return exec.CommandContext(ctx, exe, launcherArg)
}

// Only the disposable launcher changes descriptor flags. The final worker
// still checks for leaks before applying its seccomp filter.
func TestSBCWorkerLauncher(t *testing.T) {
	if os.Getenv("SBC_PROBE") == "" || len(os.Args) != 2 || os.Args[1] != launcherArg {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range workerDescriptors(t) {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil && err != unix.EBADF {
			t.Fatal("isolate worker descriptor", fd, err)
		}
	}
	if err := unix.Exec(exe, []string{exe, workerArg}, os.Environ()); err != nil {
		t.Fatal("start worker probe", err)
	}
}

// Restrict the fixed Go probe on every thread. Fail if the kernel cannot
// synchronize the filter. This is fixture isolation, not a worker runtime.
func restrictWorker(t *testing.T) {
	t.Helper()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	filter := []unix.SockFilter{{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}}
	for _, nr := range []uint32{unix.SYS_OPENAT, unix.SYS_OPENAT2, unix.SYS_CONNECT} {
		filter = append(filter, unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: nr},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EACCES)})
	}
	filter = append(filter, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	result, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	if result != 0 || errno != 0 {
		t.Fatal("cannot restrict worker process", result, errno)
	}
}

// ReadDir closes its own descriptor before returning, so callers can see
// EBADF for that entry. Both processes enumerate before seccomp denies opens.
func workerDescriptors(t *testing.T) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	var fds []int
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if fd >= 3 {
			fds = append(fds, fd)
		}
	}
	return fds
}

func checkWorkerDescriptors(t *testing.T) {
	t.Helper()
	for _, fd := range workerDescriptors(t) {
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
