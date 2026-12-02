// Package terminal detects the running terminal and opens tmux sessions in it.
package terminal

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/erickgnclvs/moomux/internal/wsl"
)

// TerminalOpener opens a tmux session in the detected terminal. The returned
// hint is a non-empty, user-facing instruction when the opener couldn't
// actually attach a terminal for the caller (e.g. no supported terminal was
// detected) but still succeeded in the sense that there's nothing more it
// can do — callers should surface it, not treat it as failure.
type TerminalOpener interface {
	OpenSession(tmuxSession, title string) (hint string, err error)
}

// TabCloser is an optional capability, mirroring TabFinder: implement it on
// a TerminalOpener whose terminal can close a specific addressable tab. Callers type-assert for this
// interface rather than calling it directly, so terminals without the
// capability are unaffected — closing a session's tab is a best-effort
// nicety, not something every terminal needs to support.
//
// CloseTab closes tabID's tab if it still exists; closing an already-gone
// tab is not an error: tabs close independently of the tmux session they
// were attached to.
type TabCloser interface {
	CloseTab(tabID string) error
}

// TabFinder is an optional capability for a terminal that can identify a
// session's tab from the outside rather than from a handle it was given
// (iTerm2 joins tmux's attached-client tty to its own per-session tty;
// kitty and WezTerm ask the terminal which tab holds the tmux session;
// Ghostty returns the id it stored when it opened the tab). It exists for the close path: a caller that
// wants to close a session's tab has to learn which tab that is *before* tmux dies,
// because tmux is half the join, and CloseTab can only be called after.
//
// FindTab returns an empty id, and no error, when there's no such tab.
type TabFinder interface {
	FindTab(tmuxSession string) (tabID string, err error)
}

// Compile-time capability roster: which terminal implements which optional
// interface. Cheap insurance — these are all satisfied by method name, so a
// renamed or re-signatured method would otherwise just silently stop being
// detected by the type assertions in terminalbackend.go.
var (
	_ TabCloser = (*itermClient)(nil)
	_ TabFinder = (*itermClient)(nil)

	_ TabCloser = (*kittyClient)(nil)
	_ TabFinder = (*kittyClient)(nil)

	_ TabCloser = (*weztermClient)(nil)
	_ TabFinder = (*weztermClient)(nil)

	_ TabCloser = (*ghosttyClient)(nil)
	_ TabFinder = (*ghosttyClient)(nil)
)

// Detect returns the best TerminalOpener for the current environment by
// inspecting well-known environment variables.
//
// Inside tmux, moomux's own env is whatever the tmux server snapshotted at
// start — attach from a second emulator and it still names the first one
// (herdr's vars sent Windows Terminal opens into a herdr tab). So when the
// most recently active client's env can be read, that is the env asked,
// and nothing falls back to the stale one.
func Detect() TerminalOpener {
	if os.Getenv("TMUX") != "" {
		if getenv, ok := attachedClientEnv(); ok {
			if o := detectEnv(getenv); o != nil {
				return o
			}
			return fallback()
		}
	}
	if o := detectEnv(os.Getenv); o != nil {
		return o
	}
	return fallback()
}

// detectEnv matches getenv against the terminals moomux knows, or returns
// nil when none of them is recognized.
func detectEnv(getenv func(string) string) TerminalOpener {
	switch {
	// herdr runs inside another emulator, and that outer emulator's vars
	// (KITTY_WINDOW_ID, WT_SESSION, ...) can leak through — the innermost
	// layer is the one a new tab should open in, so it is checked first.
	// HERDR_ENV covers moomux running in tmux inside herdr, where tmux has
	// replaced TERM_PROGRAM with its own name.
	case getenv("TERM_PROGRAM") == "herdr" || getenv("HERDR_ENV") != "":
		return newHerdrClient(getenv, fallback())
	case getenv("TERM_PROGRAM") == "iTerm.app":
		return newITermClient()
	// cmux is Ghostty-based and sets the same GHOSTTY_* vars as vanilla
	// Ghostty, so the bundle ID is the only thing that tells them apart.
	case getenv("__CFBundleIdentifier") == "com.cmuxterm.app":
		return &windowOpener{binary: "cmux", args: cmuxArgs}
	case getenv("KITTY_WINDOW_ID") != "":
		newWindow := &windowOpener{binary: "kitty", args: kittyArgs}
		// With socket remote control we can open a tab in the current OS
		// window instead of spawning a whole new kitty instance. Gated on
		// KITTY_LISTEN_ON: without a socket `kitten @` falls back to
		// tty-based control, which writes escape sequences into the same
		// terminal the TUI is drawing on.
		if getenv("KITTY_LISTEN_ON") != "" {
			return newKittyClient(newWindow)
		}
		return newWindow
	case getenv("TERM_PROGRAM") == "ghostty" || getenv("GHOSTTY_RESOURCES_DIR") != "":
		return ghosttyOpener()
	case getenv("WEZTERM_PANE") != "":
		// WEZTERM_PANE means a wezterm mux server is running, so `cli spawn`
		// can open a tab in the current window; fall back to a fresh
		// process if the server can't be reached (e.g. stale env in tmux).
		return newWeztermClient(&windowOpener{binary: "wezterm", args: weztermStartArgs})
	case getenv("TERM") == "alacritty" || getenv("ALACRITTY_WINDOW_ID") != "":
		newWindow := &windowOpener{binary: "alacritty", args: alacrittyArgs}
		// `alacritty msg create-window` opens a window in the running
		// instance over its IPC socket — much faster than booting a new
		// process. ALACRITTY_SOCKET is exported when the socket exists.
		if getenv("ALACRITTY_SOCKET") != "" {
			return &remoteOpener{binary: "alacritty", args: alacrittyMsgArgs, fallback: newWindow}
		}
		return newWindow
	case getenv("TERM_PROGRAM") == "Apple_Terminal":
		return &windowOpener{binary: "open", args: terminalAppArgs, manualAttach: true}
	case getenv("TILIX_ID") != "":
		return &windowOpener{binary: "tilix", args: tilixArgs}
	case getenv("KONSOLE_VERSION") != "":
		return &windowOpener{binary: "konsole", args: konsoleArgs}
	case getenv("TERM") == "foot":
		return &windowOpener{binary: "foot", args: footArgs}
	case getenv("XTERM_VERSION") != "":
		return &windowOpener{binary: "xterm", args: xtermArgs}
	case getenv("GNOME_TERMINAL_SCREEN") != "" || getenv("GNOME_TERMINAL_SERVICE") != "":
		return &windowOpener{binary: "gnome-terminal", args: gnomeTerminalArgs}
	case getenv("PTYXIS_VERSION") != "" || getenv("VTE_VERSION") != "":
		if v := getenv("PTYXIS_VERSION"); v != "" {
			if o := ptyxisOpener(v); o != nil {
				return o
			}
		}
		// Some other VTE-based terminal (GNOME Console, Flatpak Ptyxis,
		// Xfce Terminal, ...). They all set VTE_VERSION but don't
		// necessarily ship gnome-terminal, so only pick it when it's
		// actually installed; otherwise surface the attach hint instead of
		// exec-ing a missing binary.
		if _, err := exec.LookPath("gnome-terminal"); err == nil {
			return &windowOpener{binary: "gnome-terminal", args: gnomeTerminalArgs}
		}
		return nil
	case getenv("WT_SESSION") != "":
		// The attached client's env is asked first: a TUI in a tmux server
		// started by the systemd core lacks WSL_DISTRO_NAME, but the client
		// running in Windows Terminal has it.
		distro := getenv("WSL_DISTRO_NAME")
		if distro == "" {
			distro = wsl.Distro()
		}
		return &windowOpener{binary: "wt.exe", args: windowsTerminalArgs(distro)}
	default:
		return nil
	}
}

// ptyxisOpener opens tabs with the ptyxis command, or returns nil when it is
// missing: Flatpak Ptyxis sets PTYXIS_VERSION but puts no ptyxis on the
// host PATH. version is PTYXIS_VERSION, or "" when unknown.
func ptyxisOpener(version string) TerminalOpener {
	if _, err := exec.LookPath("ptyxis"); err != nil {
		return nil
	}
	// Ptyxis added --title in 48; older ones reject it as an unknown option
	// and open nothing, so an unknown version gets no title.
	major, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(major)
	return &windowOpener{binary: "ptyxis", args: ptyxisArgs(err == nil && n >= 48)}
}

// LocalClient reports whether a terminal emulator on *this* machine is
// hosting one of the tmux clients attached right now. It exists because
// the env vars that say "you are remote" (SSH_TTY, MOSHI_CLIENT) are
// frozen into moomux's process at pane creation and never move again:
// moomux usually runs inside a long-lived tmux session, so a process
// started during a mosh connection still claims to be remote hours later,
// when the human is sitting at a local window. The attached client's
// ancestry is the answer that updates — or, where ancestry can't see the
// emulator (Windows Terminal under WSL is a Windows process), the client's
// own env: a recognized terminal there and no SSH_TTY/MOSHI_CLIENT.
func LocalClient() bool {
	if os.Getenv("TMUX") == "" {
		return false
	}
	if detectFromProcessTree() != nil {
		return true
	}
	getenv, ok := attachedClientEnv()
	return ok && getenv("SSH_TTY") == "" && getenv("MOSHI_CLIENT") == "" && detectEnv(getenv) != nil
}

// fallback is used when no terminal emulator was identified by env vars. If
// moomux itself is running inside a tmux client (detected via $TMUX), the
// env vars Detect relies on are often gone by now — tmux only snapshots the
// environment once, at server start — so fall back to walking the process
// tree to find the terminal emulator actually hosting this pane.
func fallback() TerminalOpener {
	if os.Getenv("TMUX") != "" {
		if opener := detectFromProcessTree(); opener != nil {
			return opener
		}
	}
	return platformFallback()
}

// ghosttyOpener prefers Ghostty's AppleScript dictionary on macOS, which
// can open a tab in the current window; the `ghostty` binary can only open
// a whole new window, so it stays the fallback (and the only option on
// Linux, where there's no scripting bridge).
func ghosttyOpener() TerminalOpener {
	newWindow := &windowOpener{binary: "ghostty", args: ghosttyArgs}
	if runtime.GOOS == "darwin" {
		return newGhosttyClient(newWindow)
	}
	return newWindow
}
