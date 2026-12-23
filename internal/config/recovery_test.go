package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInvalidRecoveryRejectedAtStartup(t *testing.T) {
	for _, c := range []struct{ name, storage, extra string }{
		{"storage off", "false", "path: /queue"},
		{"missing directory", "true", "mode: strict"},
		{"unknown mode", "true", "path: /queue\n    mode: strcit"},
		{"negative size", "true", "path: /queue\n    max_size: -1"},
		{"tiny size", "true", "path: /queue\n    max_size: 8KB"},
		{"invalid suffix", "true", "path: /queue\n    max_size: 512MBB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			body := "backend: http://127.0.0.1:8000\nstorage:\n  enabled: " + c.storage + "\n  recovery:\n    enabled: true\n    " + c.extra + "\n"
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatal("invalid recovery settings accepted")
			}
		})
	}
}
