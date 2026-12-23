package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"elida/internal/config"
)

func TestSetupClients(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: filepath.Join(t.TempDir(), "home")}
	t.Setenv("ELIDA_HOME", h.Dir)
	var out bytes.Buffer
	setup := func() []byte {
		t.Helper()
		if handled, code := Main([]string{"setup", "--no-start"}, "test", &out, &out); !handled || code != 0 {
			t.Fatal(out.String())
		}
		raw, err := os.ReadFile(h.ConfigPath())
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	first := setup()
	if !bytes.Equal(first, setup()) {
		t.Fatal("repeat setup changed the config")
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Proxy.Auth.Enabled || len(cfg.Proxy.Auth.Keys) != 2 || cfg.Policy.Mode != "audit" {
		t.Fatal("expected two named keys and audit policy")
	}
	a, b := namedKey(cfg, "claude-code"), namedKey(cfg, "codex")
	if len(a) != 64 || len(b) != 64 || a == b || strings.Contains(out.String(), a) || strings.Contains(out.String(), b) {
		t.Fatal("keys missing, duplicated or printed")
	}
	info, err := os.Stat(h.ConfigPath())
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("config must be private")
	}
}

func TestSetupPreservesCustomConfig(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("TEST_CLAUDE_KEY", "existing-private-key")
	data := `# user comment
listen: 127.0.0.1:8533
proxy:
  auth:
    enabled: true
    keys:
      - {name: claude-code, key: "${TEST_CLAUDE_KEY}"}
      - {name: another, key: legacy-key}
`
	if err := os.WriteFile(h.ConfigPath(), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if changed, err := setupClients(h, false); err != nil || !changed {
		t.Fatalf("setup %v %v", changed, err)
	}
	raw, err := os.ReadFile(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("# user comment")) || !bytes.Contains(raw, []byte("${TEST_CLAUDE_KEY}")) || bytes.Contains(raw, []byte("existing-private-key")) {
		t.Fatal("comment or secret reference damaged")
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil || cfg.Listen != "127.0.0.1:8533" || namedKey(cfg, "claude-code") != "existing-private-key" || namedKey(cfg, "another") != "legacy-key" || len(cfg.Proxy.Auth.Keys) != 3 {
		t.Fatal("existing settings changed")
	}
}

func TestSetupRefusesUnsafeConfig(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	for _, raw := range []string{"listen: 0.0.0.0:8000\n", "listen: 127.0.0.1:8421\nproxy:\n  auth:\n    trusted_networks: [127.0.0.0/8]\n", "invalid: [", "listen: 127.0.0.1:8421\n---\nother: true\n"} {
		if err := os.WriteFile(h.ConfigPath(), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := setupClients(h, false); err == nil {
			t.Fatalf("unexpected success for %q", raw)
		}
		after, err := os.ReadFile(h.ConfigPath())
		if err != nil || string(after) != raw {
			t.Fatal("overwrote config on failure")
		}
	}
}

func TestSetupStartsOnce(t *testing.T) {
	_, runner := commandHome(t, true)
	var output bytes.Buffer
	if runSetup(nil, "test", &output, &output) != 0 || runner.indexOf("systemctl --user enable") < 0 {
		t.Fatal(output.String())
	}
	calls := len(runner.calls)
	if runSetup(nil, "test", &output, &output) != 0 || len(runner.calls) != calls {
		t.Fatal("restarted healthy service on repeat setup")
	}
}

func TestRunNamedClients(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	t.Setenv("OPENAI_API_KEY", "provider-key")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Other: keep\nX-Elida-API-Key: obsolete")
	if _, err := Init(h, InitOptions{PortFree: allFree, ProxyPort: 8555}); err != nil {
		t.Fatal(err)
	}
	if _, err := setupClients(h, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", h.Dir)
	for _, name := range []string{"claude", "codex"} {
		fixture := `#!/bin/sh
printf '%s\n' "$@" "END_ARGS" "$ANTHROPIC_BASE_URL" "$ANTHROPIC_CUSTOM_HEADERS" "$ELIDA_CODEX_PROXY_KEY" "$OPENAI_API_KEY"
exit 7
`
		if err := os.WriteFile(filepath.Join(h.Dir, name), []byte(fixture), 0700); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		_, code := Main([]string{"run", name, "arg with spaces"}, "test", &stdout, &stderr)
		if code != 7 {
			t.Fatalf("%s exited %d: %s", name, code, stderr.String())
		}
		args, env, _ := strings.Cut(stdout.String(), "END_ARGS")
		claude, codex := namedKey(cfg, "claude-code"), namedKey(cfg, "codex")
		if strings.Contains(args, claude) || strings.Contains(args, codex) || !strings.Contains(args, "arg with spaces") {
			t.Fatal("unsafe arguments")
		}
		if name == "claude" {
			if !strings.Contains(env, "http://127.0.0.1:8555\nX-Other: keep\nX-Elida-API-Key: "+claude) || strings.Contains(env, codex) || strings.Contains(env, "obsolete") {
				t.Fatal("Claude environment")
			}
		} else if !strings.Contains(args, "http://127.0.0.1:8555/v1") || !strings.Contains(args, "ELIDA_CODEX_PROXY_KEY") || !strings.Contains(env, codex) || strings.Contains(env, claude) || !strings.Contains(env, "provider-key") {
			t.Fatal("Codex environment")
		}
	}
}

func TestClientCommandErrors(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	t.Setenv("ELIDA_HOME", h.Dir)
	t.Setenv("PATH", h.Dir)
	t.Setenv("OPENAI_API_KEY", "")
	check := func(want int, message string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		if handled, code := Main(args, "test", &out, &out); !handled || code != want || !strings.Contains(out.String(), message) {
			t.Fatalf("%v returned %d: %s", args, code, out.String())
		}
	}
	check(2, "Usage:", "setup", "extra")
	check(2, "Usage:", "run", "other")
	check(1, "elida setup", "run", "claude")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(h.ConfigPath(), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("listen: 0.0.0.0:8421\n")
	check(1, "loopback", "setup", "--no-start")
	write("invalid: [")
	check(1, "doctor", "run", "claude")
	check(1, "doctor", "setup", "--no-start")
	write("listen: 127.0.0.1:8421\n")
	check(0, "Named proxy keys", "setup", "--no-start")
	check(1, "OPENAI_API_KEY", "run", "codex")
	check(1, "PATH", "run", "claude")
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientCommand(cfg, "other", nil); err == nil {
		t.Fatal("accepted unknown client")
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(h.Dir, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		check(0, "", "run", "claude")
	}
	cfg.Listen = "127.0.0.1:0"
	if _, err := clientCommand(cfg, "claude", nil); err == nil {
		t.Fatal("accepted zero port")
	}
	cfg.Listen = "0.0.0.0:8421"
	if _, err := clientCommand(cfg, "claude", nil); err == nil {
		t.Fatal("accepted remote listener")
	}
	t.Setenv("ELIDA_HOME", h.ConfigPath())
	check(1, "initialize", "setup", "--no-start")
	if runtime.GOOS != "windows" {
		t.Setenv("ELIDA_HOME", "")
		t.Setenv("HOME", "")
		check(1, "home folder", "run", "claude")
	}
}

func TestSetupRejectsUnsafeFiles(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	if _, err := setupClients(h, false); err == nil {
		t.Fatal("accepted missing config")
	}
	if _, err := setupClients(Home{Dir: filepath.Join(h.Dir, "missing")}, false); err == nil {
		t.Fatal("accepted missing home")
	}
	for _, raw := range []string{
		"proxy: null",
		"proxy: {auth: null}",
		"proxy: {auth: {keys: null}}",
		"value: &flag true\nproxy: {auth: {enabled: *flag}}",
		`proxy: {auth: {keys: [{name: codex, key: "one\ntwo"}]}}`,
	} {
		raw = "listen: 127.0.0.1:8421\n" + raw
		if err := os.WriteFile(h.ConfigPath(), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if changed, err := setupClients(h, false); changed || err == nil {
			t.Fatalf("accepted %s", raw)
		}
		if b, err := os.ReadFile(h.ConfigPath()); err != nil || string(b) != raw {
			t.Fatal("config changed")
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.WriteFile(h.ConfigPath(), []byte("listen: 127.0.0.1:8421\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := setupClients(h, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.ConfigPath(), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := setupClients(h, false); err == nil || !strings.Contains(err.Error(), "chmod") {
		t.Fatal("accepted readable keys")
	}
	link := Home{Dir: t.TempDir()}
	if err := os.Symlink(h.ConfigPath(), link.ConfigPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := setupClients(link, false); err == nil || !strings.Contains(err.Error(), "regular") {
		t.Fatal("accepted symlink")
	}
}

func TestSetupUnhealthyService(t *testing.T) {
	_, runner := commandHome(t, false)
	var out bytes.Buffer
	for i := 0; i < 2; i++ {
		before := len(runner.calls)
		if code := runSetup(nil, "test", &out, &out); code == 0 || len(runner.calls) == before {
			t.Fatalf("attempt %d: %s", i, out.String())
		}
	}
}
