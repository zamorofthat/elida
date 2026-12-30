//go:build darwin || linux

package mcpstdio_test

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
	"elida/internal/toolrunner"
	"elida/internal/toolrunner/internal/mcpstdio"
)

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
	raw, err := io.ReadAll(resource)
	if err != nil || len(raw) == 0 {
		return false
	}
	if _, err := resource.Write([]byte("change")); err == nil {
		return false
	}
	mode, signalPath, _ := strings.Cut(string(raw), "\n")
	if mode == "mark-start-and-exit" {
		return os.Mkdir(signalPath, 0700) == nil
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
		result := mcpstdio.DiscoverReply
		if method == "tools/list" {
			result = mcpstdio.ListReply
		}
		if mode == "stall" {
			time.Sleep(time.Minute)
		}
		if mode == "exit" {
			return false
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%q,\"result\":%s}\n", req.ID, result)
	}
	// The parent releases the peer only after observing a live binding.
	if signalPath != "" {
		for {
			if _, err := os.Stat(signalPath); err == nil {
				break
			} else if !os.IsNotExist(err) {
				return false
			}
			time.Sleep(time.Millisecond)
		}
	}
	if mode == "notify" {
		fmt.Println(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
	}
	if mode == "eof" {
		_ = os.Stdout.Close()
	}
	return !scanner.Scan()
}

func pinned(t *testing.T, mode string) mcpstdio.Config {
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
	cfg := mcpstdio.Config{Executable: filepath.Join(dir, "server"), Resource: filepath.Join(dir, "catalog"),
		Registration: mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 1, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: fmt.Sprintf("%x", sha256.Sum256(binary)), ResourceSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(mode)))}}
	if err := os.WriteFile(cfg.Executable, binary, 0500); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Resource, []byte(mode), 0400); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func openCatalog(ctx context.Context, cfg mcpstdio.Config) (*toolrunner.MCPCatalog, error) {
	return toolrunner.OpenMCPCatalog(ctx, cfg.Registration, cfg.Executable, cfg.Resource)
}

func TestMCPDiscovery(t *testing.T) {
	t.Setenv("ELIDA_MCP_TEST_SECRET", "not-for-child")
	cfg := pinned(t, "ok")
	client, err := openCatalog(t.Context(), cfg)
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
	again, err := openCatalog(ctx, cfg)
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
	case <-again.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("caller cancellation left the child running")
	}
	for _, mode := range []string{"notify", "eof", "exit", "stall"} {
		t.Run(mode, func(t *testing.T) {
			peer := mode
			release := filepath.Join(t.TempDir(), "release")
			if mode == "notify" || mode == "eof" {
				peer += "\n" + release
			}
			c := pinned(t, peer)
			childCtx, end := context.WithTimeout(t.Context(), 10*time.Second)
			defer end()
			if mode == "stall" {
				var stop context.CancelFunc
				childCtx, stop = context.WithTimeout(childCtx, 250*time.Millisecond)
				defer stop()
			}
			cl, err := openCatalog(childCtx, c)
			if mode == "stall" || mode == "exit" {
				if err == nil {
					cl.Close()
					t.Fatal("accepted missing discovery")
				}
				if mode == "stall" && childCtx.Err() != context.DeadlineExceeded {
					t.Fatalf("stall returned before the deadline: %v", err)
				}
				if mode == "exit" && childCtx.Err() != nil {
					t.Fatal("did not detect peer exit before timeout")
				}
				return
			}
			if err != nil {
				t.Fatalf("discovery must complete before %s: %v", mode, err)
			}
			defer cl.Close()
			if cl.Binding().Generation == "" {
				t.Fatal("missing live binding")
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-cl.Done():
				if err := childCtx.Err(); err != nil {
					t.Fatalf("caller canceled before invalidation: %v", err)
				}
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
	marker := filepath.Join(t.TempDir(), "started")
	cfg := pinned(t, "mark-start-and-exit\n"+marker)
	bad := cfg
	bad.Executable = filepath.Join(t.TempDir(), "missing")
	reject := func(c mcpstdio.Config) {
		t.Helper()
		cl, err := openCatalog(t.Context(), c)
		if err == nil {
			cl.Close()
			t.Fatal("accepted untrusted files")
		}
		if strings.Contains(err.Error(), filepath.Dir(c.Executable)) || strings.Contains(err.Error(), c.Resource) {
			t.Fatal("error disclosed a path")
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatal("rejected registration started the peer")
		} else if !os.IsNotExist(statErr) {
			t.Fatal(statErr)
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
	bad.Registration.Revision = 0
	reject(bad)
	bad = cfg
	bad.Registration.SchemaSHA256 = strings.Repeat("b", 64)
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

	// A trusted child can start and still fail discovery. Check the same
	// marker with the original pins and permissions restored.
	if err := os.Chmod(cfg.Executable, 0500); err != nil {
		t.Fatal(err)
	}
	if cl, err := openCatalog(t.Context(), cfg); err == nil {
		cl.Close()
		t.Fatal("discovery succeeded after peer exit")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("missing positive start control", err)
	}
}

func TestMCPDiscoveryDeadline(t *testing.T) {
	cfg := pinned(t, "stall")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	cl, err := openCatalog(ctx, cfg)
	if err == nil {
		cl.Close()
		t.Fatal("stalled discovery accepted")
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second || elapsed > 8*time.Second || ctx.Err() != nil {
		t.Fatalf("discovery deadline ran for %v", elapsed)
	}
}
