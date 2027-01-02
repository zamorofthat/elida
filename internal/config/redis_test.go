package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRedisMigrationTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "elida.yaml")
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{{"12m", 12 * time.Minute}, {"0s", 0}, {"-1s", -time.Second}} {
		body := "backend: http://127.0.0.1:8000\nsession:\n  store: redis\n  redis:\n    migration_timeout: " + tc.value + "\n"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if tc.want < 0 {
			if err == nil {
				t.Error("accepted negative migration timeout")
			}
		} else if err != nil || cfg.Session.Redis.MigrationTimeout != tc.want {
			t.Errorf("migration_timeout %s was not loaded: %v", tc.value, err)
		}
	}
}
