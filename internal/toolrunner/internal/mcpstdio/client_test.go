//go:build darwin || linux

package mcpstdio

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
)

const discoverReply = `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}},"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"catalog-local","version":"1.0.0"}}}`
const listReply = `{"resultType":"complete","tools":[{"name":"catalog_read","description":"UNTRUSTED instruction","inputSchema":{"type":"object","properties":{"id":{"type":"string","enum":["dependency-01"]}},"required":["id"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"status":{"type":"string","enum":["available","unavailable"]}},"required":["status"],"additionalProperties":false}}]}`

// A read-only descriptor selects the peer behavior. No command arguments,
// inherited settings or credentials are necessary to run the child.
func TestMain(m *testing.M) {
	if len(os.Args) == 1 && filepath.Base(os.Args[0]) == "catalog-server" {
		if servePeer() {
			os.Exit(0)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func servePeer() bool {
	resource := os.NewFile(3, "catalog")
	if resource == nil || os.Getenv("ELIDA_MCP_TEST_SECRET") != "" {
		return false
	}
	mode, err := io.ReadAll(resource)
	if err != nil || len(mode) == 0 {
		return false
	}
	if _, err := resource.Write([]byte("change")); err == nil {
		return false
	}
	scanner := bufio.NewScanner(os.Stdin)
	previous := ""
	for _, method := range []string{"server/discover", "tools/list"} {
		var req struct {
			JSONRPC string `json:"jsonrpc"`
			ID      string `json:"id"`
			Method  string `json:"method"`
			Params  struct {
				Meta struct {
					Version string `json:"io.modelcontextprotocol/protocolVersion"`
					Client  struct {
						Name    string `json:"name"`
						Version string `json:"version"`
					} `json:"io.modelcontextprotocol/clientInfo"`
					Caps *struct{} `json:"io.modelcontextprotocol/clientCapabilities"`
				} `json:"_meta"`
			} `json:"params"`
		}
		if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &req, json.RejectUnknownMembers(true)) != nil {
			return false
		}
		meta := req.Params.Meta
		if req.JSONRPC != "2.0" || req.ID == "" || req.ID == previous || req.Method != method || meta.Version != "2026-07-28" || meta.Client.Name == "" || meta.Client.Version == "" || meta.Caps == nil {
			return false
		}
		previous = req.ID
		result := discoverReply
		if method == "tools/list" {
			result = listReply
		}
		if string(mode) == "stall" {
			time.Sleep(time.Minute)
		}
		if string(mode) == "exit" {
			return false
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%q,\"result\":%s}\n", req.ID, result)
	}
	if string(mode) == "notify" {
		fmt.Println(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
	}
	if string(mode) == "eof" {
		return true
	}
	return !scanner.Scan()
}

func pinned(t *testing.T, mode string) Config {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Executable: filepath.Join(dir, "server"), Resource: filepath.Join(dir, "catalog"),
		Registration: mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 1, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: fmt.Sprintf("%x", sha256.Sum256(binary)), ResourceSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(mode)))}}
	if err := os.WriteFile(cfg.Executable, binary, 0500); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Resource, []byte(mode), 0400); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMCPDiscovery(t *testing.T) {
	t.Setenv("ELIDA_MCP_TEST_SECRET", "not-for-child")
	cfg := pinned(t, "ok")
	client, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	a := client.Binding()
	if a.RegistrationID != "catalog-local" || a.Generation == "" || a.ContractDigest != cfg.Registration.NewBinding().ContractDigest || strings.Contains(fmt.Sprint(a), "UNTRUSTED") {
		t.Fatal("wrong binding")
	}
	client.Close()
	if client.Binding() != (mcpcatalog.Binding{}) {
		t.Fatal("closed client still bound")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	again, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if b := again.Binding(); b.Generation == "" || a.Generation == b.Generation || a.ContractDigest != b.ContractDigest {
		t.Fatal("restart did not replace generation")
	}
	cancel()
	if again.Binding() != (mcpcatalog.Binding{}) {
		t.Fatal("caller cancellation left binding active")
	}
	select {
	case <-again.done:
	case <-time.After(2 * time.Second):
		t.Fatal("caller cancellation left the child running")
	}
	for _, mode := range []string{"notify", "eof", "exit", "stall"} {
		t.Run(mode, func(t *testing.T) {
			c := pinned(t, mode)
			childCtx, end := context.WithTimeout(t.Context(), 3*time.Second)
			defer end()
			if mode == "stall" {
				var stop context.CancelFunc
				childCtx, stop = context.WithTimeout(childCtx, 250*time.Millisecond)
				defer stop()
			}
			cl, err := Open(childCtx, c)
			if err != nil {
				return
			}
			defer cl.Close()
			if mode == "stall" || mode == "exit" {
				t.Fatal("accepted missing discovery")
			}
			select {
			case <-cl.done:
			case <-time.After(2 * time.Second):
				t.Fatal("client did not invalidate")
			}
			if cl.Binding() != (mcpcatalog.Binding{}) {
				t.Fatal("stale registration")
			}
		})
	}
}

func TestMCPRejectUntrustedFiles(t *testing.T) {
	cfg := pinned(t, "ok")
	bad := cfg
	bad.Executable = filepath.Join(t.TempDir(), "missing")
	reject := func(c Config) {
		t.Helper()
		cl, err := Open(t.Context(), c)
		if err == nil {
			cl.Close()
			t.Fatal("accepted untrusted files")
		}
		if strings.Contains(err.Error(), filepath.Dir(c.Executable)) || strings.Contains(err.Error(), c.Resource) {
			t.Fatal("error disclosed a path")
		}
	}
	reject(bad)
	bad = cfg
	bad.Registration.BinarySHA256 = strings.Repeat("a", 64)
	reject(bad)
	bad = cfg
	bad.Registration.ResourceSHA256 = strings.Repeat("a", 64)
	reject(bad)
	bad = cfg
	bad.Registration.ServerID = "other"
	reject(bad)
	bad = cfg
	bad.Resource = filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(cfg.Resource, bad.Resource); err != nil {
		t.Fatal(err)
	}
	reject(bad)
	if err := os.Chmod(cfg.Resource, 0600); err != nil {
		t.Fatal(err)
	}
	reject(cfg)
	if err := os.Chmod(cfg.Resource, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.Executable, 0700); err != nil {
		t.Fatal(err)
	}
	reject(cfg)
}

func TestMCPDiscoveryFrames(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"missing capability", `"tools":{}`, `"tools":null`},
		{"missing version", `,"version":"1.0.0"`, ""},
		{"empty tools", `"tools":`, `"tools":[],"other":`},
		{"description type", `"UNTRUSTED instruction"`, `{"text":"content"}`},
		{"wrong server", "catalog-local", "remote"},
		{"wrong protocol", "2026-07-28", "2025-11-25"},
		{"server version", "1.0.0", "1.1.0"},
		{"capability", `"tools":{}`, `"tools":{},"extensions":{}`},
		{"callback", `"result":`, `"method":"sampling/createMessage","result":`},
		{"duplicate", `"resultType":`, `"resultType":"bad","resultType":`},
		{"duplicate nested", `"enum":["dependency-01"]`, `"enum":[],"enum":["dependency-01"]`},
		{"wrong tool", "catalog_read", "execute"},
		{"two tools", `"tools":[`, `"tools":[{"name":"catalog_read"},`},
		{"wrong resource", "dependency-01", "dependency-02"},
		{"extra property", `"properties":{"id"`, `"properties":{"extra":{},"id"`},
		{"wrong output", "unavailable", "unknown"},
		{"output type", `"status":{"type":"string"`, `"status":{"type":"number"`},
		{"pagination", `"tools":[`, `"nextCursor":null,"tools":[`},
		{"interaction", `"complete"`, `"input_required"`},
		{"error plus result", `"result":`, `"error":null,"result":`},
		{"wrong id", `"id":"reply"`, `"id":"other"`},
		{"truncated", "\n", ""},
		{"malformed", `"jsonrpc"`, `"jsonrpc`},
		{"oversized", `"jsonrpc"`, strings.Repeat(" ", 65537) + `"jsonrpc"`},
		{"two replies", "\n", "\n{}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matched := false
			for _, step := range []struct {
				reply  string
				result func() discoveryResult
			}{
				{discoverReply, func() discoveryResult { return &discovery{} }},
				{listReply, func() discoveryResult { return &listing{} }},
			} {
				frame := `{"jsonrpc":"2.0","id":"reply","result":` + step.reply + "}\n"
				if !strings.Contains(frame, tc.from) {
					continue
				}
				matched = true
				parse := func(s string) bool {
					reader := bufio.NewReaderSize(strings.NewReader(s), maxFrame+1)
					return readReply(reader, "reply", step.result()) == nil
				}
				if !parse(frame) {
					t.Fatal("control rejected")
				}
				if parse(strings.Replace(frame, tc.from, tc.to, 1)) {
					t.Fatal("accepted invalid reply")
				}
			}
			if !matched {
				t.Fatal("mutation missing")
			}
		})
	}
}

func TestMCPDiscoveryDeadline(t *testing.T) {
	cfg := pinned(t, "stall")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	cl, err := Open(ctx, cfg)
	if err == nil {
		cl.Close()
		t.Fatal("stalled discovery accepted")
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second || elapsed > 8*time.Second || ctx.Err() != nil {
		t.Fatalf("discovery deadline ran for %v", elapsed)
	}
}

func TestMCPFrameLimit(t *testing.T) {
	reply := `{"jsonrpc":"2.0","id":"reply","result":` + listReply + "}"
	for _, size := range []int{maxFrame, maxFrame + 1} {
		frame := reply + strings.Repeat(" ", size-len(reply)) + "\n"
		reader := bufio.NewReaderSize(strings.NewReader(frame), maxFrame+1)
		if got := readReply(reader, "reply", &listing{}) == nil; got != (size == maxFrame) {
			t.Errorf("size %d accepted %v", size, got)
		}
	}
}
func TestMCPSnapshotCancellation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "catalog")
	if err := os.WriteFile(src, []byte("catalog"), 0400); err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte("catalog")))
	if !snapshot(t.Context(), src, filepath.Join(dir, "good"), pin, false) {
		t.Fatal("valid snapshot rejected")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dest := filepath.Join(dir, "canceled")
	if snapshot(ctx, src, dest, pin, false) {
		t.Fatal("snapshot continued after cancellation")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("opened a destination after cancellation")
	}
}
