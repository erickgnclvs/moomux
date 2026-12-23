package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstallAgentSupportInstallsUsageSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	invocation := filepath.Join(home, "invocations")
	t.Setenv("INVOCATIONS", invocation)
	shim := `#!/bin/sh
printf '%s\n' "$*" >> "$INVOCATIONS"
`
	if err := os.WriteFile(filepath.Join(bin, "agent-usage"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, agent := range []string{"claude", "codex", "opencode", "antigravity"} {
		installAgentSupport(agent)
	}
	got, err := os.ReadFile(invocation)
	if err != nil {
		t.Fatal(err)
	}
	want := "skill install claude\nskill install codex\nskill install opencode\n"
	if string(got) != want {
		t.Fatalf("agent-usage calls = %q, want %q", got, want)
	}
}
