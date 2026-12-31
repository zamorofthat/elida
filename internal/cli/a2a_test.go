package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestA2ACLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.json")
	if err := os.WriteFile(path, []byte(`{"enabled": false, "unexpected": "private"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args []string
		code int
	}{
		{[]string{"a2a", "--help"}, 0},
		{[]string{"a2a", "discover", "--help"}, 0},
		{[]string{"a2a"}, 2},
		{[]string{"a2a", "check", "--help"}, 0},
		{[]string{"a2a", "audit", "--help"}, 0},
		{[]string{"a2a", "audit", "private.db"}, 2},
		{[]string{"a2a", "check"}, 2},
		{[]string{"a2a", "check", path}, 1},
		{[]string{"a2a", "check", path + ".missing"}, 1},
		{[]string{"a2a", "send", "private"}, 2},
		{[]string{"a2a", "discover", "JSONRPC", "https://private@example.org"}, 1},
		{[]string{"a2a", "discover", "GRPC", "https://example.org"}, 1},
	} {
		var out, diag bytes.Buffer
		handled, rc := Main(test.args, "v1", &out, &diag)
		if !handled || rc != test.code || strings.Contains(out.String()+diag.String(), "private") {
			t.Fatalf("%q: handled=%v exit=%d stdout=%q stderr=%q", test.args, handled, rc, out.String(), diag.String())
		}
		if rc == 0 && !strings.Contains(out.String(), "a2a discover") || rc != 0 && (out.Len() != 0 || diag.Len() == 0) {
			t.Errorf("%q: output %q, diagnostic %q", test.args, out.String(), diag.String())
		}
	}
}
