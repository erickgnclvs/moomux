package chat

import (
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

// Older readers recognize the prefix. New ones can suggest the read-only
// recovery step when they know the server can use the Session tab.
var errCodexStatus = errors.New("cannot verify the saved Codex thread: show /status in Codex")

// CodexDaemonMessages needs a live top-level CLI writer in this worktree.
// An ID shown by Codex itself can disambiguate two writers. Without that
// ID, the pane must corroborate a single writer, never pick between them.
func CodexDaemonMessages(paths []string, cwd, screen string) (CodexPage, error) {
	shown := codexStatusID(screen)
	candidates := make(map[string]string)
	for _, path := range paths {
		id := conversation.CodexRolloutID(path)
		if shown != "" && id != shown {
			continue
		}
		if !filepath.IsAbs(path) || candidates[id] != "" {
			return CodexPage{}, errUnverified
		}
		candidates[id] = path
	}
	page, err := readCodex(cwd, candidates, true)
	if err != nil {
		return CodexPage{}, err
	}
	if shown == "" && !codexPaneMatches(page.Items, screen) {
		return CodexPage{}, errCodexStatus
	}
	return page, nil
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

// Compare a complete visible message in the current turn. Ignore the input
// box and short acknowledgements that could occur in almost any conversation.
func codexPaneMatches(items []Item, screen string) bool {
	lines := strings.Split(screen, "\n")
	// Codex draws two rules around its composer. Use neither a draft nor
	// a suggested next prompt as evidence that a message has been sent.
	rules := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "────────") {
			rules++
			if rules == 2 {
				lines = lines[:i]
				break
			}
		}
	}
	if rules != 2 {
		return false
	}
	normalize := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	var user string
	replies := map[string]bool{}
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Role == "user" {
			if !item.Cut {
				user = normalize(item.Text)
			}
			break
		}
		if !item.Cut {
			replies[normalize(item.Text)] = true
		}
	}
	matchedReply := false
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !strings.HasPrefix(line, "› ") && !strings.HasPrefix(line, "• ") {
			continue
		}
		end := i + 1
		for end < len(lines) && strings.HasPrefix(lines[end], "  ") {
			// Codex groups the tool summary under the preceding message.
			if next := strings.TrimSpace(lines[end]); next == "" || strings.HasPrefix(next, "▸ ") {
				break
			}
			end++
		}
		_, body, _ := strings.Cut(strings.Join(lines[i:end], " "), " ")
		msg := normalize(body)
		substantial := utf8.RuneCountInString(msg) >= 24
		if strings.HasPrefix(line, "› ") {
			// A sticky prompt at the top can sit directly above part of a
			// scrolled reply. Require an independent match in that case.
			if i == 0 && matchedReply && normalize(strings.TrimPrefix(line, "› ")) == user {
				return true
			}
			return user != "" && msg == user && (substantial || matchedReply)
		}
		if substantial && replies[msg] {
			matchedReply = true
		}
	}
	return matchedReply
}
