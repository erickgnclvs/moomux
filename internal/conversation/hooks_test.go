package conversation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCaptureHooksPreserveConfigurationAndAreIdempotent(t *testing.T) {
	for _, agent := range []string{"codex", "antigravity"} {
		t.Run(agent, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", "")
			path := filepath.Join(home, ".codex", "hooks.json")
			if agent == "antigravity" {
				path = filepath.Join(home, ".gemini", "config", "hooks.json")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			original := `{"custom":{"enabled":false},"hooks":{"SessionStart":[{"hooks":[{"command":"keep-me"}]}]}}`
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			changed, err := EnsureCaptureHook(agent, home)
			if err != nil || !changed {
				t.Fatalf("install: changed=%v err=%v", changed, err)
			}
			data, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(data), "keep-me") || !strings.Contains(string(data), "MOOMUX_FRESH_EXE") {
				t.Fatalf("lost user configuration or capture hook: %s %v", data, err)
			}
			if changed, err := EnsureCaptureHook(agent, home); err != nil || changed {
				t.Fatalf("repeat install: changed=%v err=%v", changed, err)
			}
		})
	}
}
