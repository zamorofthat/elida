package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"time"

	"elida/internal/a2a"
	"elida/internal/storage"
)

func runA2A(args []string, _ string, stdout, stderr io.Writer) int {
	const usage = "Usage: elida a2a discover JSONRPC|HTTP+JSON https://agent.example/path\n       elida a2a check POLICY.json\n       elida a2a audit HISTORY.db JOB_ID"
	if (len(args) == 1 && args[0] == "--help") || (len(args) == 2 && (args[0] == "discover" || args[0] == "check" || args[0] == "audit") && args[1] == "--help") {
		outln(stdout, usage)
		outln(stdout, "Inspect A2A 1.0 claims, check a trusted policy or export one local run as redacted JSON. No task is sent.")
		return 0
	}
	var result any
	var err error
	switch {
	case len(args) == 3 && args[0] == "audit":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result, err = storage.ReadA2AAuditFile(ctx, args[1], args[2])
	case len(args) == 3 && args[0] == "discover":
		result, err = a2a.Discover(context.Background(), args[1], args[2])
	case len(args) == 2 && args[0] == "check":
		f, openErr := os.Open(args[1])
		if openErr != nil {
			outln(stderr, "elida a2a check: cannot open policy")
			return 1
		}
		defer func() { _ = f.Close() }()
		result, err = a2a.Check(context.Background(), f)
	default:
		outln(stderr, usage)
		return 2
	}
	if err != nil {
		outf(stderr, "elida a2a %s: %v\n", args[0], err)
		return 1
	}
	if json.NewEncoder(stdout).Encode(result) != nil {
		outln(stderr, "elida a2a: failed to write result")
		return 1
	}
	return 0
}
