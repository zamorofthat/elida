package integration

import (
	"context"
	"os/exec"
	"testing"
)

func workerCommand(ctx context.Context, exe, dir string) *exec.Cmd {
	const profile = `(version 1)
	(allow default)
	(deny file-read* file-write* (subpath (param "PRIVATE")))
	(deny network-outbound)`
	return exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-D", "PRIVATE="+dir, "-p", profile, exe, "-test.run=^TestSBCWorkerProbe$")
}

// sandbox-exec installs the profile before the test process starts.
func restrictWorker(*testing.T) {}
