package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRunner struct {
	calls  [][]string
	out    map[string]string
	failOn map[string]bool
}

func (f *fakeRunner) Run(args ...string) (string, error) {
	key := strings.Join(args, " ")
	f.calls = append(f.calls, append([]string(nil), args...))
	if f.failOn[key] {
		return f.out[key], exitErr{code: 1}
	}
	return f.out[key], nil
}

// agentWindowLookup is the one-off "which window is the agent in" query
// agentWindow caches per session (see tmux.go). Tests that assert an exact
// call sequence for a session this client didn't create drop it.
func withoutAgentLookup(calls [][]string) [][]string {
	out := make([][]string, 0, len(calls))
	for _, call := range calls {
		if call[0] != "list-windows" && !(call[0] == "list-panes" && len(call) > 1 && call[1] == "-s") {
			out = append(out, call)
		}
	}
	return out
}

type exitErr struct{ code int }

func (e exitErr) Error() string { return "exit" }
func (e exitErr) ExitCode() int { return e.code }

// TestExecRunnerRespectsRunTimeout replaces "tmux" on PATH with a fake that
// sleeps far longer than runTimeout. Without exec.CommandContext bounding
// the subprocess, execRunner.Run would block for the full sleep instead of
// giving up once the timeout elapses (e.g. an unresponsive tmux server
// hanging the whole app).
func TestExecRunnerRespectsRunTimeout(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	fakeDir := t.TempDir()
	fake := filepath.Join(fakeDir, "tmux")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	old := runTimeout
	runTimeout = 50 * time.Millisecond
	t.Cleanup(func() { runTimeout = old })

	start := time.Now()
	if _, err := (execRunner{}).Run("list-sessions"); err == nil {
		t.Fatal("expected error once runTimeout elapsed")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Run took %v, want to return shortly after runTimeout", elapsed)
	}
}

// TestExecRunnerDirIsStable pins execRunner.Run's cwd to the user's home
// directory rather than letting it inherit moomux's own process cwd. A
// bare `tmux` invocation with no live server spawns one, and that server
// keeps its launch cwd for its entire lifetime as the silent fallback
// target whenever a session's own -c doesn't stick (see PaneCwd's doc
// comment) — if moomux runs from inside one of its own worktrees and that
// worktree is later removed, every future session on the same server
// would fall back into a directory that no longer exists.
func TestExecRunnerDirIsStable(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	fakeDir := t.TempDir()
	fake := filepath.Join(fakeDir, "tmux")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\npwd\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory available")
	}
	wantHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}

	out, err := (execRunner{}).Run("list-sessions")
	if err != nil {
		t.Fatal(err)
	}
	got, err := filepath.EvalSymlinks(strings.TrimSpace(out))
	if err != nil {
		t.Fatal(err)
	}
	if got != wantHome {
		t.Fatalf("tmux ran in %q, want home %q", got, wantHome)
	}
}

// TestExecRunnerPassesUTF8Flag: every tmux read needs -u, or a core without a
// UTF-8 locale gets sanitised output.
func TestExecRunnerPassesUTF8Flag(t *testing.T) {
	fakeDir := t.TempDir()
	fake := filepath.Join(fakeDir, "tmux")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := (execRunner{}).Run("list-sessions")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out); got != "-u list-sessions" {
		t.Fatalf("tmux args = %q, want -u first", got)
	}
}

func TestNewSession(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"list-panes -t =moomux-foo:^ -F #{pane_id}": "%3\n"}}
	c := &Client{Runner: fr}
	if err := c.NewSession("moomux-foo", "/tmp/wt", "claude", "claude", "foo"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"new-session", "-d", "-s", "moomux-foo", "-c", "/tmp/wt", "-n", "foo"},
		{"set-window-option", "-t", "=moomux-foo:^", "automatic-rename", "off"},
		{"set-option", "-t", "=moomux-foo:^", "set-titles", "on"},
		{"set-option", "-t", "=moomux-foo:^", "set-titles-string", "#{window_name}"},
		{"set-option", "-t", "=moomux-foo:^", "mouse", "on"},
		{"list-panes", "-t", "=moomux-foo:^", "-F", "#{pane_id}"},
		{"split-window", "-h", "-t", "=moomux-foo:^", "-c", "/tmp/wt", "-l", "33%"},
		{"select-pane", "-t", "%3"},
		{"set-option", "-p", "-t", "%3", "@moomux_agent_pane", "1"},
		{"send-keys", "-t", "%3", "claude", "Enter"},
	}
	if !reflect.DeepEqual(fr.calls, want) {
		t.Fatalf("calls = %v", fr.calls)
	}
}

func TestNewSessionNoWindowName(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"list-panes -t =moomux-foo:^ -F #{pane_id}": "%3\n"}}
	c := &Client{Runner: fr}
	if err := c.NewSession("moomux-foo", "/tmp/wt", "claude", "claude", ""); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"new-session", "-d", "-s", "moomux-foo", "-c", "/tmp/wt"},
		{"set-option", "-t", "=moomux-foo:^", "mouse", "on"},
		{"list-panes", "-t", "=moomux-foo:^", "-F", "#{pane_id}"},
		{"split-window", "-h", "-t", "=moomux-foo:^", "-c", "/tmp/wt", "-l", "33%"},
		{"select-pane", "-t", "%3"},
		{"set-option", "-p", "-t", "%3", "@moomux_agent_pane", "1"},
		{"send-keys", "-t", "%3", "claude", "Enter"},
	}
	if !reflect.DeepEqual(fr.calls, want) {
		t.Fatalf("calls = %v", fr.calls)
	}
}

func TestNewSessionNoCmd(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"list-panes -t =moomux-foo:^ -F #{pane_id}": "%3\n"}}
	c := &Client{Runner: fr}
	if err := c.NewSession("moomux-foo", "/tmp/wt", "", "", "foo"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"new-session", "-d", "-s", "moomux-foo", "-c", "/tmp/wt", "-n", "foo"},
		{"set-window-option", "-t", "=moomux-foo:^", "automatic-rename", "off"},
		{"set-option", "-t", "=moomux-foo:^", "set-titles", "on"},
		{"set-option", "-t", "=moomux-foo:^", "set-titles-string", "#{window_name}"},
		{"set-option", "-t", "=moomux-foo:^", "mouse", "on"},
		{"list-panes", "-t", "=moomux-foo:^", "-F", "#{pane_id}"},
		{"split-window", "-h", "-t", "=moomux-foo:^", "-c", "/tmp/wt", "-l", "33%"},
		{"select-pane", "-t", "%3"},
		{"set-option", "-p", "-t", "%3", "@moomux_agent_pane", "1"},
	}
	if !reflect.DeepEqual(fr.calls, want) {
		t.Fatalf("calls = %v", fr.calls)
	}
}

func TestHasSessionPresent(t *testing.T) {
	fr := &fakeRunner{}
	c := &Client{Runner: fr}
	ok, err := c.HasSession("moomux-foo")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestHasSessionAbsent(t *testing.T) {
	fr := &fakeRunner{failOn: map[string]bool{"has-session -t =moomux-foo": true}}
	c := &Client{Runner: fr}
	ok, err := c.HasSession("moomux-foo")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestHasSessionAbsentWhenSocketMissing(t *testing.T) {
	key := "has-session -t =moomux-foo"
	fr := &fakeRunner{
		failOn: map[string]bool{key: true},
		out:    map[string]string{key: "error connecting to /private/tmp/tmux-501/default (No such file or directory)\n"},
	}
	c := &Client{Runner: fr}
	ok, err := c.HasSession("moomux-foo")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestHasSessionReturnsConnectionErrors(t *testing.T) {
	key := "has-session -t =moomux-foo"
	fr := &fakeRunner{
		failOn: map[string]bool{key: true},
		out:    map[string]string{key: "error connecting to /tmp/tmux-501/default (Operation not permitted)\n"},
	}
	c := &Client{Runner: fr}
	ok, err := c.HasSession("moomux-foo")
	if err == nil || ok {
		t.Fatalf("ok=%v err=%v, want a connection error", ok, err)
	}
	if !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("err = %v, want tmux diagnostic", err)
	}
}

func TestEnsureEnvRefreshNoopOutsideTmux(t *testing.T) {
	t.Setenv("TMUX", "")
	fr := &fakeRunner{}
	c := &Client{Runner: fr}
	if err := c.EnsureEnvRefresh(); err != nil {
		t.Fatal(err)
	}
	if len(fr.calls) != 0 {
		t.Fatalf("must not touch tmux outside a tmux session; calls = %v", fr.calls)
	}
}

func TestEnsureEnvRefreshAppendsWhenMissing(t *testing.T) {
	t.Setenv("TMUX", "/private/tmp/tmux-501/default,1234,0")
	t.Setenv("MOSHI_CLIENT", "1")
	fr := &fakeRunner{out: map[string]string{
		"show-options -g update-environment": "update-environment[0] SSH_CONNECTION\n",
	}}
	c := &Client{Runner: fr}
	if err := c.EnsureEnvRefresh(); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"show-options", "-g", "update-environment"},
		{"set-option", "-ga", "update-environment", "MOSHI_CLIENT"},
		{"set-environment", "-g", "MOSHI_CLIENT", "1"},
	}
	if !reflect.DeepEqual(fr.calls, want) {
		t.Fatalf("calls = %v", fr.calls)
	}
}

func TestEnsureEnvRefreshSkipsAppendWhenAlreadyPresent(t *testing.T) {
	t.Setenv("TMUX", "/private/tmp/tmux-501/default,1234,0")
	t.Setenv("MOSHI_CLIENT", "1")
	fr := &fakeRunner{out: map[string]string{
		"show-options -g update-environment": "update-environment[0] MOSHI_CLIENT\nupdate-environment[1] SSH_CONNECTION\n",
	}}
	c := &Client{Runner: fr}
	if err := c.EnsureEnvRefresh(); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"show-options", "-g", "update-environment"},
		{"set-environment", "-g", "MOSHI_CLIENT", "1"},
	}
	if !reflect.DeepEqual(fr.calls, want) {
		t.Fatalf("must not re-append when already present; calls = %v", fr.calls)
	}
}

// TestEnsureEnvRefreshSyncsGlobalTable covers the fallback fix: even once
// update-environment lists MOSHI_CLIENT, a brand-new session/window with no
// session-local override falls back to the server's global environment
// table, which update-environment never touches — so EnsureEnvRefresh must
// push this process's own live value there directly on every run.
func TestEnsureEnvRefreshSyncsGlobalTable(t *testing.T) {
	t.Setenv("TMUX", "/private/tmp/tmux-501/default,1234,0")
	t.Setenv("MOSHI_CLIENT", "1")
	fr := &fakeRunner{out: map[string]string{
		"show-options -g update-environment": "update-environment[0] MOSHI_CLIENT\n",
	}}
	c := &Client{Runner: fr}
	if err := c.EnsureEnvRefresh(); err != nil {
		t.Fatal(err)
	}
	last := fr.calls[len(fr.calls)-1]
	want := []string{"set-environment", "-g", "MOSHI_CLIENT", "1"}
	if !reflect.DeepEqual(last, want) {
		t.Fatalf("last call = %v, want %v", last, want)
	}
}

// TestEnsureEnvRefreshUnsetsGlobalWhenNotSet covers a process launched
// without MOSHI_CLIENT (e.g. attaching over plain SSH): the global table
// must be actively cleared, not left holding an old value from a prior
// Moshi connection.
func TestEnsureEnvRefreshUnsetsGlobalWhenNotSet(t *testing.T) {
	t.Setenv("TMUX", "/private/tmp/tmux-501/default,1234,0")
	t.Setenv("MOSHI_CLIENT", "")
	fr := &fakeRunner{out: map[string]string{
		"show-options -g update-environment": "update-environment[0] MOSHI_CLIENT\n",
	}}
	c := &Client{Runner: fr}
	if err := c.EnsureEnvRefresh(); err != nil {
		t.Fatal(err)
	}
	last := fr.calls[len(fr.calls)-1]
	want := []string{"set-environment", "-gu", "MOSHI_CLIENT"}
	if !reflect.DeepEqual(last, want) {
		t.Fatalf("last call = %v, want %v", last, want)
	}
}

func TestPaneCwd(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"list-panes -t =moomux-foo:^ -F #{pane_current_path}": "/tmp/wt\n"}}
	c := &Client{Runner: fr}
	got, err := c.PaneCwd("moomux-foo")
	if err != nil || got != "/tmp/wt" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestCurrentSessionName(t *testing.T) {
	t.Setenv("TMUX", "/tmp/tmux-501/default,1,0")
	t.Setenv("TMUX_PANE", "%7")
	fr := &fakeRunner{out: map[string]string{
		"display-message -p -t %7 #{pane_id} #{session_name}": "%7 moomux-foo-1234\n",
	}}
	c := &Client{Runner: fr}
	got, err := c.CurrentSessionName()
	if err != nil || got != "moomux-foo-1234" {
		t.Fatalf("got %q err %v", got, err)
	}

	for _, pane := range []string{"", "moomux-foo-1234"} {
		t.Setenv("TMUX_PANE", pane)
		fr.calls = nil
		if _, err := c.CurrentSessionName(); err == nil || len(fr.calls) != 0 {
			t.Errorf("pane %q: got calls %v, err %v; want error before calling tmux", pane, fr.calls, err)
		}
	}
}

func TestKillSession(t *testing.T) {
	fr := &fakeRunner{}
	c := &Client{Runner: fr}
	if err := c.KillSession("moomux-foo"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"list-panes", "-s", "-t", "=moomux-foo", "-F", "#{pane_pid}"},
		{"kill-session", "-t", "=moomux-foo"},
	}
	if !reflect.DeepEqual(fr.calls, want) {
		t.Fatalf("got %v, want %v", fr.calls, want)
	}
}

func TestDescendants(t *testing.T) {
	ps := "  1     0\n 10     1\n 11    10\n 12    11\n 13    10\n 20     1\n 21    20\n"
	got := descendants(ps, []int{10})
	slices.Sort(got)
	if want := []int{10, 11, 12, 13}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// The lnav case: a straggler that ignores both SIGHUP and SIGTERM must still
// be gone when reap returns. SIG_IGN survives exec, so sleep inherits it.
func TestReapKillsWhatIgnoresTerm(t *testing.T) {
	defer func(g time.Duration) { reapGrace = g }(reapGrace)
	reapGrace = 200 * time.Millisecond
	cmd := exec.Command("sh", "-c", `trap "" HUP TERM; exec sleep 30`)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	time.Sleep(100 * time.Millisecond) // let the trap land before reap's TERM
	reap([]int{cmd.Process.Pid})
	select {
	case <-done:
	case <-time.After(time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("process survived reap")
	}
}

// loadBufferContentRunner wraps fakeRunner to snapshot the exact content
// staged for a load-buffer call, since PasteText removes its temp file right
// after tmux would have read it — the path itself is unpredictable and not
// what these tests care about.
type loadBufferContentRunner struct {
	*fakeRunner
	staged string
}

func (r *loadBufferContentRunner) Run(args ...string) (string, error) {
	if args[0] == "load-buffer" {
		if data, err := os.ReadFile(args[len(args)-1]); err == nil {
			r.staged = string(data)
		}
	}
	return r.fakeRunner.Run(args...)
}

// TestPasteTextLoadsThenPastesExactBuffer guards the core mechanism: text
// must be staged into tmux's paste buffer via load-buffer and delivered with
// paste-buffer, not typed via send-keys — send-keys submits text as
// individual synthetic keystrokes, so a multi-line prompt's embedded
// newlines would each arrive as their own Enter instead of one atomic block.
func TestPasteTextLoadsThenPastesExactBuffer(t *testing.T) {
	fr := &loadBufferContentRunner{fakeRunner: &fakeRunner{}}
	c := &Client{Runner: fr}
	want := "line one\nline two"
	if err := c.PasteText("moomux-foo", want); err != nil {
		t.Fatal(err)
	}
	if fr.staged != want {
		t.Fatalf("staged content = %q, want %q", fr.staged, want)
	}
	if calls := withoutAgentLookup(fr.calls); len(calls) != 2 || calls[0][0] != "load-buffer" {
		t.Fatalf("calls = %v, want load-buffer then paste-buffer", calls)
	}
	// "=moomux-foo:^" pins paste-buffer to an exact session match; a bare name
	// falls back to prefix matching and could paste into moomux-foo-2 once
	// moomux-foo is gone.
	buffer := fr.calls[0][2]
	want2 := []string{"paste-buffer", "-p", "-d", "-t", "=moomux-foo:^", "-b", buffer}
	if calls := withoutAgentLookup(fr.calls); !reflect.DeepEqual(calls[1], want2) {
		t.Fatalf("second call = %v, want %v", calls[1], want2)
	}
	if _, err := os.ReadFile(fr.calls[0][3]); err == nil {
		t.Fatalf("temp file %q was not cleaned up", fr.calls[0][3])
	}
}

// TestPasteTextPropagatesLoadBufferError guards that a failing load-buffer
// (e.g. no tmux server) is surfaced rather than proceeding to paste-buffer
// with nothing staged.
func TestPasteTextPropagatesLoadBufferError(t *testing.T) {
	r := &alwaysFailRunner{}
	c := &Client{Runner: r}
	if err := c.PasteText("moomux-foo", "hi"); err == nil {
		t.Fatal("expected error")
	}
	if r.calls != 1 {
		t.Fatalf("paste-buffer must not run after load-buffer failed: %d calls", r.calls)
	}
}

// alwaysFailRunner fails every call — used to check that PasteText's
// load-buffer failure short-circuits before it ever attempts paste-buffer.
type alwaysFailRunner struct{ calls int }

func (r *alwaysFailRunner) Run(args ...string) (string, error) {
	r.calls++
	return "", exitErr{code: 1}
}

// TestBracketedPaste checks the flag is read off the exact session's pane and
// only "1" counts as enabled.
func TestBracketedPaste(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want bool
	}{{"1\n", true}, {"0\n", false}, {"", false}} {
		key := "display-message -p -t =moomux-foo:^ #{bracket_paste_flag}"
		r := &fakeRunner{out: map[string]string{key: tc.out}}
		c := &Client{Runner: r}
		got, err := c.BracketedPaste("moomux-foo")
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Fatalf("BracketedPaste(%q) = %v, want %v", tc.out, got, tc.want)
		}
		want := []string{"display-message", "-p", "-t", "=moomux-foo:^", "#{bracket_paste_flag}"}
		if calls := withoutAgentLookup(r.calls); len(calls) != 1 || strings.Join(calls[0], " ") != strings.Join(want, " ") {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
	}
}

// A layout session's agent window is cached as a concrete window id, and
// that window goes away when the agent exits and closes its only pane —
// while the tmux session lives on. A stale id that is never dropped means
// every later capture, rename and paste aims at a dead window forever.
func TestAgentWindowIsReresolvedAfterAFailedCall(t *testing.T) {
	lookup := "list-windows -t =moomux-a -F #{window_id} #{" + agentWindowOption + "}"
	fr := &fakeRunner{
		out:    map[string]string{lookup: "@7 1"},
		failOn: map[string]bool{"capture-pane -p -t @7": true},
	}
	c := &Client{Runner: fr}
	if _, err := c.CapturePane("moomux-a"); err == nil {
		t.Fatal("want the capture against the dead window to fail")
	}
	// The window came back (or the mark moved); the next call must find it.
	fr.out[lookup] = "@9 1"
	fr.failOn = nil
	if _, err := c.CapturePane("moomux-a"); err != nil {
		t.Fatalf("second capture still failed: %v", err)
	}
	var lookups int
	for _, call := range fr.calls {
		if call[0] == "list-windows" {
			lookups++
		}
	}
	if lookups != 2 {
		t.Fatalf("resolved the agent window %d times, want 2 (the stale id was kept)", lookups)
	}
}

func TestActivePaneCwdAsksForTheCurrentWindowsActivePane(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"display-message -p -t =moomux-foo: #{pane_current_path}": "/wt/Sources\n",
	}}
	c := &Client{Runner: fr}
	got, err := c.ActivePaneCwd("moomux-foo")
	if err != nil || got != "/wt/Sources" {
		t.Fatalf("ActivePaneCwd = %q, %v; want /wt/Sources", got, err)
	}
	// One call, and not the agent-window lookup PaneCwd goes through.
	if len(fr.calls) != 1 {
		t.Fatalf("calls = %v", fr.calls)
	}
}

func TestPromptTargetsMarkedAgentPane(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"list-panes -s -t =demo -F #{pane_id} #{@moomux_agent_pane}": "%1 1\n%2 \n",
	}}
	c := &Client{Runner: fr}
	checks := []struct {
		call func() error
		want []string
	}{
		{func() error { _, err := c.CapturePane("demo"); return err }, []string{"capture-pane", "-p", "-t", "%1"}},
		{func() error { _, err := c.BracketedPaste("demo"); return err }, []string{"display-message", "-p", "-t", "%1", "#{bracket_paste_flag}"}},
		{func() error { return c.PasteText("demo", "hello") }, []string{"paste-buffer", "-p", "-d", "-t", "%1"}},
		{func() error { return c.PressEnter("demo") }, []string{"send-keys", "-t", "%1", "Enter"}},
	}
	for _, check := range checks {
		if err := check.call(); err != nil {
			t.Fatal(err)
		}
		got := fr.calls[len(fr.calls)-1]
		if got[0] == "paste-buffer" {
			got = got[:len(got)-2]
		}
		if !reflect.DeepEqual(got, check.want) {
			t.Errorf("command = %v, want %v", got, check.want)
		}
	}
}

// interleavedPasteRunner models tmux's shared buffer stack. A second client
// loads its buffer before the first client pastes. Both clients then paste.
type interleavedPasteRunner struct {
	mu           sync.Mutex
	buffers      map[string]string
	stack        []string
	received     map[string]string
	firstLoaded  chan struct{}
	secondLoaded chan struct{}
	firstPasted  chan struct{}
	failPaste    bool
}

func (r *interleavedPasteRunner) Run(args ...string) (string, error) {
	option := func(flag string) string {
		for i := 1; i+1 < len(args); i++ {
			if args[i] == flag {
				return args[i+1]
			}
		}
		return ""
	}
	switch args[0] {
	case "load-buffer":
		data, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return "", err
		}
		if r.firstLoaded != nil && string(data) == "second prompt" {
			select {
			case <-r.firstLoaded:
			case <-time.After(5 * time.Second):
				return "", fmt.Errorf("first load timed out")
			}
		}
		r.mu.Lock()
		name := option("-b")
		if name == "" {
			name = fmt.Sprintf("buffer%d", len(r.stack))
		}
		r.buffers[name] = string(data)
		r.stack = append(r.stack, name)
		r.mu.Unlock()
		if r.secondLoaded != nil {
			if string(data) == "first prompt" {
				close(r.firstLoaded)
				select {
				case <-r.secondLoaded:
				case <-time.After(5 * time.Second):
					return "", fmt.Errorf("second load timed out")
				}
			} else {
				close(r.secondLoaded)
				select {
				case <-r.firstPasted:
				case <-time.After(5 * time.Second):
					return "", fmt.Errorf("first paste timed out")
				}
			}
		}
	case "paste-buffer":
		r.mu.Lock()
		defer r.mu.Unlock()
		if option("-t") == "=first:^" && r.firstPasted != nil {
			defer close(r.firstPasted)
		}
		if r.failPaste {
			return "", exitErr{code: 1}
		}
		name := option("-b")
		if name == "" {
			name = r.stack[len(r.stack)-1]
		}
		content, ok := r.buffers[name]
		if !ok {
			return "", exitErr{code: 1}
		}
		r.received[option("-t")] = content
		delete(r.buffers, name)
		for i, entry := range r.stack {
			if entry == name {
				r.stack = append(r.stack[:i], r.stack[i+1:]...)
				break
			}
		}
	case "delete-buffer":
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.buffers, option("-b"))
	}
	return "", nil
}

func TestPasteTextKeepsInterleavedPromptsSeparate(t *testing.T) {
	r := &interleavedPasteRunner{buffers: map[string]string{}, received: map[string]string{}, firstLoaded: make(chan struct{}), secondLoaded: make(chan struct{}), firstPasted: make(chan struct{})}
	first, second := &Client{Runner: r}, &Client{Runner: r}
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.PasteText("first", "first prompt") }()
	secondErr := second.PasteText("second", "second prompt")
	firstErr := <-firstDone
	if firstErr != nil || secondErr != nil {
		t.Fatalf("paste errors: first=%v, second=%v", firstErr, secondErr)
	}
	for target, want := range map[string]string{"=first:^": "first prompt", "=second:^": "second prompt"} {
		if got := r.received[target]; got != want {
			t.Errorf("%s received %q, want %q", target, got, want)
		}
	}
	if len(r.buffers) != 0 {
		t.Fatalf("prompt buffers left behind: %v", r.buffers)
	}
}

func TestPasteTextCleansBufferAfterPasteFailure(t *testing.T) {
	r := &interleavedPasteRunner{buffers: map[string]string{}, failPaste: true}
	c := &Client{Runner: r}
	if err := c.PasteText("first", "private prompt"); err == nil {
		t.Fatal("expected paste error")
	}
	if len(r.buffers) != 0 {
		t.Fatalf("prompt buffers left behind: %v", r.buffers)
	}
}

// TestExecRunnerPassesDashU puts a fake tmux on PATH that records its argv.
// Every read goes through execRunner, and a core with no UTF-8 locale
// (launchd, brew services) gets sanitised output, such as non-ASCII pane
// paths as "_", from any call that omits -u.
func TestExecRunnerPassesDashU(t *testing.T) {
	fakeDir := t.TempDir()
	argvFile := filepath.Join(fakeDir, "argv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argvFile + "\n"
	if err := os.WriteFile(filepath.Join(fakeDir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, args := range [][]string{
		{"list-panes", "-a"},
		{"display-message", "-p", "#{pane_current_path}"},
		{"capture-pane", "-p", "-t", "%1"},
	} {
		if _, err := (execRunner{}).Run(args...); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(argvFile)
		if err != nil {
			t.Fatal(err)
		}
		want := strings.Join(append([]string{"-u"}, args...), "\n") + "\n"
		if string(b) != want {
			t.Errorf("tmux argv = %q, want %q", b, want)
		}
	}
}

// Only new-session can start a server, so only it runs in ServerScope, and
// only while no server is up; every other call goes straight to tmux.
func TestServerScopeWrapsOnlyNewSession(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	t.Setenv("PATH", bin)
	t.Setenv("TEST_LOG", log)
	for name, body := range map[string]string{
		"scope": "#!/bin/sh\necho \"scope $*\" >> \"$TEST_LOG\"\nshift\nexec \"$@\"\n",
		// list-sessions fails, as with no server, unless TEST_SERVER_UP.
		"tmux": "#!/bin/sh\nif [ \"$2\" = list-sessions ]; then [ -n \"$TEST_SERVER_UP\" ]; exit; fi\necho \"tmux $*\" >> \"$TEST_LOG\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	orig := ServerScope
	t.Cleanup(func() { ServerScope = orig })
	ServerScope = []string{"scope", "--user"}
	run := func(args ...string) {
		t.Helper()
		if _, err := ExecRunner().Run(args...); err != nil {
			t.Fatal(err)
		}
	}
	run("new-session", "-d", "-s", "x")
	run("has-session", "-t", "=x")
	t.Setenv("TEST_SERVER_UP", "1")
	run("new-session", "-d", "-s", "y")
	got, _ := os.ReadFile(log)
	want := "scope --user tmux -u new-session -d -s x\n" +
		"tmux -u new-session -d -s x\n" +
		"tmux -u has-session -t =x\n" +
		"tmux -u new-session -d -s y\n"
	if string(got) != want {
		t.Fatalf("calls:\n%s\nwant:\n%s", got, want)
	}
}
