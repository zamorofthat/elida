package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"elida/internal/config"
)

func TestInitLoggingHonorsLogFile(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	path := filepath.Join(t.TempDir(), "logs", "elida.log")
	t.Setenv("ELIDA_LOG_FILE", path)
	initLogging(&config.Config{})
	slog.Info("hello from the service", "marker", "m-1")

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no log file: %v", err)
	}
	if !strings.Contains(string(got), `"marker":"m-1"`) {
		t.Errorf("log file lacks the record: %q", got)
	}
}

func TestLogOutputDefaultsToStdout(t *testing.T) {
	t.Setenv("ELIDA_LOG_FILE", "") // empty counts as unset
	if logOutput() != os.Stdout {
		t.Error("with ELIDA_LOG_FILE unset, logs must go to stdout as before")
	}
}
