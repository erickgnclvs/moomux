package wsl

import (
	"os"
	"path/filepath"
	"testing"
)

// A systemd unit's processes, and its tmux server's panes, lack
// WSL_DISTRO_NAME; the kernel still says WSL.
func TestActiveFallsBackToTheKernel(t *testing.T) {
	orig := osRelease
	t.Cleanup(func() { osRelease = orig })
	osRelease = filepath.Join(t.TempDir(), "osrelease")
	t.Setenv("WSL_DISTRO_NAME", "")
	os.Unsetenv("WSL_DISTRO_NAME")
	for release, want := range map[string]bool{
		"6.6.87.2-microsoft-standard-WSL2\n": true,
		"4.4.0-26100-Microsoft\n":            true,
		"6.8.0-49-generic\n":                 false,
	} {
		if err := os.WriteFile(osRelease, []byte(release), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Active(); got != want {
			t.Errorf("kernel %q: Active() = %v", release, got)
		}
	}
	t.Setenv("WSL_DISTRO_NAME", "")
	if err := os.WriteFile(osRelease, []byte("6.6.87.2-microsoft-standard-WSL2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Active() {
		t.Error("an empty WSL_DISTRO_NAME should mean not WSL")
	}
}
