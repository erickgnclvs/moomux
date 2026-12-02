package tui

import (
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestLinuxClipboardImage(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("WSL_DISTRO_NAME", "")
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	imagePath := filepath.Join(root, "image.png")
	f, err := os.Create(imagePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_CLIP_IMAGE", imagePath)
	wayland := filepath.Join(root, "wl-paste")
	writeTool := func(path, script string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeTool(wayland, `test "$*" = "--no-newline --type image/png" && /bin/cat "$TEST_CLIP_IMAGE"`)
	path, err := readClipboardImage()
	if err != nil {
		t.Fatalf("read Wayland clipboard: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeTool(wayland, `printf 'not PNG'`)
	if _, err := readClipboardImage(); err == nil {
		t.Fatal("non-PNG clipboard data was accepted")
	}
	if files, err := filepath.Glob(filepath.Join(root, "moomux-paste-*")); err != nil || len(files) > 0 {
		t.Fatalf("failed paste left files: %v (%v)", files, err)
	}
	t.Setenv("DISPLAY", ":0")
	writeTool(filepath.Join(root, "xclip"), `test "$*" = "-selection clipboard -out -target image/png" && /bin/cat "$TEST_CLIP_IMAGE"`)
	// Under Wayland, XWayland mirrors the clipboard: xclip would only
	// repeat wl-paste's answer.
	if _, err := readClipboardImage(); err == nil {
		t.Fatal("asked xclip under Wayland")
	}
	t.Setenv("WAYLAND_DISPLAY", "")
	if _, err := readClipboardImage(); err != nil {
		t.Fatalf("X11 session: %v", err)
	}
	// Over SSH the paste never reaches these readers: readPromptClipboard,
	// their only caller, stops first.
	t.Setenv("SSH_TTY", "/dev/pts/1")
	if newTestModel(&fakeBackend{}).readPromptClipboard() != nil {
		t.Fatal("SSH read the host clipboard")
	}
}

func TestEmptyWindowsClipboardSkipsTheFallbacks(t *testing.T) {
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	origImage, origWindows := clipboardImage, windowsClipboard
	t.Cleanup(func() { clipboardImage, windowsClipboard = origImage, origWindows })
	windowsClipboard = func() (string, string, error) { return "", "", os.ErrNotExist }
	clipboardImage = func() (string, error) {
		t.Error("an empty Windows clipboard fell through to the Linux readers")
		return "", os.ErrNotExist
	}
	m := newTestModel(&fakeBackend{})
	m.Update(runeKey('n'))
	tabTo(t, m, newFormPromptFocus)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	if msg := cmd().(promptClipboardMsg); msg.fallback != nil {
		t.Fatal("an empty Windows clipboard ran textarea.Paste, which asks PowerShell again")
	}
}

// A failed Windows read (a timeout, say) ends the paste with an error. The
// Linux readers and textarea.Paste would only ask PowerShell again, the last
// with no time limit.
func TestFailedWindowsClipboardSkipsTheFallbacks(t *testing.T) {
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	origImage, origWindows, origPaste := clipboardImage, windowsClipboard, textareaPaste
	t.Cleanup(func() { clipboardImage, windowsClipboard, textareaPaste = origImage, origWindows, origPaste })
	windowsClipboard = func() (string, string, error) { return "", "", errors.New("signal: killed") }
	clipboardImage = func() (string, error) {
		t.Error("a failed Windows read fell through to the Linux readers")
		return "", os.ErrNotExist
	}
	textareaPaste = func() tea.Msg {
		t.Error("a failed Windows read ran textarea.Paste")
		return nil
	}
	m := newTestModel(&fakeBackend{})
	m.Update(runeKey('n'))
	tabTo(t, m, newFormPromptFocus)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	m.Update(cmd())
	if !strings.Contains(m.flash, "signal: killed") || m.promptPastePending {
		t.Fatalf("flash = %q, pending = %v; want the error shown and Ctrl+V usable again", m.flash, m.promptPastePending)
	}
}

// With interop off (powershell.exe missing or not runnable), WSLg's Linux
// clipboard is all there is, so the Linux readers still run.
func TestWindowsClipboardWithInteropOffFallsBack(t *testing.T) {
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	origImage, origWindows := clipboardImage, windowsClipboard
	t.Cleanup(func() { clipboardImage, windowsClipboard = origImage, origWindows })
	windowsClipboard = func() (string, string, error) {
		return "", "", &os.PathError{Op: "fork/exec", Path: "powershell.exe", Err: syscall.ENOEXEC}
	}
	clipboardImage = func() (string, error) { return "/tmp/moomux-paste-wslg.png", nil }
	m := newTestModel(&fakeBackend{})
	m.Update(runeKey('n'))
	tabTo(t, m, newFormPromptFocus)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	if msg := cmd().(promptClipboardMsg); msg.path != "/tmp/moomux-paste-wslg.png" || msg.err != nil {
		t.Fatalf("got %#v, want the Linux reader's image", msg)
	}
}
