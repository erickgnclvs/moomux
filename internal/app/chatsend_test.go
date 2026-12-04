package app

import (
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/session"
)

// Screens as Claude Code 2.1.337 draws them, captured with capture-pane -e.
const (
	screenTop    = "⏺ Green.\n\n✻ Brewed for 9s\n\n\x1b[39m───────────────── claude-code-transcript-viewer ─\x1b[0m\n"
	screenBottom = "\x1b[39m──────────────────────────────────────────────────\x1b[0m\n  general [Opus 5.5] ctx:46%\n  ⏵⏵ auto mode on (shift+tab to cycle)\n"
	screenIdle   = screenTop + "\x1b[39m❯ \n" + screenBottom
	screenHint   = screenTop + "\x1b[39m❯ \x1b[2mnow try a multi-select question\x1b[0m\n" + screenBottom
	screenTyped  = screenTop + "\x1b[39m❯ abc\n" + screenBottom
	screenTwo    = screenTop + "\x1b[39m❯ first line\n  second line\n" + screenBottom
	screenAsk    = "❯ Use AskUserQuestion\n─────────────────────────────────────\n ☐ Color\n\nPick a color\n\n❯ 1. Red\n     Red\n  2. Green\n     Green\n  3. Type something.\n─────────────────────────────────────\n  4. Chat about this\n\nEnter to select · ↑/↓ to navigate · Esc to cancel\n───────────────── claude-code-transcript-viewer ─\n"
	screenPerm   = "⏺ Creating an empty test file\n  ⎿  $ touch /tmp/x\n\n─────────────────────────────────────\n Bash command\n Create an empty test file\n\n╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n touch /tmp/x\n╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel · Tab to amend\n───────────────── claude-code-transcript-viewer ─\n"
	screenPlan   = "   1. Create hello.txt\n   2. Verify it\n  ╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n\n  ─────────────────────────────────\n   Would you like to proceed?\n\n   ❯ 1. Yes, and use auto mode\n     2. Yes, manually approve edits\n\n   ctrl+g to edit in Zed\n───────────────── claude-code-transcript-viewer ─\n"
)

func TestPromptBox(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		typed  string
		ok     bool
	}{
		{"empty prompt", screenIdle, "", true},
		{"a dim suggestion is not typed text", screenHint, "", true},
		{"typed text", screenTyped, "abc", true},
		{"typed text over two lines", screenTwo, "first line\nsecond line", true},
		{"a question is open", screenAsk, "", false},
		{"a permission prompt is open", screenPerm, "", false},
		{"a plan waits for approval", screenPlan, "", false},
		{"no screen", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typed, ok := promptBox(tc.screen)
			if typed != tc.typed || ok != tc.ok {
				t.Fatalf("promptBox = %q, %v; want %q, %v", typed, ok, tc.typed, tc.ok)
			}
		})
	}
}

func chatApp(t *testing.T, agent string) (*App, *fakeTmuxRunner, string) {
	t.Helper()
	a, _, tm := newTestApp(t, map[string]config.Project{"demo": {Repo: t.TempDir(), BaseBranch: "main"}})
	id := session.MakeID("demo", "chat")
	if err := a.Store.Put(session.Session{ID: id, Project: "demo", Name: "chat", Agent: agent, TmuxSession: "moomux-chat"}); err != nil {
		t.Fatal(err)
	}
	return a, tm, id
}

const captureStyled = "capture-pane -p -e -t =moomux-chat:^"

func TestSendPromptPastesAndSubmits(t *testing.T) {
	a, tm, id := chatApp(t, "")
	tm.seq = map[string][]string{captureStyled: {screenHint, strings.Replace(screenIdle, "❯ ", "❯ fix the test", 1), screenIdle}}
	if err := a.SendPrompt(id, "fix the test"); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range tm.calls {
		if c[0] == "load-buffer" || c[0] == "paste-buffer" || (c[0] == "send-keys" && c[len(c)-1] == "Enter") {
			got = append(got, strings.Join(c, " "))
		}
	}
	want := []string{"load-buffer fix the test", "paste-buffer", "send-keys -t =moomux-chat:^ Enter"}
	if len(got) < 3 || got[0] != want[0] || !strings.HasPrefix(got[1], want[1]) || got[2] != want[2] {
		t.Fatalf("tmux calls = %q, want %q", got, want)
	}
	if len(got) != 3 {
		t.Fatalf("pressed Enter more than once: %q", got)
	}
}

func TestSendPromptRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, agent, screen, prompt, want string
	}{
		{"a menu is open", "", screenAsk, "hi", "menu"},
		{"the prompt holds typed text", "", screenTyped, "hi", "typed"},
		{"another agent", "codex", screenIdle, "hi", "Claude"},
		{"nothing to send", "", screenIdle, " \n", "nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, id := chatApp(t, tc.agent)
			tm.out[captureStyled] = tc.screen
			err := a.SendPrompt(id, tc.prompt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			for _, c := range tm.calls {
				if c[0] == "load-buffer" || c[0] == "paste-buffer" {
					t.Fatalf("typed into the pane: %q", c)
				}
			}
		})
	}
}

func TestSendKeys(t *testing.T) {
	a, tm, id := chatApp(t, "")
	if err := a.SendKeys(id, []string{"2", "Tab", "Escape"}); err != nil {
		t.Fatal(err)
	}
	last := strings.Join(tm.calls[len(tm.calls)-1], " ")
	if last != "send-keys -t =moomux-chat:^ 2 Tab Escape" {
		t.Fatalf("last tmux call = %q", last)
	}
	for _, keys := range [][]string{{}, {"0"}, {"C-c"}, {"-l"}, {"x"}, {"1", "2", "3", "4", "5", "6", "7", "8", "9"}} {
		n := len(tm.calls)
		if err := a.SendKeys(id, keys); err == nil {
			t.Fatalf("keys %q were sent", keys)
		}
		if len(tm.calls) != n {
			t.Fatalf("keys %q reached tmux", keys)
		}
	}
}
