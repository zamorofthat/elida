package cli

import (
	"context"
	"encoding/json"
	"io"

	"elida/internal/a2a"
)

func runA2A(args []string, _ string, stdout, stderr io.Writer) int {
	const usage = "Usage: elida a2a discover JSONRPC|HTTP+JSON https://agent.example/path"
	if (len(args) == 1 && args[0] == "--help") || (len(args) == 2 && args[0] == "discover" && args[1] == "--help") {
		outln(stdout, usage)
		outln(stdout, "Inspect public A2A 1.0 claims at an operator-selected endpoint. No agent is authorized.")
		return 0
	}
	if len(args) != 3 || args[0] != "discover" {
		outln(stderr, usage)
		return 2
	}
	inventory, err := a2a.Discover(context.Background(), args[1], args[2])
	if err != nil {
		outf(stderr, "elida a2a discover: %v\n", err)
		return 1
	}
	if json.NewEncoder(stdout).Encode(inventory) != nil {
		outln(stderr, "elida a2a discover: failed to write inventory")
		return 1
	}
	return 0
}
