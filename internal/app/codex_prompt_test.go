package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/session"
)

const (
	brief          = "check sample"
	workspaceTrust = "Trust this folder?\n\n› 1. Trust and continue\n  2. Open restricted\n  3. Quit"
	hookReview     = "2 hooks need review before they can run.\n› Review hooks\n  Trust all and continue"
	composer       = "\n› Ask Codex to do anything\n\n  ? for shortcuts"
	draft          = "\n› " + brief + "\n\n  ? for shortcuts"
	submitted      = "› " + brief + "\n\n• Working (0s • esc to interrupt)\n" + composer
)

// Progress through startup independently of Moomux. Only a paste or an
// Enter can change what the composer shows after startup.
type codexStartup struct {
	*fakeTmuxRunner
	startup        []string
	pasted, sent   string
	pastes, enters int
	unsafe         bool
	meta           string
	pastedY        int
}

func simulateCodex(a *App, tm *fakeTmuxRunner, startup ...string) *codexStartup {
	c := &codexStartup{fakeTmuxRunner: tm, startup: startup, pasted: draft, sent: submitted}
	a.Tmux.Runner = c
	return c
}

func (c *codexStartup) Run(args ...string) (string, error) {
	switch {
	case args[0] == "display-message" && strings.Contains(strings.Join(args, " "), "capture-pane"):
		screen := c.startup[0]
		if c.enters > 0 {
			screen = c.sent
		} else if c.pastes > 0 {
			screen = c.pasted
		} else if len(c.startup) > 1 {
			c.startup = c.startup[1:]
		}
		meta := c.meta
		if meta == "" {
			x := 2
			if c.pastes > 0 && c.enters == 0 {
				x += len(brief)
			}
			y := strings.Count(screen[:max(0, strings.LastIndex(screen, "›"))], "\n")
			if c.pastes > 0 && c.enters == 0 && c.pastedY != 0 {
				y = c.pastedY
			}
			meta = fmt.Sprintf("%%7 codex 1 %d %d 0", x, y)
			if screen == "$ " {
				meta = "%7 zsh 1 2 0 0"
			}
		}
		return meta + "\n" + screen, nil
	case args[0] == "paste-buffer":
		c.pastes++
		c.unsafe = len(c.startup) != 1 || !strings.HasSuffix(c.startup[0], composer)
	case args[0] == "send-keys" && len(args) == 4 && args[3] == "Enter":
		c.enters++
	}
	return c.fakeTmuxRunner.Run(args...)
}

func TestCodexOpeningBrief(t *testing.T) {
	for _, tc := range []struct {
		name           string
		startup        []string
		pasted, sent   string
		pastes, enters int
		wantErr        string
	}{
		{"normal", []string{"Starting Codex", composer}, draft, submitted, 1, 1, ""},
		{"trust then hooks", []string{workspaceTrust, workspaceTrust, workspaceTrust, hookReview, hookReview, hookReview, composer}, draft, submitted, 1, 1, ""},
		{"wrapped hook review", []string{"1 hook needs review\n  before it can run.\n› [!] 4 Unnamed hook", composer}, draft, submitted, 1, 1, ""},
		{"trust with stale input", []string{workspaceTrust + "\n" + composer}, "", "", 0, 0, "timed out"},
		{"explicit refusal", []string{workspaceTrust, "Trust declined", composer}, "", "", 0, 0, "declined"},
		{"quit", []string{workspaceTrust, "$ "}, "", "", 0, 0, "exited"},
		{"timeout", []string{workspaceTrust}, "", "", 0, 0, "timed out"},
		{"menu footer", []string{"\n› Ask Codex to do anything\n\n  Press enter to confirm or esc to cancel"}, "", "", 0, 0, "chat input"},
		{"unknown picker", []string{"Choose an option\n\n› Continue\n\n  Enter to select"}, "", "", 0, 0, "chat input"},
		{"history over menu", []string{"› old question\n\nChoose an option\n› 1. Yes"}, "", "", 0, 0, "chat input"},
		{"existing draft", []string{draft}, "", "", 0, 0, "chat input"},
		{"lost paste", []string{composer}, composer, "", 1, 0, "paste"},
		{"chooser after paste", []string{composer}, "\n› " + brief + "\n\n  Press enter to confirm or esc to cancel", "", 1, 0, "paste"},
		{"review after paste", []string{composer}, hookReview, "", 1, 0, "paste"},
		{"review over draft", []string{composer}, hookReview + "\n" + draft, "", 1, 0, "paste"},
		{"changes during staging", []string{composer, composer, composer, workspaceTrust}, "", "", 0, 0, "changed"},
		{"different draft", []string{composer}, "\n› something else\n\n  ? for shortcuts", "", 1, 0, "paste"},
		{"ignored Enter", []string{composer}, draft, draft, 1, 1, "confirm"},
		{"no evidence", []string{composer}, draft, composer, 1, 1, "confirm"},
		{"different task", []string{composer}, draft, "› other task\n\n• Working (1s • esc to interrupt)\n" + composer, 1, 1, "confirm"},
		{"menu after Enter", []string{composer}, draft, workspaceTrust, 1, 1, "confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{"demo": {Kind: "plain", Repo: t.TempDir()}})
			c := simulateCodex(a, tm, tc.startup...)
			c.pasted, c.sent = tc.pasted, tc.sent
			s, report, err := a.CreateSessionReport(session.CreateRequest{Project: "demo", Name: "x", Agent: "codex", Prompt: brief, AutoSubmit: true, Spawned: true})
			if err != nil {
				t.Fatal(err)
			}
			if stored, ok := a.Store.Get(s.ID); !ok || stored.Prompt != brief || s.Prompt != brief {
				t.Fatal("opening brief lost")
			}
			if c.unsafe || c.pastes != tc.pastes || c.enters != tc.enters {
				t.Errorf("unsafe=%t, pastes=%d, Enters=%d", c.unsafe, c.pastes, c.enters)
			}
			if (report.PromptErr == nil) != (tc.wantErr == "") || !strings.Contains(report.Hint, tc.wantErr) {
				t.Errorf("want %q, got %v (%s)", tc.wantErr, report.PromptErr, report.Hint)
			}
		})
	}
}

func TestCodexReopenBrief(t *testing.T) {
	a, tm, s := reviveFixture(t, "plain", "codex")
	if _, err := a.SetSessionPrompt(s.ID, "original"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.EnsureTmux(s.ID); err != nil {
		t.Fatal(err)
	}
	c := simulateCodex(a, tm, hookReview, composer)
	if err := a.StartFirstPrompt(s.TmuxSession, brief, true); err != nil {
		t.Fatal(err)
	}
	if c.unsafe || c.pastes != 1 || c.enters != 1 {
		t.Fatal("expected one submission after hook review")
	}
	c = simulateCodex(a, tm, workspaceTrust, "$ ")
	err := a.StartFirstPrompt(s.TmuxSession, "follow-up", true)
	if err == nil || c.pastes != 0 || c.enters != 0 {
		t.Fatal("expected rejection without input")
	}
	if stored, _ := a.Store.Get(s.ID); stored.Prompt != "original" {
		t.Fatal("overwrote original prompt")
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(a.Store.Path), "codex-prompt-*"))
	if len(files) != 1 || !strings.Contains(err.Error(), files[0]) {
		t.Fatalf("missing recovery path: %v", err)
	}
	data, readErr := os.ReadFile(files[0])
	info, statErr := os.Stat(files[0])
	if readErr != nil || string(data) != "follow-up" || statErr != nil || info.Mode().Perm() != 0600 {
		t.Fatal("expected private copy of failed prompt")
	}
}

func TestCodexLaunchDoesNotConfirmMenu(t *testing.T) {
	for _, unreadable := range []bool{true, false} {
		a, _, tm := newTestApp(t, nil)
		key := "capture-pane -p -t =demo:^"
		tm.out[key] = workspaceTrust + "\n  codex"
		tm.failOn[key] = unreadable
		a.confirmLaunchCommandSubmitted("demo", "codex")
		if tm.called("send-keys") {
			t.Errorf("retried Enter with unreadable=%v", unreadable)
		}
	}
}

func TestCodexWaitsBeyondStartupBudget(t *testing.T) {
	a, tm, s := reviveFixture(t, "plain", "codex")
	c := simulateCodex(a, tm, workspaceTrust, hookReview, composer)
	calls := 0
	a.OnCodexReview = func(name string) {
		if name != s.TmuxSession || c.pastes != 0 || c.enters != 0 {
			t.Fatal("review notice came too late or named the wrong session")
		}
		calls++
		time.Sleep(paneReadyTimeout + paneStablePoll)
	}
	if err := a.StartFirstPrompt(s.TmuxSession, brief, true); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || c.pastes != 1 || c.enters != 1 {
		t.Fatalf("notices=%d pastes=%d Enters=%d", calls, c.pastes, c.enters)
	}
}

func TestCodexMultilineBrief(t *testing.T) {
	for _, tc := range []struct{ name, prompt, pasted, history string }{
		{"shaded", "check sample\n\nthen test", "\n› check sample\n\n  then test\n\n  ? for shortcuts", "› check sample\n\n  then test"},
		{"wrapped", "test longword", "──────────\n› test long\n  word\n──────────", "› test long\n  word"},
		{"collapsed", strings.Repeat("é", 1200), "\n› [Pasted Content 1200 chars]\n\n  ? for shortcuts", "  …end of a long task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, s := reviveFixture(t, "plain", "codex")
			c := simulateCodex(a, tm, composer)
			c.pasted = tc.pasted
			c.pastedY = 1 + strings.Count(tc.history, "\n")
			c.sent = tc.history + "\n\n• Working (1s • esc to interrupt)\n" + composer
			if err := a.StartFirstPrompt(s.TmuxSession, tc.prompt, true); err != nil {
				t.Fatal(err)
			}
			if c.pastes != 1 || c.enters != 1 || !tm.called("load-buffer "+tc.prompt) {
				t.Fatal("expected the complete brief once")
			}
		})
	}
}
