package claudehook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureMessageHook(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo done"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := EnsureMessageHook(home); !changed || err != nil {
		t.Fatal(changed, err)
	}
	data, _ := os.ReadFile(path)
	if s := string(data); strings.Count(s, "moomux hook claude mail") != 3 || strings.Count(s, `"asyncRewake": true`) != 3 || !strings.Contains(s, "echo done") || !strings.Contains(s, `"model": "opus"`) {
		t.Fatalf("settings = %s", s)
	}
	// Opening a session also clears the hooks older versions left behind.
	if changed, err := RemoveHooks(home); changed || err != nil {
		t.Fatalf("RemoveHooks took the message hook: %v %v", changed, err)
	}
	if changed, err := EnsureMessageHook(home); changed || err != nil {
		t.Fatal("not idempotent", changed, err)
	}
}
