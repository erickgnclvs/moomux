package browser

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWSLDesktopReceivesTextOnStdin(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "paste")
	t.Setenv("PATH", root)
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	t.Setenv("TEST_OUTPUT", out)
	if err := os.WriteFile(filepath.Join(root, "powershell.exe"), []byte(
		"#!/bin/sh\n/bin/cat > \"$TEST_OUTPUT\"\n",
	), 0o700); err != nil {
		t.Fatal(err)
	}
	const url = "https://example.org/?a=%20&b='test'"
	if err := Open(url); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != url {
		t.Fatalf("helper received %q, want %q (%v)", got, url, err)
	}
}

// With interop off but Windows still on PATH, powershell.exe exists but
// can't run; WSLg's xdg-open should open the link instead.
func TestWSLOpenFallsBackWhenInteropIsOff(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "opened")
	t.Setenv("PATH", root)
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	t.Setenv("DISPLAY", ":0")
	t.Setenv("TEST_OUTPUT", out)
	// No shebang and not ELF: execve fails with ENOEXEC, as a PE file does
	// once WSL's binfmt handler is gone.
	if err := os.WriteFile(filepath.Join(root, "powershell.exe"), []byte("MZ not runnable"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "xdg-open"), []byte(
		"#!/bin/sh\nprintf %s \"$1\" > \"$TEST_OUTPUT\"\n",
	), 0o700); err != nil {
		t.Fatal(err)
	}
	const link = "https://example.org/x"
	if err := Open(link); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if got, err := os.ReadFile(out); err == nil && string(got) == link {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("xdg-open never received the link")
}
