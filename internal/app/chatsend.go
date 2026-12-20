package app

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/session"
)

// The chat sends into the same Claude Code pane the terminal shows: a
// message goes into its input box, and a menu (a question, a permission
// prompt, a plan to approve) is answered with the keys the terminal takes.

var (
	// dimText is how Claude Code draws the suggestion in an empty input box.
	dimText = regexp.MustCompile(`\x1b\[2m.*?(\x1b\[(?:0|22)?m|$)`)
	escape  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	// chatKeys are the keys a menu takes: a digit picks or toggles an
	// option, Tab moves to the next question, Escape cancels.
	chatKeys = regexp.MustCompile(`^([1-9]|Enter|Escape|Tab|BTab|Up|Down|Space)$`)
	// menuCursor is the option Claude Code's cursor is on: its digit and label.
	menuCursor = regexp.MustCompile(`(?m)^[ \t]*❯[ \t]*([1-9])\.[ \t]+(.*?)[ \t]*$`)
	// The cursor can move below the checkboxes to Next or the final Submit.
	menuAction = regexp.MustCompile(`(?ms)^[ \t]*[1-9]\.[ \t]+\[.\][ \t]+.*?^[ \t]*❯[ \t]+(Next|Submit)[ \t]*$`)
	checkbox   = regexp.MustCompile(`^\[.\]\s+`)
	// emptyField is an option that takes typed text, before any is typed:
	// a question's "Type something", a plan's "Tell Claude what to change".
	emptyField = regexp.MustCompile(`^(\[.\]\s+)?(Type something|Tell Claude what to change)`)
)

// maxAnswer is the most characters SendText types: one answer, not a prompt.
const maxAnswer = 1000

// promptLines keeps the exact rendered input, including whitespace and the
// cursor. A menu or a partial capture without the prompt has no input box.
// The box starts with "❯", or with "!" in shell mode: a message that starts
// with "!" switches it there as it is pasted.
func promptLines(screen string) []string {
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	var rules []int
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(escape.ReplaceAllString(l, "")), "─") {
			rules = append(rules, i)
		}
	}
	if len(rules) < 2 {
		return nil
	}
	box := lines[rules[len(rules)-2]+1 : rules[len(rules)-1]]
	if len(box) == 0 {
		return nil
	}
	if first := strings.TrimSpace(escape.ReplaceAllString(box[0], "")); !strings.HasPrefix(first, "❯") && !strings.HasPrefix(first, "!") {
		return nil
	}
	return box
}

// promptBox ignores the dim suggestion an empty input can show. In shell
// mode the "!" counts as typed: an empty shell box still holds it.
func promptBox(screen string) (typed string, ok bool) {
	box := promptLines(screen)
	if box == nil {
		return "", false
	}
	var text []string
	for i, l := range box {
		l = strings.TrimSpace(escape.ReplaceAllString(dimText.ReplaceAllString(l, ""), ""))
		if i == 0 {
			if command, shell := strings.CutPrefix(l, "!"); shell {
				l = "!" + strings.TrimSpace(command)
			} else {
				l = strings.TrimSpace(strings.TrimPrefix(l, "❯"))
			}
		}
		if l != "" {
			text = append(text, l)
		}
	}
	return strings.Join(text, "\n"), true
}

// chatSession is the live Claude session id names. Claude is the one in
// its pane now, which can differ from the agent it was started with, as
// the chat it sends from follows (see ipc's conversation).
func (a *App) chatSession(id string) (session.Session, error) {
	s, ok := a.Store.Get(id)
	if !ok {
		return s, fmt.Errorf("no session %q", id)
	}
	switch agent := a.Tmux.RunningAgent(s.TmuxSession); {
	case agent == "claude":
	case agent != "":
		return s, fmt.Errorf("%s is running in this session; chat sends only to Claude", agent)
	case s.AgentName() != "claude":
		return s, errors.New("chat sends only to Claude sessions")
	}
	if live, err := a.Tmux.HasSession(s.TmuxSession); err != nil || !live || s.TmuxSession == "" {
		return s, errors.New("the session isn't running; open it in the terminal")
	}
	return s, nil
}

var errPromptBusy = errors.New("the prompt is changing; try again in a moment")

// SendPrompt types prompt into the session's Claude Code input box and
// submits it, as typing it in the terminal would. It refuses when a menu is
// open or the box already holds text typed in the terminal, which it would
// otherwise send along with prompt. It returns chat.ErrPromptUnconfirmed
// if Enter may have reached Claude but the pane could not verify it.
func (a *App) SendPrompt(id, prompt string) error {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("nothing to send")
	}
	if _, busy := a.promptWrites.LoadOrStore(id, true); busy {
		return errPromptBusy
	}
	defer a.promptWrites.Delete(id)
	s, err := a.chatSession(id)
	if err != nil {
		return err
	}
	screen, err := a.Tmux.CapturePaneStyled(s.TmuxSession)
	if err != nil {
		return err
	}
	typed, ok := promptBox(screen)
	if !ok {
		return errors.New("a menu is open in the terminal; answer it first")
	}
	if typed != "" {
		return errors.New("the terminal's prompt has typed text; send or clear it there first")
	}
	if err := a.Tmux.PasteText(s.TmuxSession, prompt); err != nil {
		return err
	}
	// Enter is its own keypress after a gap (see PasteText), and goes only
	// into the box showing the text: a menu that opened since would take it
	// as a pick of its focused option, such as a permission prompt's "1. Yes".
	// The paste can take a moment to show, and an Enter that lands while it
	// still renders is lost. Retry only while that same input remains:
	// Claude may restore a stashed draft immediately after taking ours.
	var submitted string
	presses, waited := 0, 0
	for {
		time.Sleep(paneStablePoll)
		cur, err := a.Tmux.CapturePaneStyled(s.TmuxSession)
		if err != nil {
			if presses > 0 {
				return fmt.Errorf("%w: %w", chat.ErrPromptUnconfirmed, err)
			}
			return err
		}
		typed, ok := promptBox(cur)
		switch {
		case presses > 0 && (!ok || strings.Join(promptLines(cur), "\n") != submitted || working(cur)):
			return nil // only the transcript confirms delivery
		case !ok:
			return errors.New("a menu opened before the message was sent; answer it, then press Enter in the terminal")
		case waited < enterConfirmPolls && (presses > 0 || typed == ""):
			waited++
			continue
		case presses > enterConfirmRetries || typed == "":
			return errors.New("the message is in the terminal's prompt but didn't send; press Enter there")
		}
		submitted = strings.Join(promptLines(cur), "\n")
		if err := a.Tmux.PressEnter(s.TmuxSession); err != nil {
			return fmt.Errorf("%w: %w", chat.ErrPromptUnconfirmed, err)
		}
		presses, waited = presses+1, 0
	}
}

// SendKeys presses keys in the session's Claude Code pane, to answer a
// menu. Only the keys a menu takes are sent, at most eight, and only while a
// menu shows.
func (a *App) SendKeys(id string, keys []string) error {
	if len(keys) == 0 || len(keys) > 8 {
		return errors.New("send one to eight keys")
	}
	for _, k := range keys {
		if !chatKeys.MatchString(k) {
			return fmt.Errorf("key %q isn't one a menu takes", k)
		}
	}
	s, err := a.chatSession(id)
	if err != nil {
		return err
	}
	// The pane can change after the client's last Capture. A blank screen or a
	// shell also lacks a prompt box, so require a menu cursor.
	screen, err := a.Tmux.CapturePaneStyled(s.TmuxSession)
	if err != nil {
		return err
	}
	plain := escape.ReplaceAllString(screen, "")
	if _, box := promptBox(screen); box || (!menuCursor.MatchString(plain) && !menuAction.MatchString(plain)) {
		return errors.New("no menu is open in the terminal")
	}
	return a.Tmux.SendKeys(s.TmuxSession, keys...)
}

// Interrupt stops Claude's turn: it presses Escape once in the session's
// Claude Code pane, as the terminal's "esc to interrupt" does. It presses
// nothing unless Claude is working: at an idle prompt a second Escape opens
// Claude Code's rewind list, and in a menu Escape is SendKeys' answer.
func (a *App) Interrupt(id string) error {
	s, err := a.chatSession(id)
	if err != nil {
		return err
	}
	screen, err := a.Tmux.CapturePaneStyled(s.TmuxSession)
	if err != nil {
		return err
	}
	if !working(screen) {
		return errors.New("nothing to stop: Claude isn't working")
	}
	return a.Tmux.SendKeys(s.TmuxSession, "Escape")
}

// working reports whether Claude Code is mid-turn: its footer, below the
// input box, offers "esc to interrupt" then. Only the footer counts; the
// transcript above the box can quote the words.
func working(screen string) bool {
	if _, ok := promptBox(screen); !ok {
		return false
	}
	lines := strings.Split(escape.ReplaceAllString(screen, ""), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "─") {
			return false
		}
		if strings.Contains(l, "esc to interrupt") {
			return true
		}
	}
	return false
}

// SendText types text into the menu option key names, the one that takes
// typed text, and presses Enter, as answering in the terminal would. The
// chat first moves Claude Code's cursor onto that option with SendKeys:
// only the cursor sends typing there, and elsewhere the text's own digits
// would pick options. So the text goes only while the cursor is on that
// option, still empty, and Enter only once the option shows the text.
func (a *App) SendText(id, key, text string) error {
	text = strings.TrimSpace(text)
	switch {
	case len(key) != 1 || key < "1" || key > "9":
		return fmt.Errorf("key %q isn't a menu option", key)
	case text == "":
		return errors.New("nothing to send")
	case strings.ContainsFunc(text, unicode.IsControl) || utf8.RuneCountInString(text) > maxAnswer:
		// A newline would press Enter in the field before the answer ends.
		return fmt.Errorf("an answer is one line of at most %d characters", maxAnswer)
	}
	s, err := a.chatSession(id)
	if err != nil {
		return err
	}
	if !a.menuCursorOn(s.TmuxSession, key, emptyField.MatchString) {
		return errors.New("the menu's cursor isn't on its option for typing; answer it in the terminal")
	}
	if err := a.Tmux.TypeText(s.TmuxSession, text); err != nil {
		return err
	}
	// Enter is its own keypress after a gap (see PasteText), and goes only
	// to the option showing the answer: a menu that opened since would take
	// it as a pick of its focused option.
	// A different menu can have its cursor on the very same digit. A partial
	// echo of the answer also needs another poll before it is safe to submit.
	if !a.menuCursorOn(s.TmuxSession, key, func(label string) bool {
		return label == text || checkbox.ReplaceAllString(label, "") == text
	}) {
		return errors.New("couldn't confirm the answer in the menu; check the terminal before submitting")
	}
	return a.Tmux.PressEnter(s.TmuxSession)
}

// menuCursorOn reads the pane until a menu shows with its cursor on option
// key and a label ok accepts, for a few polls: the screen can take a moment
// to catch up with the last keys.
func (a *App) menuCursorOn(tmuxSession, key string, ok func(label string) bool) bool {
	for i := 0; i <= enterConfirmPolls; i++ {
		if i > 0 {
			time.Sleep(paneStablePoll)
		}
		screen, err := a.Tmux.CapturePaneStyled(tmuxSession)
		if err != nil {
			return false
		}
		// With the input box showing, "❯ 3. x" would be typed text, not a menu.
		if _, box := promptBox(screen); box {
			continue
		}
		m := menuCursor.FindAllStringSubmatch(escape.ReplaceAllString(screen, ""), -1)
		if len(m) > 0 && m[len(m)-1][1] == key && ok(m[len(m)-1][2]) {
			return true
		}
	}
	return false
}
