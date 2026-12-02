//go:build linux && desktop_smoke

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/session"
)

// Run from the terminal under test in a throwaway desktop account or distro.
// The emulator must enter the same default tmux server as the TUI.
func TestDesktopSessionLifecycle(t *testing.T) {
	switch os.Getenv("MOOMUX_DESKTOP_SMOKE") {
	case "":
		t.Skip("see docs/linux-windows.md for the opt-in desktop test")
	case "wsl":
		if os.Getenv("WT_SESSION") == "" || os.Getenv("WSL_DISTRO_NAME") == "" {
			t.Fatal("run in Windows Terminal inside the WSL distro under test")
		}
	case "ptyxis":
		if os.Getenv("PTYXIS_VERSION") == "" {
			t.Fatal("run in Ptyxis")
		}
	case "gnome-terminal":
		if os.Getenv("GNOME_TERMINAL_SCREEN") == "" && os.Getenv("GNOME_TERMINAL_SERVICE") == "" {
			t.Fatal("run in GNOME Terminal")
		}
	default:
		t.Fatal("set MOOMUX_DESKTOP_SMOKE to wsl, ptyxis or gnome-terminal")
	}
	for _, key := range []string{"TMUX", "TMUX_TMPDIR", "SSH_TTY", "MOSHI_CLIENT"} {
		if os.Getenv(key) != "" {
			t.Fatalf("run from a fresh local terminal without %s", key)
		}
	}
	if out, err := exec.Command("tmux", "list-sessions").CombinedOutput(); err == nil ||
		(!strings.Contains(string(out), "no server running") && !strings.Contains(string(out), "No such file or directory")) {
		t.Fatalf("the smoke test needs an unused default tmux server: %s (%v)", out, err)
	}
	// Isolate the core's files and retain the desktop's D-Bus and WSL
	// interop environment for terminal launch.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("SHELL", "/bin/sh")
	bin := filepath.Join(home, "bin")
	repo := filepath.Join(home, "repo")
	config := filepath.Join(home, ".config", "moomux")
	for _, dir := range []string{bin, config} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexec sleep 600\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := gitwt.Init(repo, "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "config.toml"),
		[]byte("[projects.smoke]\nrepo = \""+repo+"\"\nbase_branch = \"main\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	be := newTerminalBackend(a)
	sess, hint, err := be.CreateSession(session.CreateRequest{
		Project: "smoke", Name: "desktop-smoke", Agent: "claude", OpenTerminal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.KillTmux(sess.ID) })
	target := "=" + sess.TmuxSession
	waitForClient := func(hint string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			out, err := exec.Command("tmux", "list-clients", "-t", target, "-F", "#{client_tty}").Output()
			if err == nil && strings.TrimSpace(string(out)) != "" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("no terminal attached to %s: %s", target, hint)
	}
	waitForClient(hint)
	if err := be.KillTmux(sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("tmux", "has-session", "-t", target).Run(); err == nil {
		t.Fatal("parking left the tmux session running")
	}
	if _, err := os.Stat(sess.WorktreePath); err != nil {
		t.Fatalf("parking removed the worktree: %v", err)
	}
	hint, err = be.OpenSession(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitForClient(hint)
}
