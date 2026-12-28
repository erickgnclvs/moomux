package tmux

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/erickgnclvs/moomux/internal/watcher"
)

func TestTerminalReportsDisplayedPrompts(t *testing.T) {
	osc := func(s string) string { return "\x1b]7501;" + s + "\x1b\\" }
	stream := strings.Join([]string{
		osc("state=clear"), osc("state=working:app=codex"),
		"Should I continue?", "\x1b]0;approval requested\x07",
		osc("state=blocked:app=codex:kind=other"), osc("state=blocked:app=other:kind=permission"), osc("state=working:app=codex"),
		osc("state=blocked:app=codex:kind=permission"), osc("state=working:app=codex"),
		osc("state=blocked:app=codex:kind=question"), osc("state=idle:app=codex"),
		osc("state=blocked:app=codex:kind=auth"), osc("state=clear"),
		osc("state=done:app=codex"),
	}, "")
	var states []watcher.State
	err := readTerminalState(iotest.OneByteReader(strings.NewReader(stream)), "codex", func(st watcher.State) error {
		states = append(states, st)
		return nil
	})
	want := []watcher.State{watcher.Working, watcher.NeedsInput, watcher.Working, watcher.NeedsInput, watcher.Done, watcher.NeedsInput, watcher.Done}
	if err != nil || !slices.Equal(states, want) {
		t.Fatalf("read terminal: %v, %v; want %v", states, err, want)
	}
}

func TestOpenCodeRootStatus(t *testing.T) {
	// The full TUI writes root and tab records to the same stream.
	records := []string{"?", "state=clear", "state=idle:app=opencode",
		"state=working:app=opencode:title=" + strings.Repeat("A", 200),
		"state=blocked:id=ses_tab:app=opencode:kind=permission",
		"state=blocked:app=opencode:kind=permission:message=UGVybWlzc2lvbg==",
		"state=clear:id=ses_tab", "state=working:app=opencode", "state=blocked:app=opencode:kind=question",
		"state=working:app=codex", "state=idle:app=opencode"}
	var stream strings.Builder
	for _, r := range records {
		stream.WriteString("\x1b]7501;" + r + "\x1b\\")
	}
	var got []watcher.State
	err := readTerminalState(iotest.OneByteReader(strings.NewReader(stream.String())), "opencode", func(s watcher.State) error { got = append(got, s); return nil })
	want := []watcher.State{watcher.Done, watcher.Working, watcher.NeedsInput, watcher.Working, watcher.NeedsInput, watcher.Done}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v (%v), want %v", got, err, want)
	}
}

func TestAntigravityTerminalState(t *testing.T) {
	if !ReportsTerminalState("antigravity") {
		t.Fatal("ReportsTerminalState(\"antigravity\") = false, want true")
	}
	records := []string{
		"state=clear",
		"state=blocked:kind=auth:app=antigravity:msg=U2lnbiBpbiByZXF1aXJlZA==",
		"state=working:app=antigravity:title=Rml4IGJ1Zw==",
		"state=blocked:id=subagent:app=antigravity:kind=permission",
		"state=blocked:app=antigravity:kind=permission:msg=QXBwbHkgcGF0Y2g=",
		"state=working:app=antigravity",
		"state=blocked:app=antigravity:kind=question",
		"state=idle:app=antigravity",
		"state=working:app=codex",
		"state=working:app=antigravity",
		"state=error:app=antigravity",
		"state=done:app=antigravity",
	}
	var stream strings.Builder
	for _, r := range records {
		stream.WriteString("\x1b]7501;" + r + "\x07")
	}
	var got []watcher.State
	err := readTerminalState(iotest.OneByteReader(strings.NewReader(stream.String())), "antigravity", func(s watcher.State) error {
		got = append(got, s)
		return nil
	})
	want := []watcher.State{
		watcher.NeedsInput,
		watcher.Working,
		watcher.NeedsInput,
		watcher.Working,
		watcher.NeedsInput,
		watcher.Done,
		watcher.Working,
		watcher.Done,
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v (%v), want %v", got, err, want)
	}
}

// The pipe outlives the agent. Quit OpenCode, start Claude Code in the same
// pane, and OpenCode's last "done" must not stand in for Claude's state.
func TestSessionStatesDropsReportOnceItsCommandLeaves(t *testing.T) {
	const cmd = "list-panes -a -F #{session_name}\t#{pane_pipe_pid}\t#{?pane_pipe,#{@moomux_codex_state},}\t#{pane_current_command}"
	c := &Client{Runner: &fakeRunner{out: map[string]string{cmd: strings.Join([]string{
		"same\t7\t7:working:opencode\topencode",
		"replaced\t7\t7:done:opencode\t2.1.326",
		"legacy\t7\t7:done\topencode",
	}, "\n")}}}
	want := map[string]string{"same": "working", "replaced": "", "legacy": ""}
	if got := c.SessionStates(); !maps.Equal(got, want) {
		t.Fatalf("SessionStates() = %v, want %v", got, want)
	}
}

func TestSessionStatesDistinguishesFailedReadFromNoServer(t *testing.T) {
	const cmd = "list-panes -a -F #{session_name}\t#{pane_pipe_pid}\t#{?pane_pipe,#{@moomux_codex_state},}\t#{pane_current_command}"
	// When the server has gone away, callers must drop parked sessions.
	// Losing a single poll of a live server should preserve their state.
	c := &Client{Runner: &fakeRunner{out: map[string]string{cmd: "no server running on /tmp/test"}, failOn: map[string]bool{cmd: true}}}
	if got := c.SessionStates(); got == nil || len(got) != 0 {
		t.Fatalf("no server: got %v, want an empty snapshot", got)
	}
	c.Runner = plainErrRunner{}
	if got := c.SessionStates(); got != nil {
		t.Fatalf("transient failure: got %v, want nil", got)
	}
}
