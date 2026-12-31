package chat

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

// Keep the existing verification error for clients without a picker.
var errCodexStatus = errors.New("cannot verify the saved Codex thread: show /status in Codex")

// CodexMismatch reports whether err means that a thread was read in full and
// is not the one on screen, rather than that it couldn't be read.
func CodexMismatch(err error) bool { return errors.Is(err, errCodexStatus) }

// CodexSelection applies to a single read of a shared Codex server.
// A choice must name a current writer, including on every subsequent refresh.
type CodexSelection struct {
	Screen       string
	CursorY      int
	Columns      int
	AllowChoices bool
	Choice       string
	// AcceptWaitCandidate lets the caller verify a prompt against the live
	// server. Screen text alone cannot identify a request or grant Send.
	AcceptWaitCandidate func(thread, reason string) bool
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

var codexWelcomeHeader = regexp.MustCompile(`^  >_ OpenAI Codex \(v[0-9]+\.[0-9]+\.[0-9]+\)$`)

// CodexWelcome recognizes the untouched local start screen. A blank pane,
// a draft, or a header above any conversation history is inconclusive.
func CodexWelcome(screen string, cursorY int) bool {
	history, input := CodexInputBox(screen, cursorY)
	if len(input) == 0 || input[0] != "›" || len(history) < 7 ||
		history[0] != "" || !codexWelcomeHeader.MatchString(history[1]) ||
		!(strings.HasPrefix(history[2], "     ~/") || strings.HasPrefix(history[2], "     /")) ||
		!strings.HasPrefix(history[3], "  permissions: ") ||
		history[len(history)-2] != "  Local  ⌃x b cycle" || history[len(history)-1] != "" {
		return false
	}
	for _, rows := range [][]string{history[4 : len(history)-2], input[1:]} {
		for _, row := range rows {
			if row != "" {
				return false
			}
		}
	}
	return true
}

// codexComposer is the first row of the input around the cursor and the row
// after its last. blank says that empty rows belong to it.
func codexComposer(lines []string, cursorY int, blank bool) (start, end int) {
	inside := func(line string) bool { return strings.HasPrefix(line, "  ") || blank && line == "" }
	start, end = cursorY, cursorY+1
	for start > 0 && inside(lines[start]) {
		start--
	}
	for end < len(lines) && inside(lines[end]) {
		end++
	}
	return start, end
}

// CodexInputBox returns the history and the rows of the active composer.
// Codex shades its input box when the terminal supplies a background
// color. A plain capture then has blank rows in place of horizontal rules.
// Locate the box around the live cursor so neither a draft nor a suggestion
// can serve as evidence, even if the answer above it contains rules.
func CodexInputBox(screen string, cursorY int) (history, input []string) {
	return codexInputBox(screen, cursorY, false)
}

func codexInputBox(screen string, cursorY int, pasted bool) (history, input []string) {
	trimmed := strings.TrimRight(screen, " \n")
	if codexApprovalFooter.MatchString(trimmed) || codexQuestionFooter.MatchString(trimmed) {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(screen, "\n"), "\n")
	if cursorY <= 0 || cursorY >= len(lines)-1 {
		return nil, nil
	}
	start, end := codexComposer(lines, cursorY, pasted)
	if pasted {
		// A bracketed paste leaves the cursor on its final row. This
		// disambiguates blank lines in a shaded multiline paste.
		end = cursorY + 1
	} else if start == 0 || end == len(lines) || lines[start-1] != lines[end] {
		// The input can hold blank lines. Only between two rules can they be
		// told from the edge of a shaded box.
		start, end = codexComposer(lines, cursorY, true)
		if start == 0 || !strings.HasPrefix(lines[start-1], "────────") {
			return nil, nil
		}
	}
	if start == 0 || end == len(lines) || (lines[start] != "›" && !strings.HasPrefix(lines[start], "› ")) {
		return nil, nil
	}
	border := lines[start-1]
	if border != lines[end] || (border != "" && !strings.HasPrefix(border, "────────")) {
		return nil, nil
	}
	// Footer hints can follow the input. Another prompt or reply below
	// the cursor means we did not find the active input.
	for _, line := range lines[end+1:] {
		if strings.HasPrefix(line, "›") || strings.HasPrefix(line, "• ") {
			return nil, nil
		}
	}
	return lines[:start-1], lines[start:end]
}

var codexQuestionHeading = regexp.MustCompile(`(?m)^  Question [0-9]+/[0-9]+ \([0-9]+ unanswered\)$`)
var codexQuestionFooter = regexp.MustCompile(`enter to submit answer( \| |\n  )esc to interrupt$`)
var codexApprovalFooter = regexp.MustCompile(`\n  ` + wrappedCodexLabel("Press enter to confirm or esc to cancel") + `$`)
var codexApprovalHeading = regexp.MustCompile(`(?m)^  ` + wrappedCodexLabel("Would you like to run the following command?") + `$`)

// Codex wraps its fixed labels at spaces and indents each continuation.
func wrappedCodexLabel(label string) string {
	return strings.ReplaceAll(regexp.QuoteMeta(label), " ", `(?: |\n  )`)
}

// A question or approval replaces the composer. A choice can have the same
// cursor, › and blank borders as a draft, so check the footer first. A known
// footer with a missing or unfamiliar heading cannot prove any history.
func (s CodexSelection) visibleHistory() ([]string, string) {
	screen := strings.TrimRight(s.Screen, " \n")
	var reason string
	var heading *regexp.Regexp
	switch {
	case codexQuestionFooter.MatchString(screen):
		reason, heading = "input", codexQuestionHeading
	case codexApprovalFooter.MatchString(screen):
		reason, heading = "approval", codexApprovalHeading
	default:
		history, _ := CodexInputBox(s.Screen, s.CursorY)
		return history, ""
	}
	matches := heading.FindAllStringIndex(screen, -1)
	if len(matches) == 0 {
		return nil, reason
	}
	above := screen[:matches[len(matches)-1][0]]
	if !strings.HasSuffix(above, "\n\n") || s.CursorY >= 0 && s.CursorY < strings.Count(above, "\n") {
		return nil, reason
	}
	return strings.Split(above, "\n"), reason
}

func (s CodexSelection) matches(items []Item, thread string, history bool) bool {
	lines, wait := s.visibleHistory()
	if !codexHistoryMatches(items, lines, s.Columns, wait != "") {
		return false
	}
	// A signed history cursor is checked against this same file in page.
	// Fresh reads under an overlay also require its matching live flag.
	return wait == "" || history || s.AcceptWaitCandidate != nil && s.AcceptWaitCandidate(thread, wait)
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
	for _, fileName := range []bool{false, true} {
		answers[renderCodexAnswer(text, columns, fileName)] = true
	}
}

// Codex 0.180 shows a link to a file, labelled with the file's own name, as
// that name alone. Earlier versions, and any other link, show the target.
func renderCodexAnswer(text string, columns int, fileName bool) string {
	rendered := codexFormatting.ReplaceAllStringFunc(text, func(span string) string {
		switch span[0] {
		case '[':
			label, target, _ := strings.Cut(span[1:], "](")
			if fileName && filepath.IsAbs(target) && label == filepath.Base(strings.TrimSuffix(target, ")")) {
				return label
			}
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
	return strings.Join(words, " ")
}

// Codex separates paragraphs and the turn duration with blank lines.
var codexDuration = regexp.MustCompile(`^  Worked for <?\d+[hms](?: \d+[hms])*(?: • \d{1,2}:\d{2}(?: [AP]M)?)?$`)
var codexWorking = regexp.MustCompile(`^• Working \(<?\d+[hms](?: \d+[hms])* • esc to interrupt\)$`)
var codexModeNotice = regexp.MustCompile(`^Model changed to [a-zA-Z0-9._-]+ (?:none|minimal|low|medium|high|xhigh) for (?:Plan|Default) mode\.$`)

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

// CodexPasteHistory returns the text above a verified paste. Long pastes
// collapse to a single placeholder that includes the character count.
func CodexPasteHistory(screen string, y int, prompt string) ([]string, bool) {
	history, box := codexInputBox(screen, y, true)
	if len(box) == 0 || !strings.HasPrefix(box[0], "› ") {
		return nil, false
	}
	placeholder := fmt.Sprintf("› [Pasted Content %d chars]", utf8.RuneCountInString(prompt))
	if len(box) == 1 && box[0] == placeholder {
		return history, true
	}
	return history, codexShowsPrompt(normalizeCodexWhitespace(prompt), box)
}

// CodexSubmitted checks the history above a newly empty composer. A long
// submission can scroll out of view before the next poll.
func CodexSubmitted(before, after []string, prompt string) bool {
	if slices.Equal(before, after) {
		return false
	}
	working := slices.ContainsFunc(after, codexWorking.MatchString) && !slices.ContainsFunc(before, codexWorking.MatchString)
	for i := len(after) - 1; i >= 0; i-- {
		if strings.HasPrefix(after[i], "› ") {
			return codexShowsPrompt(normalizeCodexWhitespace(prompt), after[i:])
		}
	}
	return working
}

// codexShowsPrompt reports whether lines start with all of user's prompt and
// nothing more. A row ends at a space or, in a long path or link, inside a
// word, and blank rows separate paragraphs.
func codexShowsPrompt(user string, lines []string) bool {
	left := user
	for i, line := range lines {
		if left == "" {
			return !strings.HasPrefix(line, "  ") || strings.HasPrefix(strings.TrimSpace(line), "▸ ")
		}
		if i == 0 {
			line = strings.TrimPrefix(line, "› ")
		} else if line != "" && !strings.HasPrefix(line, "  ") {
			return false
		}
		rest, ok := strings.CutPrefix(left, normalizeCodexWhitespace(line))
		if !ok {
			return false
		}
		left = strings.TrimPrefix(rest, " ")
	}
	return left == ""
}

// On a narrow pane Codex pins one line of the prompt above the scrolled
// response. A clipped prompt alone proves nothing. Require the exact preview
// for this width and either a complete answer or the entire visible end of
// the latest answer. Never search the screen for an arbitrary substring.
func codexScrolledTurnMatches(user string, last Item, lines []string, columns int, matchedReply string) bool {
	if user == "" || last.Role != "assistant" || last.Cut {
		return false
	}
	preview := strings.TrimPrefix(lines[0], "› ")
	if preview != user {
		// Two columns for the marker, one for the right margin.
		if columns <= 3 || !strings.HasSuffix(preview, "…") || utf8.RuneCountInString(preview) < 25 ||
			ansi.Truncate(user, columns-3, "…") != preview {
			return false
		}
	}
	answers := map[string]bool{}
	addCodexAnswer(answers, last.Text, columns)
	if matchedReply != "" {
		return answers[matchedReply]
	}
	var rows []string
	working := false
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		if working {
			return false
		}
		if codexWorking.MatchString(line) {
			working = true
			continue
		}
		if !strings.HasPrefix(line, "  ") || strings.HasPrefix(strings.TrimSpace(line), "▸ ") {
			return false
		}
		rows = append(rows, line)
	}
	tail := normalizeCodexWhitespace(strings.Join(rows, " "))
	if len(rows) < 2 || utf8.RuneCountInString(tail) < 96 {
		return false
	}
	for answer := range answers {
		if strings.HasSuffix(answer, " "+tail) {
			return true
		}
	}
	return false
}

// Compare a complete visible message in the current turn. A short
// acknowledgement alone could occur in almost any conversation.
func codexHistoryMatches(items []Item, lines []string, columns int, requirePrompt bool) bool {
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
				addCodexAnswer(previousAnswer, items[i-1].Text, columns)
			}
			break
		}
		if !item.Cut {
			addCodexAnswer(replies, item.Text, columns)
		}
	}
	var matchedReply string
	shortPrompt := false
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		isReply := strings.HasPrefix(line, "• ")
		if !isReply && !strings.HasPrefix(line, "› ") {
			continue
		}
		msg := codexMessageText(lines[i:], isReply)
		substantial := utf8.RuneCountInString(msg) >= 24
		if shortPrompt {
			// Switching modes inserts a Codex notice between the reply and
			// the next prompt. It cannot corroborate the prompt itself.
			if isReply && codexModeNotice.MatchString(msg) {
				continue
			}
			// A short "Continue" during a long turn is insufficient alone.
			// The immediately preceding message must also be a full match.
			return substantial && isReply && previousAnswer[msg]
		}
		if !isReply {
			// A sticky prompt at the top can sit directly above part of a
			// scrolled reply. Require an independent match in that case.
			if i == 0 && matchedReply != "" && normalizeCodexWhitespace(strings.TrimPrefix(line, "› ")) == user {
				return true
			}
			if i == 0 && !requirePrompt && len(items) > 0 && codexScrolledTurnMatches(user, items[len(items)-1], lines, columns, matchedReply) {
				return true
			}
			if user == "" || msg != user && !codexShowsPrompt(user, lines[i:]) {
				return false
			}
			if substantial || matchedReply != "" {
				return true
			}
			shortPrompt = true
			continue
		}
		if matchedReply == "" && substantial && replies[msg] {
			matchedReply = msg
		}
	}
	return matchedReply != "" && !requirePrompt
}
