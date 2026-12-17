package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"elida/internal/config"
)

func allFree(int) bool { return true }

// clearElidaEnv keeps a developer's own ELIDA_* settings out of config.Load.
func clearElidaEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "ELIDA_") {
			t.Setenv(name, "")
		}
	}
}

func TestInitWritesLoadableConfig(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: filepath.Join(t.TempDir(), ".elida")}
	res, err := Init(h, InitOptions{PortFree: allFree})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.ProxyAddr != "127.0.0.1:8421" || res.ControlAddr != "127.0.0.1:9421" {
		t.Fatalf("result = %+v", res)
	}

	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8421" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if cfg.Control.Listen != "127.0.0.1:9421" || !cfg.Control.Enabled {
		t.Errorf("Control = %+v", cfg.Control)
	}
	if !cfg.Storage.Enabled || cfg.Storage.Path != h.DBPath() || !filepath.IsAbs(cfg.Storage.Path) {
		t.Errorf("Storage = enabled %v path %q", cfg.Storage.Enabled, cfg.Storage.Path)
	}
	if !cfg.Policy.Enabled || cfg.Policy.Preset != "coding-agent" || cfg.Policy.Mode != "audit" {
		t.Errorf("Policy = enabled %v preset %q mode %q", cfg.Policy.Enabled, cfg.Policy.Preset, cfg.Policy.Mode)
	}
	if cfg.Decision.Enabled {
		t.Error("the semantic detector must stay off in a home install")
	}
	for name, typ := range map[string]string{"anthropic": "anthropic", "mistral": "mistral", "openai": "openai"} {
		b, ok := cfg.Backends[name]
		if !ok || b.Type != typ {
			t.Errorf("backend %q = %+v (present %v)", name, b, ok)
		}
	}
	if !cfg.Backends["anthropic"].Default || cfg.Backends["openai"].Default {
		t.Error("anthropic must be the only default backend")
	}
	if r := cfg.Validate(); !r.Valid {
		t.Errorf("config does not validate: %+v", r.Errors)
	}
	if err := config.ValidateSecurityConfig(cfg); err != nil {
		t.Errorf("security validation: %v", err)
	}
	for _, dir := range []string{"data", "logs"} {
		if st, err := os.Stat(filepath.Join(h.Dir, dir)); err != nil || !st.IsDir() {
			t.Errorf("%s directory missing: %v", dir, err)
		}
	}
}

func TestInitNeverOverwrites(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	existing := []byte("listen: \"127.0.0.1:7001\"\ncontrol:\n  listen: \"127.0.0.1:7002\"\n# mine\n")
	if err := os.WriteFile(h.ConfigPath(), existing, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Init(h, InitOptions{PortFree: allFree})
	if err != nil {
		t.Fatal(err)
	}
	if res.Created {
		t.Error("Created = true for an existing config")
	}
	if res.ProxyAddr != "127.0.0.1:7001" || res.ControlAddr != "127.0.0.1:7002" {
		t.Errorf("addresses not read from the existing file: %+v", res)
	}
	got, _ := os.ReadFile(h.ConfigPath())
	if !bytes.Equal(got, existing) {
		t.Errorf("config was rewritten:\n%s", got)
	}
}

func TestInitPicksNextFreePort(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	busy := map[int]bool{8421: true, 8422: true}
	res, err := Init(h, InitOptions{PortFree: func(p int) bool { return !busy[p] }})
	if err != nil {
		t.Fatal(err)
	}
	if res.ProxyAddr != "127.0.0.1:8423" || res.ControlAddr != "127.0.0.1:9421" {
		t.Fatalf("result = %+v", res)
	}
}

func TestInitListenersNeverSharePort(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	res, err := Init(h, InitOptions{ProxyPort: 9000, ControlPort: 9000, PortFree: allFree})
	if err != nil {
		t.Fatal(err)
	}
	if res.ProxyAddr == res.ControlAddr {
		t.Fatalf("both listeners on %s", res.ProxyAddr)
	}
}

func TestInitRecordsInstallInfo(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: t.TempDir()}
	if _, err := Init(h, InitOptions{PortFree: allFree, Method: "script", Version: "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	info, err := ReadInstallInfo(h)
	if err != nil || info.Method != "script" || info.Version != "1.2.3" {
		t.Fatalf("got %+v, %v", info, err)
	}
}

func TestInitCommandPrintsAddressesAndNextStep(t *testing.T) {
	clearElidaEnv(t)
	t.Setenv("ELIDA_HOME", filepath.Join(t.TempDir(), "home"))
	var out, errOut bytes.Buffer
	handled, code := Main([]string{"init", "--method", "script", "--version-label", "9.9.9"}, "9.9.9", &out, &errOut)
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stderr=%s", handled, code, errOut.String())
	}
	for _, want := range []string{"127.0.0.1:", "elida start"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestInitRecordsTheBinaryItWasRunFrom(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: filepath.Join(t.TempDir(), ".elida")}
	if _, err := Init(h, InitOptions{PortFree: allFree, Method: MethodScript, Version: "1.2.3", BinPath: "/home/u/.local/bin/elida"}); err != nil {
		t.Fatal(err)
	}
	info, err := ReadInstallInfo(h)
	if err != nil || info.Bin != "/home/u/.local/bin/elida" {
		t.Fatalf("install.json = %+v, %v; want the binary path recorded", info, err)
	}
}

// A kept config with no install.json (ELIDA was uninstalled, then installed
// another way) gets a fresh record instead of none.
func TestInitRewritesAMissingInstallRecord(t *testing.T) {
	clearElidaEnv(t)
	h := Home{Dir: filepath.Join(t.TempDir(), ".elida")}
	if _, err := Init(h, InitOptions{PortFree: allFree, Method: MethodScript, BinPath: "/a/elida"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(h.InstallInfoPath()); err != nil {
		t.Fatal(err)
	}
	res, err := Init(h, InitOptions{PortFree: allFree, BinPath: "/b/elida"})
	if err != nil || res.Created {
		t.Fatalf("Init = %+v, %v; want the existing config kept", res, err)
	}
	info, err := ReadInstallInfo(h)
	if err != nil || info.Bin != "/b/elida" || info.Method == MethodScript {
		t.Fatalf("install.json = %+v, %v; want a new record for /b/elida that is not a script install", info, err)
	}
}
