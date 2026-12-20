package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/conversation"
)

var (
	errInputChanged = errors.New("the prompt changed; check it again")
	hiddenInput     = regexp.MustCompile(`(?i)\[(?:image|attachment|file) #`)
	pastedInput     = regexp.MustCompile(`(?i)\[pasted text #`)
)

// PendingPrompt previews Claude's unsent input. Supplying that preview's token
// sets it aside without ever pressing Enter. Check twice to catch a paste still
// rendering, a changed conversation or an edit from another client.
func (a *App) PendingPrompt(id, transcript, token string) (chat.PromptPreview, error) {
	if _, busy := a.promptWrites.LoadOrStore(id, true); busy {
		return chat.PromptPreview{}, errPromptBusy
	}
	defer a.promptWrites.Delete(id)

	pane, input, err := a.readPendingPrompt(id, transcript)
	if err != nil || token == "" {
		return input, err
	}
	if token != input.Token {
		return chat.PromptPreview{}, errInputChanged
	}
	time.Sleep(paneStablePoll)
	if _, current, err := a.readPendingPrompt(id, transcript); err != nil || current.Token != token {
		return chat.PromptPreview{}, errInputChanged
	}
	// At an idle, nonempty Claude prompt Ctrl+C clears the draft. A second
	// one can exit Claude, so verify the result without ever retrying the key.
	if err := a.Tmux.SetAsideInput(pane, input.StashOnly); err != nil {
		return chat.PromptPreview{}, err
	}
	for i := 0; i < enterConfirmPolls; i++ {
		time.Sleep(paneStablePoll)
		screen, err := a.Tmux.CaptureInput(pane)
		if err != nil {
			return chat.PromptPreview{}, err
		}
		if typed, ok := promptBox(screen); ok && typed == "" && !working(screen) {
			return chat.PromptPreview{}, nil
		}
	}
	return chat.PromptPreview{}, errors.New("could not confirm the prompt is empty; check it again")
}

func (a *App) readPendingPrompt(id, transcript string) (string, chat.PromptPreview, error) {
	s, ok := a.Store.Get(id)
	if !ok || s.Archived || s.TmuxSession == "" || transcript == "" {
		return "", chat.PromptPreview{}, errInputChanged
	}
	pane, pid, err := a.Tmux.ClaudeInputTarget(s.TmuxSession)
	if err != nil {
		return "", chat.PromptPreview{}, err
	}
	path, err := conversation.ClaudePaneTranscript(s.WorktreePath, pane)
	if err != nil || chat.TranscriptID(path) != transcript {
		return "", chat.PromptPreview{}, errInputChanged
	}
	screen, err := a.Tmux.CaptureInput(pane)
	if err != nil {
		return "", chat.PromptPreview{}, err
	}
	lines := promptLines(screen)
	if len(lines) == 0 || working(screen) {
		return "", chat.PromptPreview{}, errors.New("waiting for an idle Claude prompt")
	}
	typed, _ := promptBox(screen)
	if typed == "" {
		return pane, chat.PromptPreview{}, nil
	}
	// Ctrl+C empties a shell-mode box but leaves it in shell mode, holding
	// its "!": it cannot be set aside from here.
	if strings.HasPrefix(typed, "!") {
		return "", chat.PromptPreview{}, errors.New("the terminal's prompt is in shell mode; send or clear it there")
	}
	raw := strings.Join(lines, "\n")
	if dimText.MatchString(raw) || hiddenInput.MatchString(escape.ReplaceAllString(raw, "")) {
		return "", chat.PromptPreview{}, errors.New("part of the prompt is hidden; it cannot be moved safely")
	}
	// Remove only the prompt gutter and the inverse-video cursor at the end.
	// Keep indentation, blank lines and trailing spaces in the preview.
	for i, line := range lines {
		line = escape.ReplaceAllString(strings.TrimSuffix(line, "\x1b[7m \x1b[0m"), "")
		if i == 0 {
			line = strings.TrimPrefix(strings.TrimLeft(line, " \t"), "❯")
			if rest, ok := strings.CutPrefix(line, "\u00a0"); ok {
				line = rest
			} else if rest, ok := strings.CutPrefix(line, " "); ok {
				line = rest
			} else {
				return "", chat.PromptPreview{}, errInputChanged
			}
		} else {
			line = strings.TrimPrefix(line, "  ")
		}
		lines[i] = line
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{id, s.TmuxSession, pane, pid, transcript, raw}, "\x00")))
	text := strings.Join(lines, "\n")
	return pane, chat.PromptPreview{Text: text, Token: fmt.Sprintf("%x", sum), StashOnly: pastedInput.MatchString(text)}, nil
}
