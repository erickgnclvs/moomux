package terminal

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type fakeExec struct {
	binary string
	args   []string
}

func (f *fakeExec) Command(binary string, args ...string) error {
	f.binary = binary
	f.args = args
	return nil
}

func TestWindowOpenerKittyArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "kitty", args: kittyArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "kitty" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "--title")
	assertContains(t, fe.args, "feat/bar")
	assertContains(t, fe.args, "tmux")
	assertContains(t, fe.args, "attach")
	assertContains(t, fe.args, "-t")
	assertContains(t, fe.args, "=moomux-foo")
}

func TestWindowOpenerTerminalAppReturnsManualAttachHint(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "open", args: terminalAppArgs, exec: fe.Command, manualAttach: true}
	hint, err := w.OpenSession("moomux-foo", "feat/bar")
	if err != nil {
		t.Fatal(err)
	}
	if hint == "" {
		t.Fatal("expected a non-empty manual-attach hint, got none")
	}
}

// openArgs detects a terminal from env and returns the args it would run.
func openArgs(t *testing.T, env map[string]string) []string {
	t.Helper()
	opener, ok := detectEnv(func(key string) string { return env[key] }).(*windowOpener)
	if !ok {
		t.Fatalf("env %v: detected %#v", env, opener)
	}
	fe := &fakeExec{}
	opener.exec = fe.Command
	if _, err := opener.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	return fe.args
}

func TestWindowsTerminalPinsTheDistro(t *testing.T) {
	wt := map[string]string{"WT_SESSION": "x"}
	clientUbuntu := map[string]string{"WT_SESSION": "x", "WSL_DISTRO_NAME": "Ubuntu"}
	// Order matters: wt.exe executes everything after its "--" on the
	// Windows side, so tmux must sit behind wsl.exe, not next to it.
	pinned := []string{"-w", "last", "new-tab", "--title", "feat/bar", "--", "wsl.exe", "-d", "Ubuntu", "-e", "tmux", "attach", "-t", "=moomux-foo"}
	unpinned := []string{"-w", "last", "new-tab", "--title", "feat/bar", "--", "wsl.exe", "-e", "tmux", "attach", "-t", "=moomux-foo"}
	for _, tc := range []struct {
		name, own string
		env       map[string]string
		want      []string
	}{
		// A TUI in a tmux server started by the systemd core has no
		// WSL_DISTRO_NAME; the client in Windows Terminal does.
		{"from the client", "", clientUbuntu, pinned},
		{"from moomux", "Ubuntu", wt, pinned},
		// No -d flag: wsl.exe falls back to the default distro.
		{"unknown", "", wt, unpinned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WSL_DISTRO_NAME", tc.own)
			if got := openArgs(t, tc.env); !slices.Equal(got, tc.want) {
				t.Fatalf("args = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPtyxisOpensTabWithoutGNOMETerminal(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	env := map[string]string{"VTE_VERSION": "8000", "PTYXIS_VERSION": "50"}
	// Flatpak Ptyxis: the variable is set, the command isn't on the host.
	if got := detectEnv(func(key string) string { return env[key] }); got != nil {
		t.Fatalf("no ptyxis command, but detected %#v", got)
	}
	if err := os.WriteFile(filepath.Join(bin, "ptyxis"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// --title arrived in Ptyxis 48; older ones exit on the unknown option.
	for version, want := range map[string][]string{
		"50":    {"--tab", "--title=feat/bar", "--execute", "tmux attach -t '=moomux-foo'"},
		"48.1":  {"--tab", "--title=feat/bar", "--execute", "tmux attach -t '=moomux-foo'"},
		"47.4":  {"--tab", "--execute", "tmux attach -t '=moomux-foo'"},
		"weird": {"--tab", "--execute", "tmux attach -t '=moomux-foo'"},
	} {
		env["PTYXIS_VERSION"] = version
		if got := openArgs(t, env); !slices.Equal(got, want) {
			t.Errorf("Ptyxis %s: args = %q, want %q", version, got, want)
		}
	}
}

func TestWindowOpenerGhosttyArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "ghostty", args: ghosttyArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "ghostty" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "--title=feat/bar")
	assertContains(t, fe.args, "-e")
	assertContains(t, fe.args, "tmux")
	assertContains(t, fe.args, "attach")
	assertContains(t, fe.args, "-t")
	assertContains(t, fe.args, "=moomux-foo")
}

func TestWezTermStartArgsFallback(t *testing.T) {
	args := weztermStartArgs("feat/bar", "moomux-foo")
	assertContains(t, args, "start")
	assertContains(t, args, "--")
	assertContains(t, args, "tmux")
	assertContains(t, args, "moomux-foo")
}

func TestKittyTabArgs(t *testing.T) {
	args := kittyTabArgs("feat/bar", "moomux-foo")
	assertContains(t, args, "@")
	assertContains(t, args, "launch")
	assertContains(t, args, "--type=tab")
	assertContains(t, args, "--tab-title=feat/bar")
	assertContains(t, args, "tmux")
	assertContains(t, args, "attach")
	assertContains(t, args, "-t")
	assertContains(t, args, "moomux-foo")
}

func TestAlacrittyMsgArgs(t *testing.T) {
	args := alacrittyMsgArgs("feat/bar", "moomux-foo")
	assertContains(t, args, "msg")
	assertContains(t, args, "create-window")
	assertContains(t, args, "-T")
	assertContains(t, args, "feat/bar")
	assertContains(t, args, "-e")
	assertContains(t, args, "tmux")
	assertContains(t, args, "moomux-foo")
}

func TestFootArgs(t *testing.T) {
	args := footArgs("feat/bar", "moomux-foo")
	assertContains(t, args, "--title=feat/bar")
	assertContains(t, args, "tmux")
	assertContains(t, args, "attach")
	assertContains(t, args, "-t")
	assertContains(t, args, "moomux-foo")
}

func TestRemoteOpenerUsesRemoteWhenItSucceeds(t *testing.T) {
	remote := &fakeExec{}
	fallback := &fakeExec{}
	r := &remoteOpener{
		binary:   "kitten",
		args:     kittyTabArgs,
		fallback: &windowOpener{binary: "kitty", args: kittyArgs, exec: fallback.Command},
		run:      func(b string, a ...string) error { remote.binary, remote.args = b, a; return nil },
	}
	hint, err := r.OpenSession("moomux-foo", "feat/bar")
	if err != nil {
		t.Fatal(err)
	}
	if hint != "" {
		t.Fatalf("unexpected hint: %q", hint)
	}
	if remote.binary != "kitten" {
		t.Fatalf("remote not invoked, got binary %q", remote.binary)
	}
	assertContains(t, remote.args, "=moomux-foo")
	if fallback.binary != "" {
		t.Fatalf("fallback should not run on remote success, ran %q", fallback.binary)
	}
}

func TestRemoteOpenerFallsBackOnError(t *testing.T) {
	fallback := &fakeExec{}
	r := &remoteOpener{
		binary:   "kitten",
		args:     kittyTabArgs,
		fallback: &windowOpener{binary: "kitty", args: kittyArgs, exec: fallback.Command},
		run:      func(string, ...string) error { return errors.New("remote control disabled") },
	}
	if _, err := r.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fallback.binary != "kitty" {
		t.Fatalf("expected fallback to kitty, got %q", fallback.binary)
	}
	assertContains(t, fallback.args, "=moomux-foo")
}

func TestWindowOpenerAlacrittyArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "alacritty", args: alacrittyArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	assertContains(t, fe.args, "--title")
	assertContains(t, fe.args, "feat/bar")
}

func TestWindowOpenerGnomeTerminalArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "gnome-terminal", args: gnomeTerminalArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "gnome-terminal" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "--tab")
	assertContains(t, fe.args, "--title")
	assertContains(t, fe.args, "feat/bar")
	assertContains(t, fe.args, "--")
	assertContains(t, fe.args, "tmux")
	assertContains(t, fe.args, "attach")
	assertContains(t, fe.args, "-t")
	assertContains(t, fe.args, "=moomux-foo")
}

func TestWindowOpenerKonsoleArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "konsole", args: konsoleArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "konsole" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "--new-tab")
	assertContains(t, fe.args, "--title")
	assertContains(t, fe.args, "feat/bar")
	assertContains(t, fe.args, "-e")
	assertContains(t, fe.args, "tmux")
	assertContains(t, fe.args, "=moomux-foo")
}

func TestWindowOpenerXtermArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "xterm", args: xtermArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "xterm" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "-title")
	assertContains(t, fe.args, "feat/bar")
	assertContains(t, fe.args, "-e")
	assertContains(t, fe.args, "tmux")
	assertContains(t, fe.args, "=moomux-foo")
}

func TestWindowOpenerTilixArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "tilix", args: tilixArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "tilix" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "-e")
	assertContains(t, fe.args, "tmux")
	assertContains(t, fe.args, "=moomux-foo")
}

func TestWindowOpenerCmuxArgs(t *testing.T) {
	fe := &fakeExec{}
	w := &windowOpener{binary: "cmux", args: cmuxArgs, exec: fe.Command}
	if _, err := w.OpenSession("moomux-foo", "feat/bar"); err != nil {
		t.Fatal(err)
	}
	if fe.binary != "cmux" {
		t.Fatalf("wrong binary: %s", fe.binary)
	}
	assertContains(t, fe.args, "new-workspace")
	assertContains(t, fe.args, "--name")
	assertContains(t, fe.args, "feat/bar")
	assertContains(t, fe.args, "--command")
	assertContains(t, fe.args, "tmux attach -t '=moomux-foo'")
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"moomux-foo":  "'moomux-foo'",
		"=moomux-foo": "'=moomux-foo'",
		"o'brien":     `'o'\''brien'`,
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func assertContains(t *testing.T, haystack []string, needle string) {
	t.Helper()
	for _, s := range haystack {
		if s == needle {
			return
		}
	}
	t.Fatalf("args %v missing %q", haystack, needle)
}

func TestEnvWithoutTmux(t *testing.T) {
	in := []string{"PATH=/bin", "TMUX=/tmp/tmux-501/default,123,0", "TMUX_PANE=%5", "HOME=/u"}
	got := envWithoutTmux(in)
	want := []string{"PATH=/bin", "HOME=/u"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v", got)
	}
}
