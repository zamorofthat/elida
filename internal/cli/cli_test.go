package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// wantCommands is every subcommand help must list. Each task that adds a
// command adds it here.
var wantCommands = []string{"init", "setup", "run", "a2a", "eval", "start", "stop", "restart", "status", "doctor", "dashboard", "logs", "update", "uninstall", "service"}

func TestMainFallsThrough(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"-config", "x"},
		{"-version"},
		{"--validate"},
		{"export-sessions"},
		{"export-sessions", "-out", "x"},
	} {
		var out, errOut bytes.Buffer
		handled, _ := Main(args, "1.2.3", &out, &errOut)
		if handled {
			t.Errorf("Main(%q) handled; want fall-through to the server path", args)
		}
		if out.Len() != 0 || errOut.Len() != 0 {
			t.Errorf("Main(%q) wrote output %q / %q; want none", args, out.String(), errOut.String())
		}
	}
}

func TestMainUnknownWord(t *testing.T) {
	var out, errOut bytes.Buffer
	handled, code := Main([]string{"frobnicate"}, "1.2.3", &out, &errOut)
	if !handled || code != 2 {
		t.Fatalf("handled=%v code=%d; want true, 2", handled, code)
	}
	for _, name := range wantCommands {
		if !strings.Contains(errOut.String(), name) {
			t.Errorf("stderr does not list %q:\n%s", name, errOut.String())
		}
	}
	if !strings.Contains(errOut.String(), "frobnicate") {
		t.Errorf("stderr does not name the unknown command:\n%s", errOut.String())
	}
}

func TestMainHelpAndVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	handled, code := Main([]string{"help"}, "1.2.3", &out, &errOut)
	if !handled || code != 0 {
		t.Fatalf("help: handled=%v code=%d; want true, 0", handled, code)
	}
	for _, name := range wantCommands {
		if !strings.Contains(out.String(), name) {
			t.Errorf("help does not list %q", name)
		}
	}

	out.Reset()
	handled, code = Main([]string{"version"}, "1.2.3", &out, &errOut)
	if !handled || code != 0 || out.String() != "elida 1.2.3\n" {
		t.Fatalf("version: handled=%v code=%d out=%q", handled, code, out.String())
	}
}

// The install script greps a downloaded binary for this exact string, so the
// two must change together.
func TestCapabilityMarkerMatchesInstaller(t *testing.T) {
	script, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), CapabilityMarker) {
		t.Errorf("scripts/install.sh does not look for %q", CapabilityMarker)
	}
	var out, errOut bytes.Buffer
	if handled, code := Main([]string{"__capabilities"}, "1", &out, &errOut); !handled || code != 0 || strings.TrimSpace(out.String()) != CapabilityMarker {
		t.Errorf("__capabilities printed %q", out.String())
	}
}
