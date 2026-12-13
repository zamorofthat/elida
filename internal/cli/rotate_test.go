package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRotatingWriterCaps(t *testing.T) {
	const max = 1000
	path := filepath.Join(t.TempDir(), "logs", "elida.log")
	w, err := NewRotatingWriter(path, max)
	if err != nil {
		t.Fatal(err)
	}
	line := bytes.Repeat([]byte("x"), 99)
	line = append(line, '\n')
	for written := 0; written < 3*max; written += len(line) {
		if n, writeErr := w.Write(line); writeErr != nil || n != len(line) {
			t.Fatalf("Write = %d, %v", n, writeErr)
		}
	}
	if closeErr := w.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	cur, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("no rotated file: %v", err)
	}
	if cur.Size() > max || old.Size() > max {
		t.Errorf("sizes %d and %d exceed the %d cap", cur.Size(), old.Size(), max)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 2 {
		t.Errorf("want exactly elida.log and elida.log.1, got %d files", len(entries))
	}
}

func TestRotatingWriterAppendsAcrossRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "elida.log")
	for _, s := range []string{"first\n", "second\n"} {
		w, err := NewRotatingWriter(path, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
	}
	got, _ := os.ReadFile(path)
	if string(got) != "first\nsecond\n" {
		t.Errorf("log = %q", got)
	}
}

func TestRotatingWriterOversizedWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "elida.log")
	w, err := NewRotatingWriter(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	big := bytes.Repeat([]byte("y"), 50)
	if n, err := w.Write(big); err != nil || n != len(big) {
		t.Fatalf("a record larger than the cap must still be written whole: %d, %v", n, err)
	}
}
