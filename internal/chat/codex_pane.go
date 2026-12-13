package chat

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

// Keep the existing verification error for clients without a picker.
var errCodexStatus = errors.New("cannot verify the saved Codex thread: show /status in Codex")

// CodexSelection applies to a single read of a shared Codex server.
// A choice must name a current writer, including on every subsequent refresh.
type CodexSelection struct {
	Screen       string
	CursorY      int
	Columns      int
	AllowChoices bool
	Choice       string
}

// DaemonMessages checks the live user threads on a shared server.
func (read CodexRead) DaemonMessages(paths []string, cwd string, selection CodexSelection) (CodexPage, error) {
	choice := selection.Choice
	// Keep the existing exact-ID path for older clients. A choice can
	// never override an ID the pane has already established.
	shown := codexStatusID(selection.Screen)
	if selection.Choice != "" && (!selection.AllowChoices || !codexUUID.MatchString(selection.Choice) || (shown != "" && selection.Choice != shown)) {
		return CodexPage{}, errUnverified
	}
	if shown != "" {
		selection.Choice = shown
	}
	candidates := make(map[string]string)
	for _, path := range paths {
		id := conversation.CodexRolloutID(path)
		if selection.Choice != "" && id != selection.Choice {
			continue
		}
		if !filepath.IsAbs(path) || candidates[id] != "" {
			return CodexPage{}, errUnverified
		}
		candidates[id] = path
	}
	return read.messages(cwd, candidates, &selection, "daemon", choice)
}

// Only inspect the open /status modal. A UUID in output, a title, a resume
// picker or a "Forked from" row is not the session ID. Codex wraps this
// field across indented lines on a narrow phone.
func codexStatusID(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, " \n"), "\n")
	footer := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(footer, "←") || !(strings.HasSuffix(footer, " esc") || strings.HasSuffix(footer, " esc close")) {
		return ""
	}
	// Ignore any earlier text in the pane, including a pasted copy of
	// another session's status. Only inspect the bottom-most modal.
	header := len(lines) - 1
	for ; header >= 0; header-- {
		version, ok := strings.CutPrefix(lines[header], "  >_ Session status")
		if ok && (version == "" || strings.HasPrefix(strings.TrimSpace(version), "v")) {
			break
		}
	}
	if header < 0 {
		return ""
	}
	lines = lines[header+1:]
	var sessionTab bool
	var id string
	for i, raw := range lines {
		if !sessionTab && strings.TrimSpace(raw) != "" {
			switch strings.Join(strings.Fields(raw), " ") {
			case "Overview Configuration Session", "‹ Configuration Session", "‹ Session":
				sessionTab = true
				continue
			default:
				return ""
			}
		}
		line := strings.TrimSpace(strings.TrimPrefix(raw, "›"))
		value, ok := strings.CutPrefix(line, "Session:")
		if !ok {
			continue
		}
		if id != "" {
			return ""
		}
		id = strings.TrimSpace(value)
		for j := i + 1; len(id) < 36 && j < len(lines) && strings.HasPrefix(lines[j], "  "); j++ {
			id += strings.TrimSpace(lines[j])
		}
		if !codexUUID.MatchString(id) {
			return ""
		}
	}
	return id
}

// Codex shades its input box when the terminal supplies a background
// color. A plain capture then has blank rows in place of horizontal rules.
// Locate the box around the live cursor so neither a draft nor a suggestion
// can serve as evidence, even if the answer above it contains rules.
func codexHistory(screen string, cursorY int) []string {
	lines := strings.Split(strings.TrimSuffix(screen, "\n"), "\n")
	if cursorY <= 0 || cursorY >= len(lines)-1 {
		return nil
	}
	start, end := cursorY, cursorY+1
	for start > 0 && strings.HasPrefix(lines[start], "  ") {
		start--
	}
	for end < len(lines) && strings.HasPrefix(lines[end], "  ") {
		end++
	}
	if start == 0 || end == len(lines) || (lines[start] != "›" && !strings.HasPrefix(lines[start], "› ")) {
		return nil
	}
	border := lines[start-1]
	if border != lines[end] || (border != "" && !strings.HasPrefix(border, "────────")) {
		return nil
	}
	// Footer hints can follow the input. Another prompt or reply below
	// the cursor means we did not find the active input.
	for _, line := range lines[end+1:] {
		if strings.HasPrefix(line, "›") || strings.HasPrefix(line, "• ") {
			return nil
		}
	}
	return lines[:start-1]
}

// Codex renders assistant Markdown, but the transcript keeps the source.
// Compare complete alternatives. Never drop a link destination, interpret
// Markdown inside inline code, or apply formatting to a user's question.
var codexFormatting = regexp.MustCompile("`[^`\n]+`" +
	`|\[[^\[\]\n]+\]\([^()\s]+\)` + // link with a visible target
	`|\*\*[^*\n]+\*\*|\*[^*\s](?:[^*\n]*[^*\s])?\*` + // strong or emphasis
	`|\b_[^_\s](?:[^_\n]*[^_\s])?_\b` + // emphasis outside identifiers
	`|(?m)^- `) // unordered list item

func normalizeCodexWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func addCodexAnswer(answers map[string]bool, text string, columns int) {
	answers[normalizeCodexWhitespace(text)] = true
	rendered := codexFormatting.ReplaceAllStringFunc(text, func(span string) string {
		switch span[0] {
		case '[':
			label, target, _ := strings.Cut(span[1:], "](")
			return label + " (" + target
		case '-':
			return "• "
		case '*':
			if strings.HasPrefix(span, "**") {
				return span[2 : len(span)-2]
			}
		}
		return span[1 : len(span)-1]
	})
	// A word wider than the message area (two columns for the bullet)
	// breaks at the pane edge. Predict those breaks in the saved answer
	// instead of stripping spaces from the captured link or identifier.
	words := strings.Fields(rendered)
	for i, word := range words {
		if width := columns - 2; width > 0 && len(word) > width {
			words[i] = strings.ReplaceAll(ansi.Hardwrap(word, width, false), "\n", " ")
		}
	}
	answers[strings.Join(words, " ")] = true
}

// Codex separates paragraphs and the turn duration with blank lines.
var codexDuration = regexp.MustCompile(`^  Worked for <?\d+[hms](?: \d+[hms])*(?: • \d{1,2}:\d{2}(?: [AP]M)?)?$`)

func codexMessageText(lines []string, reply bool) string {
	end := 1
	for end < len(lines) {
		next := lines[end]
		if reply && next == "" {
			end++
			continue
		}
		// Indented paragraphs belong to the reply. Tools, tips and
		// the turn duration are added by Codex after the message.
		if !strings.HasPrefix(next, "  ") || strings.HasPrefix(strings.TrimSpace(next), "▸ ") {
			break
		}
		if reply && strings.HasPrefix(next, "  └ Tip: ") {
			break
		}
		if reply && lines[end-1] == "" && codexDuration.MatchString(next) {
			break
		}
		end++
	}
	_, body, _ := strings.Cut(strings.Join(lines[:end], " "), " ")
	return normalizeCodexWhitespace(body)
}

// Compare a complete visible message in the current turn. A short
// acknowledgement alone could occur in almost any conversation.
func codexPaneMatches(items []Item, selection CodexSelection) bool {
	lines := codexHistory(selection.Screen, selection.CursorY)
	if len(lines) == 0 {
		return false
	}
	var user string
	previousAnswer := map[string]bool{}
	replies := map[string]bool{}
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Role == "user" {
			if !item.Cut {
				user = normalizeCodexWhitespace(item.Text)
			}
			if i > 0 && items[i-1].Role == "assistant" && !items[i-1].Cut {
				addCodexAnswer(previousAnswer, items[i-1].Text, selection.Columns)
			}
			break
		}
		if !item.Cut {
			addCodexAnswer(replies, item.Text, selection.Columns)
		}
	}
	matchedReply, shortPrompt := false, false
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		isReply := strings.HasPrefix(line, "• ")
		if !isReply && !strings.HasPrefix(line, "› ") {
			continue
		}
		msg := codexMessageText(lines[i:], isReply)
		substantial := utf8.RuneCountInString(msg) >= 24
		if shortPrompt {
			// A short "Continue" during a long turn is insufficient alone.
			// The immediately preceding message must also be a full match.
			return substantial && isReply && previousAnswer[msg]
		}
		if !isReply {
			// A sticky prompt at the top can sit directly above part of a
			// scrolled reply. Require an independent match in that case.
			if i == 0 && matchedReply && normalizeCodexWhitespace(strings.TrimPrefix(line, "› ")) == user {
				return true
			}
			if user == "" || msg != user {
				return false
			}
			if substantial || matchedReply {
				return true
			}
			shortPrompt = true
			continue
		}
		if substantial && replies[msg] {
			matchedReply = true
		}
	}
	return matchedReply
}
