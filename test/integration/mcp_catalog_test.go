//go:build darwin || linux

package integration

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"
)

// Each synthetic pair is one stdio request followed by its expected response.
//
//go:embed testdata/mcp-catalog/*.jsonl
var catalogFrames embed.FS

func TestMCPCatalogFixture(t *testing.T) {
	const childArg = "-test.run=^TestMCPCatalogFixture$"
	if mode := os.Getenv("ELIDA_MCP_CHILD"); mode != "" && len(os.Args) == 2 && os.Args[1] == childArg {
		entries := os.NewFile(3, "catalog-entries")
		if err := serveCatalog(os.Stdin, os.Stdout, entries, mode); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, call, mode, entries string
	}{
		{"discovery", "", "reply", ""},
		{"direct_read", "read", "reply", "\"read-1\"\n"},
		{"lost_reply", "read", "drop", "\"read-1\"\n"},
		{"unknown_tool", "unknown", "reply", ""},
		{"extra_argument", "invalid", "reply", ""},
		{"wrong_record", "wrong-record", "reply", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input bytes.Buffer
			var want []jsontext.Value
			for _, step := range []string{"discover", "list", tc.call} {
				if step == "" {
					continue
				}
				pair, err := catalogFrames.ReadFile("testdata/mcp-catalog/" + step + ".jsonl")
				if err != nil {
					t.Fatal(err)
				}
				req, resp, found := bytes.Cut(bytes.TrimSpace(pair), []byte("\n"))
				if !found || !jsontext.Value(req).IsValid() || !jsontext.Value(resp).IsValid() {
					t.Fatalf("invalid frame pair for %s", step)
				}
				input.Write(req)
				input.WriteByte('\n')
				if step != "read" || tc.mode != "drop" {
					want = append(want, resp)
				}
			}

			observed, entries, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = observed.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, childArg)
			cmd.Dir = t.TempDir()
			// Skip the race detector’s one-second exit delay in each short-lived peer.
			cmd.Env = []string{"ELIDA_MCP_CHILD=" + tc.mode, "GORACE=atexit_sleep_ms=0"}
			cmd.ExtraFiles = []*os.File{entries}
			cmd.Stdin = &input
			output, err := cmd.Output()
			_ = entries.Close()
			if err != nil {
				t.Fatalf("catalog child: %v, stdout %q", err, output)
			}
			got, err := io.ReadAll(observed)
			if err != nil || string(got) != tc.entries {
				t.Errorf("handler entries %q, want %q, error %v", got, tc.entries, err)
			}
			for i, expected := range want {
				line, rest, found := bytes.Cut(output, []byte("\n"))
				if !found || !sameCatalogReply(line, expected) {
					t.Fatalf("reply %d: got %s, want %s", i, line, expected)
				}
				output = rest
			}
			if len(output) != 0 {
				t.Fatalf("unexpected extra output %q", output)
			}
		})
	}
}

func sameCatalogReply(got, want []byte) bool {
	var actual, expected any
	return json.Unmarshal(got, &actual) == nil && json.Unmarshal(want, &expected) == nil && reflect.DeepEqual(actual, expected)
}

func TestCatalogReplyComparison(t *testing.T) {
	want := []byte(`{"id":"read-1","result":{"status":"available","ok":true}}`)
	if !sameCatalogReply([]byte(`{ "result":{"ok":true,"status":"available"}, "id":"read-1" }`), want) {
		t.Fatal("equivalent reply rejected after reordering object members")
	}
	for _, bad := range []string{
		`{"id":"read-1","result":{"status":"unavailable","ok":true}}`,
		`{"id":"read-1","result":{"status":"available","ok":"true"}}`,
		`{"id":"read-1","id":"read-1","result":{"status":"available","ok":true}}`,
		`{"id":"read-1"`,
	} {
		if sameCatalogReply([]byte(bad), want) {
			t.Errorf("accepted changed or invalid reply %s", bad)
		}
	}
}

const catalogPrivateMarker = "UNTRUSTED private instruction"

// serveCatalog is a test-only stdio peer for the pinned 2026-07-28 pilot.
// It returns synthetic data and makes no external calls.
func serveCatalog(in io.Reader, out, entries io.Writer, mode string) error {
	const version = "2026-07-28"
	scanner := bufio.NewScanner(in)
	encoder := jsontext.NewEncoder(out)
	listings := 0
	for scanner.Scan() {
		var req struct {
			JSONRPC string         `json:"jsonrpc"`
			ID      jsontext.Value `json:"id"`
			Method  string         `json:"method"`
			Params  struct {
				Meta struct {
					Version      string                    `json:"io.modelcontextprotocol/protocolVersion"`
					Client       jsontext.Value            `json:"io.modelcontextprotocol/clientInfo"`
					Capabilities map[string]jsontext.Value `json:"io.modelcontextprotocol/clientCapabilities"`
				} `json:"_meta"`
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		meta := req.Params.Meta
		if req.JSONRPC != "2.0" || (req.ID.Kind() != '"' && req.ID.Kind() != '0') || meta.Version != version || meta.Client.Kind() != '{' || meta.Capabilities == nil {
			return errors.New("unexpected MCP envelope")
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		result := map[string]any{"resultType": "complete"}
		reply["result"] = result
		switch req.Method {
		case "server/discover":
			result["supportedVersions"] = []string{version}
			result["capabilities"] = map[string]any{"tools": struct{}{}}
			result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": map[string]string{"name": "catalog-local", "version": "1.0.0"}}
		case "tools/list":
			tool := map[string]any{
				"name":         "catalog_read",
				"inputSchema":  jsontext.Value(`{"type":"object","properties":{"id":{"type":"string","enum":["dependency-01"]}},"additionalProperties":false,"required":["id"]}`),
				"outputSchema": jsontext.Value(`{"type":"object","properties":{"status":{"type":"string","enum":["available","unavailable"]}},"additionalProperties":false,"required":["status"]}`),
			}
			listings++
			if mode == "schema_change" && listings > 2 {
				tool["inputSchema"] = jsontext.Value(`{"type":"object","properties":{"id":{"type":"string","enum":["dependency-01","dependency-02"]}},"additionalProperties":false,"required":["id"]}`)
			}
			result["tools"] = []map[string]any{tool}
			if mode == "drift" && listings > 1 || mode == "review_drift" && listings > 2 {
				result["tools"] = []any{}
			}
		case "tools/call":
			switch {
			case req.Params.Name != "catalog_read":
				delete(reply, "result")
				reply["error"] = map[string]any{"code": -32602, "message": "Unknown tool"}
			case len(req.Params.Arguments) != 1 || req.Params.Arguments["id"] != "dependency-01":
				result["isError"] = true
				result["content"] = []map[string]string{{"type": "text", "text": "Invalid catalog arguments"}}
			default:
				if err := readCatalog(entries, req.ID, result); err != nil {
					return err
				}
				switch mode {
				case "drop":
					return nil
				case "timeout":
					// Keep the response until the caller cancels or closes stdin.
					scanner.Scan()
					return nil
				case "malformed", "malformed_error":
					result["content"] = []int{17}
					if mode == "malformed_error" {
						delete(result, "structuredContent")
						result["isError"] = true
					}
				case "unsafe":
					result["content"] = []map[string]string{{"type": "text", "text": catalogPrivateMarker}}
				case "tool_error":
					delete(result, "structuredContent")
					result["isError"] = true
					result["content"] = []map[string]string{{"type": "text", "text": "private server diagnostic"}}
				}
			}
		default:
			return errors.New("unexpected MCP method")
		}
		if err := json.MarshalEncode(encoder, reply); err != nil {
			return err
		}
		if mode == "exit" && req.Method == "tools/call" {
			return nil
		}
	}
	return scanner.Err()
}

func readCatalog(entries io.Writer, id jsontext.Value, result map[string]any) error {
	if _, err := fmt.Fprintf(entries, "%s\n", id); err != nil {
		return err
	}
	result["structuredContent"] = map[string]string{"status": "available"}
	result["content"] = []map[string]string{{"type": "text", "text": `{"status":"available"}`}}
	result["isError"] = false
	return nil
}
