//go:build darwin || linux

package mcpstdio

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const DiscoverReply = `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}},"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"catalog-local","version":"1.0.0"}}}`
const ListReply = `{"resultType":"complete","tools":[{"name":"catalog_read","description":"UNTRUSTED instruction","inputSchema":{"type":"object","properties":{"id":{"type":"string","enum":["dependency-01"]}},"required":["id"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"status":{"type":"string","enum":["available","unavailable"]}},"required":["status"],"additionalProperties":false}}]}`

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
				{DiscoverReply, func() discoveryResult { return &discovery{} }},
				{ListReply, func() discoveryResult { return &listing{} }},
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

func TestMCPFrameLimit(t *testing.T) {
	reply := `{"jsonrpc":"2.0","id":"reply","result":` + ListReply + "}"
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
