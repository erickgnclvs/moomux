package tmux

import "testing"

// The agent in a pane is what runs there now, not what the session was
// started with: someone can quit OpenCode and run claude in its pane.
func TestRunningAgent(t *testing.T) {
	for _, tc := range []struct{ cmd, want string }{
		{"opencode", "opencode"},
		{"claude", "claude"},
		{"2.1.339", "claude"}, // a native Claude Code runs as a binary named for its version
		{"codex", "codex"},
		{"codex-aarch64-apple-darwin", "codex"},
		{"agy", "antigravity"},
		{"zsh", ""},
		{"node", ""}, // an npm install of any of them: unknown
		{"", ""},
	} {
		fr := &fakeRunner{out: map[string]string{
			"list-panes -s -t =moomux-a -F #{pane_id} #{@moomux_agent_pane}": "%1 \n%2 1",
			"display-message -p -t %2 #{pane_current_command}":               tc.cmd + "\n",
		}}
		if got := (&Client{Runner: fr}).RunningAgent("moomux-a"); got != tc.want {
			t.Errorf("pane running %q: RunningAgent = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestRunningAgentNoSession(t *testing.T) {
	display := "display-message -p -t =gone:^ #{pane_current_command}"
	fr := &fakeRunner{
		out: map[string]string{display: "opencode"},
		failOn: map[string]bool{
			"list-windows -t =gone -F #{window_id} #{@moomux_agent}":     true,
			"list-panes -s -t =gone -F #{pane_id} #{@moomux_agent_pane}": true,
			display: true,
		},
	}
	if got := (&Client{Runner: fr}).RunningAgent("gone"); got != "" {
		t.Fatalf("RunningAgent = %q for a session tmux can't find, want none", got)
	}
}
