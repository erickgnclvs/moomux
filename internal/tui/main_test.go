package tui

import (
	"os"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// TestMain pins lipgloss's colour profile, and rebuilds the styles derived
// from it, for the whole package. The profile is process-global state that
// lipgloss otherwise detects from the ambient terminal, and styles.go
// pre-renders a handful of strings (iconTicket, the status dots) from
// whatever it was at applyTheme time — so tests asserting on rendered output
// used to depend on the developer's terminal and on which other test had run
// first. Ascii is the baseline because it is what a non-tty run detects;
// tests that need real escape codes set TrueColor themselves.
// It also points config.ClientPath (the front end's own settings file,
// which tui.New reads at construction) at an empty scratch dir, so no test
// picks up — or writes over — the developer's real diff-tool setting.
func TestMain(m *testing.M) {
	lipgloss.SetColorProfile(termenv.Ascii)
	dir, err := os.MkdirTemp("", "moomux-tui-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_CONFIG_HOME", dir)
	// These pick the clipboard and link paths (WSL, SSH, a desktop session).
	// Left set, a run inside WSL or over SSH takes the real path instead of
	// the stubbed one. Tests that need one set it with t.Setenv.
	for _, key := range []string{"SSH_TTY", "MOSHI_CLIENT", "WAYLAND_DISPLAY", "DISPLAY"} {
		os.Unsetenv(key)
	}
	// Empty, not unset: unset, wsl.Active asks the kernel.
	os.Setenv("WSL_DISTRO_NAME", "")
	newSessionDraftPath = func() string { return "" }
	applyTheme("default")
	code := m.Run()
	os.RemoveAll(dir) // os.Exit skips defers
	os.Exit(code)
}
