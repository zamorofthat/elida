//go:build darwin || linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/a2a"
	"elida/internal/toolrunner"
)

func TestHostA2APolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy")
	raw := []byte(strings.Repeat("a", a2a.MaxPolicyBytes))
	route := a2a.CatalogRoute{AgentID: "stock", PolicySHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)}
	a := agentCatalog{Route: route, PolicyFile: path}
	check := func(ctx context.Context, want bool) {
		t.Helper()
		data, err := a.policy(ctx)
		if (err == nil) != want || (want && string(data) != string(raw)) || (!want && data != nil) {
			t.Fatal("unexpected policy snapshot")
		}
	}
	check(t.Context(), false)
	if err := os.WriteFile(path, raw, 0400); err != nil {
		t.Fatal(err)
	}
	check(t.Context(), true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(ctx, false)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	a.PolicyFile = link
	check(t.Context(), false)
	a.PolicyFile = path
	for _, replacement := range [][]byte{append(raw, 'b'), []byte("other"), nil} {
		next := filepath.Join(dir, "next")
		if err := os.WriteFile(next, replacement, 0400); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
		check(t.Context(), false)
	}
}

func TestHostAgentSettings(t *testing.T) {
	const route = `{"agent_id":"stock","policy_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","expires_at":"2099-01-01T00:00:00Z"}`
	for _, value := range []string{
		"null", "{}", `{"policy_file":"/policy"}`, `{"route":` + route + `,"policy_file":"relative"}`,
		`{"route":` + route + `,"policy_file":"/policy","endpoint":"https://example.invalid"}`,
		`{"route":` + route + `,"policy_file":"/policy","ca_pem":null}`,
		`{"route":` + route + `,"policy_file":"/policy","ca_pem":"untrusted"}`,
	} {
		var b bootstrap
		if json.Unmarshal([]byte(`{"a2a_catalog":`+value+`}`), &b, json.RejectUnknownMembers(true)) == nil {
			t.Fatal("accepted invalid route or trust settings", value)
		}
	}
	if taskOutcome(t.Context(), toolrunner.ErrA2ATaskUnconfirmed) != "task_unconfirmed" {
		t.Fatal("inferred evidence without a retry handle")
	}
}
