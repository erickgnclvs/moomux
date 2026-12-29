package antigravity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureMessageHook(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"mine":{"Stop":[{"command":"echo done"}]}}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := EnsureMessageHook(home); !changed || err != nil {
		t.Fatal(changed, err)
	}
	once, _ := os.ReadFile(path)
	for _, want := range []string{`"echo done"`, `"PreInvocation"`, `moomux hook antigravity mail`} {
		if !strings.Contains(string(once), want) {
			t.Fatalf("no %s in %s", want, once)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode became %v", fi.Mode().Perm())
	}
	// A user who switches the hook off keeps it off.
	off := `{"moomux-messages":{"enabled":false}}`
	for _, body := range []string{string(once), off, `{"broken`} {
		if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		if changed, _ := EnsureMessageHook(home); changed {
			t.Fatalf("rewrote %s", body)
		}
		if got, _ := os.ReadFile(path); string(got) != body {
			t.Fatalf("%s became %s", body, got)
		}
	}
}
