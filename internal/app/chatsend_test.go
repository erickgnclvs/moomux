package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/conversation"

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
	// Shell mode, after a leading "!": the box's marker is "!" and a no-break space.
	screenShell    = screenTop + "!\u00a0\x1b[2m\x1b[39mTry \"refactor chat-view.js\"\x1b[0m\n" + screenBottom
	screenShellCmd = screenTop + "!\u00a0\x1b[39mecho hi\n" + screenBottom
	screenAsk      = "❯ Use AskUserQuestion\n─────────────────────────────────────\n ☐ Color\n\nPick a color\n\n❯ 1. Red\n     Red\n  2. Green\n     Green\n  3. Type something.\n─────────────────────────────────────\n  4. Chat about this\n\nEnter to select · ↑/↓ to navigate · Esc to cancel\n───────────────── claude-code-transcript-viewer ─\n"
	screenPerm     = "⏺ Creating an empty test file\n  ⎿  $ touch /tmp/x\n\n─────────────────────────────────────\n Bash command\n Create an empty test file\n\n╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n touch /tmp/x\n╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel · Tab to amend\n───────────────── claude-code-transcript-viewer ─\n"
	screenPlan     = "   1. Create hello.txt\n   2. Verify it\n  ╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n\n  ─────────────────────────────────\n   Would you like to proceed?\n\n   ❯ 1. Yes, and use auto mode\n     2. Yes, manually approve edits\n\n   ctrl+g to edit in Zed\n───────────────── claude-code-transcript-viewer ─\n"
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
		// The "!" is part of what was typed: an empty shell box is not empty.
		{"shell mode with no command", screenShell, "!", true},
		{"shell mode with a command", screenShellCmd, "!echo hi", true},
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

const (
	captureStyled = "capture-pane -p -e -t =moomux-chat:^"
	paneCommand   = "display-message -p -t =moomux-chat:^ #{pane_current_command}"
)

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

// A "!" message switches Claude Code's box to shell mode as it is pasted;
// the box is still the input box, so the command is submitted.
func TestSendPromptRunsAShellCommand(t *testing.T) {
	a, tm, id := chatApp(t, "")
	tm.seq = map[string][]string{captureStyled: {screenIdle, screenShellCmd, screenIdle}}
	if err := a.SendPrompt(id, "!echo hi"); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range tm.calls {
		if c[0] == "send-keys" && c[len(c)-1] == "Enter" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("pressed Enter %d times, want 1: %q", n, tm.calls)
	}
}

// A box already in shell mode holds a typed "!": pasting would run "!!cmd".
func TestSendPromptRefusesAShellModeBox(t *testing.T) {
	a, tm, id := chatApp(t, "")
	tm.seq = map[string][]string{captureStyled: {screenShell}}
	err := a.SendPrompt(id, "!echo hi")
	if err == nil || !strings.Contains(err.Error(), "typed text") {
		t.Fatalf("err = %v, want it to mention typed text", err)
	}
	if enterIndex(tm.calls) >= 0 {
		t.Fatalf("pressed Enter: %q", tm.calls)
	}
}

type chatTestRunnerFunc func(args ...string) (string, error)

func (f chatTestRunnerFunc) Run(args ...string) (string, error) {
	return f(args...)
}

func TestSendPromptTransportFailure(t *testing.T) {
	transportErr := errors.New("lost tmux response")
	for _, tc := range []struct {
		name             string
		failCapture      int
		failEnter        bool
		wantUnconfirmed  bool
		captures, enters int
	}{
		{name: "capture before Enter", failCapture: 2, captures: 2},
		{name: "Enter", failEnter: true, wantUnconfirmed: true, captures: 2, enters: 1},
		{name: "capture after Enter", failCapture: 3, wantUnconfirmed: true, captures: 3, enters: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, id := chatApp(t, "")
			typed := strings.Replace(screenIdle, "❯ ", "❯ fix the test", 1)
			tm.seq = map[string][]string{captureStyled: {screenIdle, typed, screenIdle}}
			captures, enters := 0, 0
			a.Tmux.Runner = chatTestRunnerFunc(func(args ...string) (string, error) {
				out, err := tm.Run(args...)
				switch strings.Join(args, " ") {
				case captureStyled:
					captures++
					if captures == tc.failCapture {
						return "", transportErr
					}
				case "send-keys -t =moomux-chat:^ Enter":
					enters++
					if tc.failEnter && enters == 1 {
						return "", transportErr
					}
				}
				return out, err
			})
			err := a.SendPrompt(id, "fix the test")
			if !errors.Is(err, transportErr) || errors.Is(err, chat.ErrPromptUnconfirmed) != tc.wantUnconfirmed {
				t.Errorf("SendPrompt = %v, want transport error (unconfirmed = %t)", err, tc.wantUnconfirmed)
			}
			if captures != tc.captures || enters != tc.enters {
				t.Errorf("got %d captures and %d Enter commands, want %d and %d", captures, enters, tc.captures, tc.enters)
			}
		})
	}
}

func TestSendPromptReportsUnchangedPrompt(t *testing.T) {
	a, tm, id := chatApp(t, "")
	typed := strings.Replace(screenIdle, "❯ ", "❯ fix the test", 1)
	tm.seq = map[string][]string{captureStyled: {screenIdle, typed}}
	err := a.SendPrompt(id, "fix the test")
	if err == nil || errors.Is(err, chat.ErrPromptUnconfirmed) || !strings.Contains(err.Error(), "didn't send") {
		t.Fatalf("SendPrompt = %v, want a known submission failure", err)
	}
}

func TestSendPromptRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, agent, running, screen, prompt, want string
	}{
		{"a menu is open", "", "", screenAsk, "hi", "menu"},
		{"the prompt holds typed text", "", "", screenTyped, "hi", "typed"},
		{"another agent", "codex", "", screenIdle, "hi", "Claude"},
		{"another agent replaced Claude in the pane", "", "opencode", screenIdle, "hi", "opencode is running"},
		{"nothing to send", "", "", screenIdle, " \n", "nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, id := chatApp(t, tc.agent)
			tm.out[captureStyled] = tc.screen
			tm.out[paneCommand] = tc.running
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

// Claude run in the pane of a session started with another agent: the chat
// shows its conversation, so it sends to it too.
func TestSendPromptToClaudeStartedInAnotherAgentsSession(t *testing.T) {
	a, tm, id := chatApp(t, "opencode")
	tm.out[paneCommand] = "2.1.339"
	tm.seq = map[string][]string{captureStyled: {screenIdle, strings.Replace(screenIdle, "❯ ", "❯ hi", 1), screenIdle}}
	if err := a.SendPrompt(id, "hi"); err != nil {
		t.Fatal(err)
	}
}

func TestSendKeys(t *testing.T) {
	a, tm, id := chatApp(t, "")
	tm.out[captureStyled] = screenAsk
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

func enterIndex(calls [][]string) int {
	for i, c := range calls {
		if c[0] == "send-keys" && c[len(c)-1] == "Enter" {
			return i
		}
	}
	return -1
}

// A menu that opens after the paste must not get the Enter: it would pick
// the menu's focused option, such as a permission prompt's "1. Yes".
func TestSendPromptNeverPressesEnterIntoAMenu(t *testing.T) {
	a, tm, id := chatApp(t, "")
	tm.seq = map[string][]string{captureStyled: {screenIdle, screenPerm}}
	err := a.SendPrompt(id, "fix the test")
	if err == nil || !strings.Contains(err.Error(), "menu") {
		t.Fatalf("err = %v, want it to mention the menu", err)
	}
	if enterIndex(tm.calls) >= 0 {
		t.Fatalf("pressed Enter into the menu: %q", tm.calls)
	}
}

// Enter waits until the pasted text shows in the box.
func TestSendPromptWaitsForThePasteBeforeEnter(t *testing.T) {
	a, tm, id := chatApp(t, "")
	typed := strings.Replace(screenIdle, "❯ ", "❯ fix the test", 1)
	tm.seq = map[string][]string{captureStyled: {screenIdle, screenIdle, typed, screenIdle}}
	if err := a.SendPrompt(id, "fix the test"); err != nil {
		t.Fatal(err)
	}
	at, captures := enterIndex(tm.calls), 0
	for _, c := range tm.calls[:max(at, 0)] {
		if strings.Join(c, " ") == captureStyled {
			captures++
		}
	}
	if at < 0 || captures != 3 {
		t.Fatalf("Enter at call %d after %d captures, want after 3 (the third shows the text)", at, captures)
	}
}

// Keys go to a menu only: with the input box showing, a digit would type
// into it and Escape would stop Claude's turn.
func TestSendKeysNeedsAMenuOnScreen(t *testing.T) {
	for _, screen := range []string{screenIdle, screenTyped, "", "Starting Claude…", "user@host $ ", "❯ Next", "❯ Submit", "1. Details\n❯ Submit"} {
		a, tm, id := chatApp(t, "")
		tm.out[captureStyled] = screen
		err := a.SendKeys(id, []string{"Escape"})
		if err == nil || !strings.Contains(err.Error(), "menu") {
			t.Errorf("screen %q: err = %v, want it to mention the menu", screen, err)
		}
		for _, c := range tm.calls {
			if c[0] == "send-keys" {
				t.Errorf("screen %q: pressed keys with no menu open: %q", screen, c)
			}
		}
	}
}

func TestSendKeysRecognizesMenuCursors(t *testing.T) {
	const next = "  1. [✔] Red\n  2. [ ] Green\n❯    Next\n\nEnter to confirm · Esc to cancel\n"
	const submit = "    1. [ ] Cat\n    2. [ ] Dog\n    3. [✔] Red fox\n  ❯    Submit\n\n  ↑/↓ to navigate · enter to confirm · esc to cancel\n"
	for _, screen := range []string{screenPerm, screenPlan, next, submit, "\x1b[32m❯ 1. Yes\x1b[0m\n  2. No"} {
		a, tm, id := chatApp(t, "")
		tm.out[captureStyled] = screen
		if err := a.SendKeys(id, []string{"Enter"}); err != nil || enterIndex(tm.calls) < 0 {
			t.Errorf("screen %q: Enter did not reach the menu: %v", screen, err)
		}
	}
}

// The question above with Claude Code's cursor moved onto its typed option,
// and then with the answer typed there.
var (
	screenField  = strings.Replace(strings.Replace(screenAsk, "❯ 1. Red", "  1. Red", 1), "  3. Type something.", "❯ 3. Type something.", 1)
	screenFilled = strings.Replace(screenField, "❯ 3. Type something.", "❯ 3. 2 days", 1)
)

func TestSendTextTypesIntoTheFieldThenPressesEnter(t *testing.T) {
	a, tm, id := chatApp(t, "")
	tm.seq = map[string][]string{captureStyled: {screenField, screenField, screenFilled}}
	if err := a.SendText(id, "3", " 2 days "); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range tm.calls {
		if c[0] == "send-keys" {
			got = append(got, strings.Join(c, " "))
		}
	}
	want := []string{"send-keys -t =moomux-chat:^ -l -- 2 days", "send-keys -t =moomux-chat:^ Enter"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("send-keys = %q, want %q", got, want)
	}
}

// The text goes only into the empty typed option the cursor is on: anywhere
// else its digits would pick options.
func TestSendTextRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, screen, key, text string
	}{
		{"the cursor is on another option", screenAsk, "3", "2 days"},
		{"the cursor's option takes no text", screenField, "1", "2 days"},
		{"the option already holds text", screenFilled, "3", "2 days"},
		{"no menu is open", screenIdle, "3", "2 days"},
		{"a key that is no option", screenField, "Enter", "2 days"},
		{"a newline would press Enter early", screenField, "3", "2\ndays"},
		{"nothing to send", screenField, "3", "  "},
		{"too long", screenField, "3", strings.Repeat("a", 1001)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, id := chatApp(t, "")
			tm.out[captureStyled] = tc.screen
			if err := a.SendText(id, tc.key, tc.text); err == nil {
				t.Fatal("sent")
			}
			for _, c := range tm.calls {
				if c[0] == "send-keys" {
					t.Fatalf("typed into the pane: %q", c)
				}
			}
		})
	}
}

// Enter goes only to the field showing the answer: a menu that replaced it
// would take Enter as a pick of its focused option.
func TestSendTextNeverPressesEnterIntoAnotherMenu(t *testing.T) {
	for _, replacement := range []string{screenPerm, "Proceed?\n  1. Yes\n  2. No\n❯ 3. Always allow"} {
		a, tm, id := chatApp(t, "")
		tm.seq = map[string][]string{captureStyled: {screenField, replacement}}
		if err := a.SendText(id, "3", "2 days"); err == nil || enterIndex(tm.calls) >= 0 {
			t.Errorf("replacement %q: err = %v, calls = %q", replacement, err, tm.calls)
		}
	}
}

func TestSendTextWaitsForWholeAnswerInMultiSelect(t *testing.T) {
	field := func(label string) string { return strings.Replace(screenField, "Type something.", label, 1) }
	a, tm, id := chatApp(t, "")
	tm.seq = map[string][]string{captureStyled: {field("[ ] Type something else"), field("[✔] 2"), field("[✔] 2 days")}}
	if err := a.SendText(id, "3", "2 days"); err != nil {
		t.Fatal(err)
	}
	if tm.seqIdx[captureStyled] != 3 || enterIndex(tm.calls) < 0 {
		t.Fatalf("expected Enter after the full answer appeared: %q", tm.calls)
	}
}

// Claude Code mid-turn: its footer offers "esc to interrupt".
var screenWorking = strings.Replace(screenIdle, "(shift+tab to cycle)", "(shift+tab to cycle) · esc to interrupt", 1)

func TestInterruptPressesEscapeOnce(t *testing.T) {
	for _, screen := range []string{screenWorking, strings.Replace(screenWorking, "❯ ", "❯ next", 1)} {
		a, tm, id := chatApp(t, "")
		tm.out[captureStyled] = screen
		if err := a.Interrupt(id); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range tm.calls {
			if c[0] == "send-keys" {
				got = append(got, strings.Join(c, " "))
			}
		}
		if len(got) != 1 || got[0] != "send-keys -t =moomux-chat:^ Escape" {
			t.Fatalf("send-keys = %q, want one Escape", got)
		}
	}
}

// Escape goes only to a working Claude: at an idle prompt a second one
// opens Claude Code's rewind list, and in a menu it is SendKeys' answer.
func TestInterruptRefusesUnlessWorking(t *testing.T) {
	for _, tc := range []struct {
		name, agent, screen, want string
	}{
		{"idle", "", screenIdle, "isn't working"},
		{"the transcript quotes the footer", "", strings.Replace(screenIdle, "⏺ Green.", "⏺ It says esc to interrupt.", 1), "isn't working"},
		{"a menu is open", "", screenPerm, "isn't working"},
		{"another agent", "codex", screenWorking, "Claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, id := chatApp(t, tc.agent)
			tm.out[captureStyled] = tc.screen
			err := a.Interrupt(id)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			for _, c := range tm.calls {
				if c[0] == "send-keys" {
					t.Fatalf("pressed keys: %q", c)
				}
			}
		})
	}
}

// Claude can restore a stashed prompt as soon as it accepts our message.
// Retrying Enter would submit that prompt as another user message.
func TestSendPromptNeverSubmitsRestoredText(t *testing.T) {
	a, tm, id := chatApp(t, "claude")
	next := strings.Replace(screenIdle, "❯ ", "❯ next", 1)
	tm.seq = map[string][]string{captureStyled: {screenIdle, next, screenTyped, screenTyped, screenTyped, screenTyped, screenTyped, screenTyped, screenIdle}}
	if err := a.SendPrompt(id, "next"); err != nil {
		t.Fatal(err)
	}
	presses := 0
	for _, call := range tm.calls {
		if call[0] == "send-keys" && call[len(call)-1] == "Enter" {
			presses++
		}
	}
	if presses != 1 {
		t.Fatalf("sent Enter %d times, want exactly one", presses)
	}
}

const (
	inputTarget = "display-message -p -t =moomux-chat:^ #{pane_id} #{pane_pid} #{pane_current_command}"
	inputScreen = "capture-pane -p -e -t %7"
	clearInput  = "send-keys -t %7 C-c"
)

func chatWithInput(t *testing.T) (*App, *fakeTmuxRunner, string, string) {
	t.Helper()
	a, tm, id := chatApp(t, "claude")
	root, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	if _, err := a.Store.Update(id, func(s *session.Session) { s.WorktreePath = cwd }); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "sessions", "315.json")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"cwd":%q,"sessionId":"current","tmux":"old-name:@1.%%7"}`, cwd)), 0600); err != nil {
		t.Fatal(err)
	}
	transcript, err := conversation.ClaudeTranscript(cwd, "moomux-chat", []string{"%7"}, "")
	if err != nil {
		t.Fatal(err)
	}
	tm.out[inputTarget] = "%7 315 2.1.346"
	tm.out[inputScreen] = screenTyped
	return a, tm, id, chat.TranscriptID(transcript)
}

func inputKeys(tm *fakeTmuxRunner) []string {
	var keys []string
	for _, args := range tm.calls {
		switch args[0] {
		case "send-keys", "load-buffer", "paste-buffer":
			keys = append(keys, strings.Join(args, " "))
		}
	}
	return keys
}

func TestPendingPromptRequiresPreviewAndNeverSubmits(t *testing.T) {
	a, tm, id, thread := chatWithInput(t)
	screen := screenTop + "\x1b[39m❯\u00a0  unfinished  note\x1b[7m \x1b[0m\n" + screenBottom
	tm.out[inputScreen] = screen
	preview, err := a.PendingPrompt(id, thread, "")
	if err != nil || preview.Text != "  unfinished  note" || preview.StashOnly || preview.Token == "" || strings.Contains(preview.Token, "unfinished") || len(inputKeys(tm)) != 0 {
		t.Fatalf("preview %q %q %v, keys %q", preview.Text, preview.Token, err, inputKeys(tm))
	}
	tm.seq = map[string][]string{inputScreen: {screen, screen, screen, screenIdle}}
	if _, err := a.PendingPrompt(id, thread, preview.Token); err != nil {
		t.Fatal(err)
	}
	tm.out[inputScreen] = screenIdle
	if _, err := a.PendingPrompt(id, thread, preview.Token); err == nil {
		t.Error("stale confirmation succeeded")
	}
	if got := inputKeys(tm); !slices.Equal(got, []string{clearInput}) {
		t.Fatalf("keys = %q", got)
	}
}

func TestPendingPromptRejectsChangedInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *App, *fakeTmuxRunner, string)
	}{
		{"new text", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) { tm.out[inputScreen] = screenTwo }},
		{"space", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) {
			tm.out[inputScreen] = strings.Replace(screenTyped, "abc", "abc ", 1)
		}},
		{"edit before clear", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) {
			tm.seq = map[string][]string{inputScreen: {screenTyped, screenTwo}}
		}},
		{"different pane", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) { tm.out[inputTarget] = "%8 315 claude" }},
		{"new process", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) { tm.out[inputTarget] = "%7 316 claude" }},
		{"shell", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) { tm.out[inputTarget] = "%7 315 zsh" }},
		{"agent changed", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) { tm.out[inputTarget] = "%7 315 codex" }},
		{"archived", func(t *testing.T, a *App, _ *fakeTmuxRunner, id string) {
			if _, err := a.Store.SetArchived(id, true); err != nil {
				t.Fatal(err)
			}
		}},
		{"lost live record", func(t *testing.T, _ *App, _ *fakeTmuxRunner, _ string) {
			if err := os.Remove(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions", "315.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{"permission", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) { tm.out[inputScreen] = screenPerm }},
		{"working", func(_ *testing.T, _ *App, tm *fakeTmuxRunner, _ string) {
			tm.out[inputScreen] = screenTyped + "  esc to interrupt\n"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, id, thread := chatWithInput(t)
			preview, err := a.PendingPrompt(id, thread, "")
			if err != nil || preview.Token == "" {
				t.Fatalf("preview: %q %v", preview.Token, err)
			}
			tc.change(t, a, tm, id)
			if _, err := a.PendingPrompt(id, thread, preview.Token); err == nil || len(inputKeys(tm)) != 0 {
				t.Fatalf("clear: %v, keys %q", err, inputKeys(tm))
			}
		})
	}
}

func TestPendingPromptRefusesUnverifiedOrHiddenText(t *testing.T) {
	a, tm, id, thread := chatWithInput(t)
	for _, other := range []string{"", "different"} {
		if _, err := a.PendingPrompt(id, other, ""); err == nil {
			t.Fatal("preview for another conversation")
		}
	}
	for _, screen := range []string{screenHint, screenIdle, screenPerm, screenTyped + "  esc to interrupt\n", strings.Replace(screenTyped, "abc", "[Image #1]", 1)} {
		tm.out[inputScreen] = screen
		if preview, _ := a.PendingPrompt(id, thread, ""); preview.Token != "" {
			t.Errorf("offered to clear %q", screen)
		}
	}
	tm.out[inputScreen] = screenTyped
	preview, err := a.PendingPrompt(id, thread, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PendingPrompt(id, thread, preview.Token); err == nil {
		t.Fatal("reported success even though the box never emptied")
	}
	if got := inputKeys(tm); !slices.Equal(got, []string{clearInput}) {
		t.Fatalf("keys = %q", got)
	}
}

func TestPendingPromptLeavesShellModeAlone(t *testing.T) {
	a, tm, id, thread := chatWithInput(t)
	for _, screen := range []string{screenShell, screenShellCmd} {
		tm.out[inputScreen] = screen
		preview, err := a.PendingPrompt(id, thread, "")
		if err == nil || !strings.Contains(err.Error(), "shell mode") || preview.Token != "" {
			t.Errorf("preview %q, %v; want a shell mode error", preview.Text, err)
		}
	}
	if got := inputKeys(tm); len(got) != 0 {
		t.Fatalf("keys = %q", got)
	}
}

// A collapsed paste is opaque. With explicit consent stash it in Claude so
// it can return after the next message. Never clear it or copy a placeholder.
func TestPendingPromptPreservesPaste(t *testing.T) {
	a, tm, id, thread := chatWithInput(t)
	const pasted = "[Pasted text #2 +3 lines]"
	screen := strings.Replace(screenTyped, "abc", pasted, 1)
	tm.out[inputScreen] = screen
	preview, err := a.PendingPrompt(id, thread, "")
	if err != nil || preview.Text != pasted || !preview.StashOnly || preview.Token == "" {
		t.Fatalf("paste preview %q, %v", preview.Text, err)
	}
	tm.out[inputScreen] = strings.Replace(screen, "#2", "#3", 1)
	if _, err := a.PendingPrompt(id, thread, preview.Token); err == nil {
		t.Error("stashed another paste")
	}
	tm.seq = map[string][]string{inputScreen: {screen, screen, screenIdle}}
	if _, err := a.PendingPrompt(id, thread, preview.Token); err != nil {
		t.Fatal(err)
	}
	if got := inputKeys(tm); !slices.Equal(got, []string{"send-keys -t %7 C-s"}) {
		t.Fatalf("keys = %q", got)
	}
}
