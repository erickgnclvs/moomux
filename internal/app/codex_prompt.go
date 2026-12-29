package app

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

// A human may need to attach and review several hooks. Give the whole
// sequence one deadline, even if the selection or the wording changes.
var codexReviewTimeout = 5 * time.Minute

func (a *App) startCodexFirstPrompt(s session.Session, prompt string, submit bool) error {
	// Spawn already saved the brief. A reopen must preserve the original
	// prompt, including if the caller exits while waiting for a decision.
	var recovery string
	if s.Prompt != prompt {
		f, err := os.CreateTemp(filepath.Dir(a.Store.Path), "codex-prompt-*")
		if err != nil {
			return fmt.Errorf("save pending prompt: %w", err)
		}
		recovery = f.Name()
		_, writeErr := f.WriteString(prompt)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			os.Remove(recovery)
			return fmt.Errorf("save pending prompt: %w", err)
		}
	}
	if err := a.deliverCodexPrompt(s.TmuxSession, prompt, submit); err != nil {
		if recovery != "" {
			return fmt.Errorf("%w. Prompt saved in %s", err, recovery)
		}
		return fmt.Errorf("%w. Prompt saved on session %s", err, s.ID)
	}
	if recovery != "" {
		if err := os.Remove(recovery); err != nil {
			slog.Warn("remove delivered Codex prompt", "err", err)
		}
	}
	return nil
}

// A selected menu item, a history row and a draft all start with ›.
// Require the cursor at the start of a known empty input, inside the box.
func emptyCodexInput(p tmux.CodexInput, box []string) bool {
	if !p.Running || !p.Paste || p.X != 2 || len(box) != 1 {
		return false
	}
	switch box[0] {
	case "›", "› Ask Codex to do anything", "› Ask a follow-up question", "› Send a message":
		return true
	}
	return false
}

func (a *App) waitForCodexComposer(name string) (tmux.CodexInput, error) {
	deadline := time.Now().Add(paneReadyTimeout)
	var last tmux.CodexInput
	var pane, review string
	stable := 0
	for {
		p, err := a.Tmux.CaptureCodexInput(name)
		if err != nil {
			return p, fmt.Errorf("cannot read Codex chat input: %w", err)
		}
		if pane == "" {
			pane = p.Pane
		}
		if p.Pane != pane {
			return p, errors.New("the Codex pane changed before delivery")
		}
		if review != "" && !p.Running {
			return p, errors.New("prompt not sent because Codex exited during review")
		}
		if marker := promptMarker(p.Screen, credentialMarkers); marker != "" {
			return p, fmt.Errorf("interactive prompt (%q) instead of Codex chat input", marker)
		}
		marker := promptMarker(p.Screen, reviewMarkers)
		if marker == "" && review != "" {
			switch strings.ToLower(strings.TrimSpace(p.Screen)) {
			case "trust declined", "trust denied", "workspace trust declined":
				return p, errors.New("prompt not sent because trust was declined")
			}
		}
		if marker != "" {
			if review == "" {
				deadline = time.Now().Add(codexReviewTimeout)
				if a.OnCodexReview != nil {
					a.OnCodexReview(name)
				}
			}
			review = marker
		}
		_, box := chat.CodexInputBox(p.Screen, p.Y)
		if marker == "" && emptyCodexInput(p, box) && !strings.Contains(p.Screen, "esc to interrupt") && p == last {
			stable++
			if stable >= paneStableChecks {
				return p, nil
			}
		} else {
			stable = 0
		}
		last = p
		if time.Now().After(deadline) {
			if review != "" {
				return p, fmt.Errorf("timed out waiting for Codex chat input after %q. Prompt not sent", review)
			}
			return p, errors.New("timed out waiting for empty Codex chat input (unexpected screen or draft). Prompt not sent")
		}
		time.Sleep(paneStablePoll)
	}
}

func (a *App) deliverCodexPrompt(name, prompt string, submit bool) error {
	ready, err := a.waitForCodexComposer(name)
	if err != nil {
		return err
	}
	if err := a.Tmux.PasteCodex(name, prompt, ready); err != nil {
		return err
	}
	for range enterConfirmPolls {
		time.Sleep(paneStablePoll)
		p, err := a.Tmux.CaptureCodexInput(name)
		if err != nil || p.Pane != ready.Pane || !p.Running || !p.Paste {
			break
		}
		if p == ready {
			continue
		}
		history, ok := chat.CodexPasteHistory(p.Screen, p.Y, prompt)
		if !ok || stuckPromptMarker(strings.Join(history, " ")) != "" {
			break
		}
		if !submit {
			return nil
		}
		return a.submitCodexPrompt(name, p, history, prompt)
	}
	return errors.New("could not verify the paste in Codex chat input. Enter was not pressed")
}

// Never retry Enter. It could accept a new menu, and the submitted brief
// can remain visible in history long after the input cleared.
func (a *App) submitCodexPrompt(name string, p tmux.CodexInput, history []string, prompt string) error {
	if err := a.Tmux.PressCodexEnter(p); err != nil {
		return fmt.Errorf("cannot confirm Codex submission: %w", err)
	}
	for range enterConfirmPolls {
		time.Sleep(paneStablePoll)
		next, err := a.Tmux.CaptureCodexInput(name)
		if err != nil || next.Pane != p.Pane {
			break
		}
		after, input := chat.CodexInputBox(next.Screen, next.Y)
		if emptyCodexInput(next, input) && chat.CodexSubmitted(history, after, prompt) {
			return nil
		}
	}
	return errors.New("could not confirm Codex submission. Check the session before retrying")
}
