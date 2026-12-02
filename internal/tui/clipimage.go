package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/wsl"
)

// clipboardImage saves an image on the system clipboard to a temp PNG and
// returns its path, or an error when there is no image (or no way to read
// one). A terminal paste only carries text, so Ctrl+V in the prompt
// tries this first.
var clipboardImage = readClipboardImage

// textareaPaste is the textarea's own clipboard read, the last fallback; a
// var so tests don't read the developer's real clipboard.
var textareaPaste = textarea.Paste

func readClipboardImage() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return readMacClipboardImage(ctx)
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			if path, err := saveClipboardPNG(exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "image/png")); err == nil {
				return path, nil
			}
		}
		// Under Wayland, XWayland keeps the X11 clipboard in step, so xclip
		// would only repeat wl-paste's answer.
		if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") != "" {
			return saveClipboardPNG(exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-out", "-target", "image/png"))
		}
	}
	return "", os.ErrNotExist
}

func readMacClipboardImage(ctx context.Context) (string, error) {
	f, err := os.CreateTemp("", "moomux-paste-*.png")
	if err != nil {
		return "", err
	}
	path := f.Name()
	f.Close()
	script := `on run argv
set f to open for access (POSIX file (item 1 of argv)) with write permission
try
	write (the clipboard as «class PNGf») to f
	close access f
on error e
	close access f
	error e
end try
end run`
	if err := exec.CommandContext(ctx, "osascript", "-e", script, path).Run(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

func saveClipboardPNG(cmd *exec.Cmd) (string, error) {
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return savePNG(out)
}

// savePNG writes data, which must be a PNG, to a temp file and returns its
// path.
func savePNG(data []byte) (string, error) {
	if _, err := png.DecodeConfig(bytes.NewReader(data)); err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "moomux-paste-*.png")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

type promptClipboardMsg struct {
	generation uint64
	path, text string
	fallback   tea.Msg
	err        error
}

func (m *Model) readPromptClipboard() tea.Cmd {
	// Remote (SSH, or the R toggle for mosh), every clipboard reachable from
	// here is the host's, textarea.Paste's included: on WSL it shells out to
	// powershell.exe. The viewer's own paste arrives as terminal input.
	if m.promptPastePending {
		return nil
	}
	if m.isRemote() {
		m.setFlash("info", "paste with your terminal's paste shortcut")
		return nil
	}
	m.promptPastePending = true
	generation, readImage, readWindows, readText := m.newFormGeneration, clipboardImage, windowsClipboard, textareaPaste
	m.setFlash("info", "pasting…")
	return func() tea.Msg {
		result := promptClipboardMsg{generation: generation}
		if wsl.Active() {
			// With interop on, the Windows clipboard is the answer either
			// way: the fallbacks below would only ask PowerShell again, the
			// last with no time limit. An empty clipboard is not an error.
			// With interop off, the Linux readers (WSLg) are all there is.
			path, text, err := readWindows()
			if !wsl.InteropOff(err) {
				result.path, result.text = path, text
				if !errors.Is(err, os.ErrNotExist) {
					result.err = err
				}
				return result
			}
		}
		if path, err := readImage(); err == nil {
			result.path = path
		} else {
			result.fallback = readText()
		}
		return result
	}
}

func (m *Model) applyPromptClipboard(msg promptClipboardMsg) tea.Cmd {
	// The read is over even if another screen now covers the form (What's
	// New, say); a pending flag left set would turn Ctrl+V off for good.
	if msg.generation == m.newFormGeneration {
		m.promptPastePending = false
		if m.flash == "pasting…" {
			m.flash = ""
		}
	}
	if m.mode != ModeNewForm || msg.generation != m.newFormGeneration {
		if msg.path != "" {
			_ = os.Remove(msg.path)
		}
		return nil
	}
	if msg.err != nil {
		_, cmd := m.flashError(fmt.Errorf("paste: %w", msg.err))
		return cmd
	}
	// A read can take seconds on WSL. If the user has moved to another
	// field meanwhile, the paste belongs to neither.
	if !m.promptInput.Focused() {
		if msg.path != "" {
			_ = os.Remove(msg.path)
		}
		return nil
	}
	if msg.path != "" {
		m.insertPromptImage(msg.path)
	} else if msg.text != "" {
		// Windows text arrives as CRLF, and the textarea makes a newline of
		// each \r and each \n.
		m.promptInput.InsertString(strings.ReplaceAll(msg.text, "\r\n", "\n"))
	} else if msg.fallback != nil {
		var cmd tea.Cmd
		m.promptInput, cmd = m.promptInput.Update(msg.fallback)
		return cmd
	}
	return nil
}

func (m *Model) insertPromptImage(path string) {
	// Agents read an image path in a prompt as the image.
	// Space-padded so the path never fuses with neighbouring text.
	sep := " "
	if v := m.promptInput.Value(); v == "" || strings.HasSuffix(v, " ") || strings.HasSuffix(v, "\n") {
		sep = ""
	}
	m.promptInput.InsertString(sep + path + " ")
}

// windowsClipboard reads the Windows clipboard from WSL in one PowerShell
// run, which is slow to start: an image comes back as a temp PNG path,
// anything else as text.
var windowsClipboard = readWindowsClipboard

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

func readWindowsClipboard() (string, string, error) {
	out, err := wsl.PowerShell(`Add-Type -AssemblyName System.Windows.Forms
$stdout = [Console]::OpenStandardOutput()
$image = [Windows.Forms.Clipboard]::GetImage()
if ($null -ne $image) {
  try { $image.Save($stdout, [Drawing.Imaging.ImageFormat]::Png) } finally { $image.Dispose() }
} else {
  $bytes = [Text.UTF8Encoding]::new($false).GetBytes([string](Get-Clipboard -Raw))
  $stdout.Write($bytes, 0, $bytes.Length)
}
$stdout.Flush()`, "")
	if err != nil {
		return "", "", err
	}
	if !bytes.HasPrefix(out, pngMagic) {
		if len(out) == 0 {
			return "", "", os.ErrNotExist
		}
		return "", string(out), nil
	}
	path, err := savePNG(out)
	return path, "", err
}
