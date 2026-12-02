package terminal

import (
	"os"
	"os/exec"
	"strings"
)

// argBuilder builds the full argument list given a title and tmux session name.
type argBuilder func(title, tmuxSession string) []string

type windowOpener struct {
	binary string
	args   argBuilder
	exec   func(binary string, args ...string) error
	// manualAttach is set for openers whose args builder (e.g.
	// terminalAppArgs) can't pass a startup command, so the new window
	// won't auto-attach — OpenSession returns a hint telling the user to
	// attach manually instead of silently leaving them at a bare shell.
	manualAttach bool
}

func (w *windowOpener) OpenSession(tmuxSession, title string) (string, error) {
	// "=" pins tmux's -t to an exact session-name match; a bare name falls
	// back to prefix matching and can attach to the wrong session.
	args := w.args(title, "="+tmuxSession)
	hint := ""
	if w.manualAttach {
		hint = "opened Terminal.app — attach manually: tmux attach -t " + tmuxSession
	}
	if w.exec != nil {
		return hint, w.exec(w.binary, args...)
	}
	cmd := exec.Command(w.binary, args...)
	// When moomux itself runs inside tmux (auto_tmux), the spawned
	// terminal inherits $TMUX and its `tmux attach` refuses with
	// "sessions should be nested with care". Socket-based openers (kitty
	// @, wezterm cli, iTerm AppleScript) run their command in the
	// server's environment and are unaffected — which is why the failure
	// looks intermittent across terminals.
	cmd.Env = envWithoutTmux(os.Environ())
	// The spawned terminal binary otherwise inherits moomux's own cwd, which
	// can be a worktree that's later removed — see execRunner.Run's comment
	// in internal/tmux/tmux.go for why a directory that can vanish should
	// never be handed to a long-lived child as its launch directory.
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	// Reap the child once it exits; without this every opened window/tab
	// leaves a zombie for the lifetime of the long-running TUI process.
	go func() { _ = cmd.Wait() }()
	return hint, nil
}

// envWithoutTmux returns env minus the TMUX/TMUX_PANE variables.
func envWithoutTmux(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func kittyArgs(title, tmuxSession string) []string {
	args := []string{}
	if title != "" {
		args = append(args, "--title", title)
	}
	args = append(args, "--", "tmux", "attach", "-t", tmuxSession)
	return args
}

// ghosttyArgs invokes the ghostty binary directly. Ghostty has no CLI flag
// to open a tab in an existing window
// (https://github.com/ghostty-org/ghostty/issues/12136), and routing
// through `open -a`/`open -na` proved unreliable in practice (either
// silently dropped the launch args on an already-running instance, or forced
// a new window anyway) — so this always opens a new window. On macOS,
// ghosttyClient gets a real tab through Ghostty's AppleScript bridge and
// only falls back here; on Linux this is still all there is.
func ghosttyArgs(title, tmuxSession string) []string {
	args := []string{}
	if title != "" {
		args = append(args, "--title="+title)
	}
	args = append(args, "-e", "tmux", "attach", "-t", tmuxSession)
	return args
}

// weztermStartArgs launches a fresh wezterm process (new window); used as
// the fallback when the mux server can't be reached.
func weztermStartArgs(title, tmuxSession string) []string {
	return []string{"start", "--", "tmux", "attach", "-t", tmuxSession}
}

// kittyTabArgs opens a new tab in the current kitty OS window via socket
// remote control (`kitten @ launch`). Requires allow_remote_control and
// listen_on in kitty.conf — Detect only picks this when KITTY_LISTEN_ON is
// set, and remoteOpener falls back to a new kitty instance on failure.
func kittyTabArgs(title, tmuxSession string) []string {
	args := []string{"@", "launch", "--type=tab"}
	if title != "" {
		args = append(args, "--tab-title="+title)
	}
	args = append(args, "tmux", "attach", "-t", tmuxSession)
	return args
}

// alacrittyMsgArgs opens a new window in the running Alacritty instance over
// its IPC socket. Alacritty has no tabs, but reusing the instance avoids
// booting a whole new process per session.
func alacrittyMsgArgs(title, tmuxSession string) []string {
	args := []string{"msg", "create-window"}
	if title != "" {
		args = append(args, "-T", title)
	}
	args = append(args, "-e", "tmux", "attach", "-t", tmuxSession)
	return args
}

func alacrittyArgs(title, tmuxSession string) []string {
	args := []string{}
	if title != "" {
		args = append(args, "--title", title)
	}
	args = append(args, "-e", "tmux", "attach", "-t", tmuxSession)
	return args
}

// terminalAppArgs opens Terminal.app via `open`. It cannot pass a startup
// command through this mechanism, so the new window will not auto-attach to
// the tmux session. Users will need to run the attach command manually.
func terminalAppArgs(title, tmuxSession string) []string {
	return []string{"-a", "Terminal"}
}

// windowsTerminalArgs opens a new Windows Terminal tab. This opener is only
// ever selected from inside WSL (WT_SESSION reaches the Linux process via
// WSLENV), but wt.exe executes the command after "--" on the *Windows* side,
// where tmux doesn't exist — Windows fails the launch with "the system
// cannot find the file specified". Route it back into the distro through
// wsl.exe, pinning distro (the one moomux runs in) when it is known.
// -e (not wsl.exe's own "--") execs tmux directly: "--" hands the command
// to the user's default shell, and zsh equals-expands the "=" that pins
// the session name, killing the tab with "=moomux-... not found".
func windowsTerminalArgs(distro string) argBuilder {
	return func(title, tmuxSession string) []string {
		// -w last lands the tab in the most recently used window instead of
		// spawning a new one per session; wt creates a window when none exists.
		args := []string{"-w", "last", "new-tab"}
		if title != "" {
			args = append(args, "--title", title)
		}
		args = append(args, "--", "wsl.exe")
		if distro != "" {
			args = append(args, "-d", distro)
		}
		return append(args, "-e", "tmux", "attach", "-t", tmuxSession)
	}
}

// gnomeTerminalArgs opens the session as a new tab in the last-opened
// GNOME Terminal window (--tab); if no window exists yet the server creates
// one.
func gnomeTerminalArgs(title, tmuxSession string) []string {
	args := []string{"--tab"}
	if title != "" {
		args = append(args, "--title", title)
	}
	args = append(args, "--", "tmux", "attach", "-t", tmuxSession)
	return args
}

func ptyxisArgs(withTitle bool) argBuilder {
	return func(title, tmuxSession string) []string {
		args := []string{"--tab"}
		if withTitle && title != "" {
			args = append(args, "--title="+title)
		}
		// --execute takes one shell-quoted command line.
		return append(args, "--execute", "tmux attach -t "+shellQuote(tmuxSession))
	}
}

// konsoleArgs opens the session as a new tab in an existing Konsole window
// (--new-tab); Konsole opens a new window when none exists.
func konsoleArgs(title, tmuxSession string) []string {
	args := []string{"--new-tab"}
	if title != "" {
		args = append(args, "--title", title)
	}
	args = append(args, "-e", "tmux", "attach", "-t", tmuxSession)
	return args
}

func xtermArgs(title, tmuxSession string) []string {
	args := []string{}
	if title != "" {
		args = append(args, "-title", title)
	}
	args = append(args, "-e", "tmux", "attach", "-t", tmuxSession)
	return args
}

func tilixArgs(title, tmuxSession string) []string {
	return []string{"-e", "tmux", "attach", "-t", tmuxSession}
}

// footArgs opens a new foot window; foot treats all trailing non-option
// arguments as the command to run.
func footArgs(title, tmuxSession string) []string {
	args := []string{}
	if title != "" {
		args = append(args, "--title="+title)
	}
	args = append(args, "tmux", "attach", "-t", tmuxSession)
	return args
}

// cmuxArgs opens a new cmux workspace and sends the tmux attach command to
// it, mirroring how the other multiplexer-aware terminals (kitty, wezterm)
// launch straight into the session.
func cmuxArgs(title, tmuxSession string) []string {
	args := []string{"new-workspace", "--focus", "true"}
	if title != "" {
		args = append(args, "--name", title)
	}
	args = append(args, "--command", "tmux attach -t "+shellQuote(tmuxSession))
	return args
}

// shellQuote wraps s in single quotes for a POSIX shell, escaping any
// embedded single quote. Unlike the other openers, cmux's --command hands
// this string to a shell rather than exec'ing argv directly, so tmuxSession
// (currently always moomux-<name>-<hash> or "="+that, never attacker
// input) needs the same defense-in-depth quoting as iterm.go's
// escapeAppleScript.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
