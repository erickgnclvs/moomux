package chat

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

var codexUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var errUnverified = errors.New("cannot verify the saved Codex thread")

// CodexPage is a bounded snapshot of text in a verified Codex thread.
type CodexPage struct {
	// Only an independent check against the live server can enable the composer.
	ReplyToken string                `json:"reply_token,omitempty"`
	ReplyBusy  bool                  `json:"reply_busy,omitempty"`
	Thread     string                `json:"thread"`
	More       bool                  `json:"more"`
	Items      []Item                `json:"items"`
	Choices    []CodexChoice         `json:"choices,omitempty"`
	Actions    map[string]TurnAction `json:"actions,omitempty"`
}

// TurnAction permits an operation on the active turn verified by the core.
type TurnAction struct {
	Token string `json:"token"`
}

// CodexMessages only reads the session's pinned rollout. A directory can
// contain many threads. Neither mtime nor a matching cwd selects one.
func CodexMessages(id, cwd string) (CodexPage, error) {
	return readCodex(cwd, map[string]string{id: ""}, nil)
}

// CodexMessagesForRollout checks that the file found through the live process
// is the same file we read under the Codex sessions root.
func CodexMessagesForRollout(path, cwd string) (CodexPage, error) {
	if !filepath.IsAbs(path) {
		return CodexPage{}, errUnverified
	}
	return readCodex(cwd, map[string]string{conversation.CodexRolloutID(path): path}, nil)
}

var errOtherCodex = errors.New("not a top-level Codex terminal chat in this worktree")

// The map gives the observed path for each thread ID, empty for a saved
// binding. Walk the sessions tree once even if a daemon has many writers.
// Only read message bodies after finding one eligible transcript.
func readCodex(cwd string, candidates map[string]string, selection *CodexSelection) (CodexPage, error) {
	if len(candidates) == 0 || !filepath.IsAbs(cwd) {
		return CodexPage{}, errUnverified
	}
	pattern := "*/*/*/rollout-*.jsonl"
	for id := range candidates {
		if !codexUUID.MatchString(id) {
			return CodexPage{}, errUnverified
		}
		if len(candidates) == 1 {
			pattern = "*/*/*/rollout-*-" + id + ".jsonl"
		}
	}
	expected, err := os.Stat(cwd)
	if err != nil || !expected.IsDir() {
		return CodexPage{}, errUnverified
	}
	home, err := conversation.CodexHome()
	if err != nil {
		return CodexPage{}, errUnverified
	}
	root, err := os.OpenRoot(filepath.Join(home, "sessions"))
	if err != nil {
		return CodexPage{}, errUnverified
	}
	defer root.Close()
	paths, err := fs.Glob(root.FS(), pattern)
	if err != nil {
		return CodexPage{}, errUnverified
	}
	names := make(map[string]string)
	for _, path := range paths {
		id := conversation.CodexRolloutID(path)
		if _, ok := candidates[id]; !ok {
			continue
		}
		if names[id] != "" {
			return CodexPage{}, errUnverified
		}
		names[id] = filepath.FromSlash(path)
	}
	if len(names) != len(candidates) {
		return CodexPage{}, errUnverified
	}

	var selected *os.File
	var matches []CodexChoice
	for id, name := range names {
		info, err := root.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			return CodexPage{}, errUnverified
		}
		file, err := root.Open(name)
		if err != nil {
			return CodexPage{}, errUnverified
		}
		started, err := verifyCodex(file, id, candidates[id], expected, selection != nil)
		if err != nil {
			file.Close()
			if errors.Is(err, errOtherCodex) {
				continue
			}
			return CodexPage{}, err
		}
		ts, _ := time.Parse(time.RFC3339Nano, started)
		matches = append(matches, CodexChoice{Thread: id, StartedAt: ts.UTC()})
		if selected != nil {
			file.Close()
			if selection == nil || !selection.AllowChoices {
				return CodexPage{}, errCodexStatus
			}
			continue
		}
		selected = file
		defer file.Close()
	}
	if selected == nil {
		return CodexPage{}, errUnverified
	}
	if len(matches) > 1 {
		return codexChoices(home, matches), nil
	}
	info, err := selected.Stat()
	if err != nil {
		return CodexPage{}, errUnverified
	}
	page, err := recentCodex(selected, matches[0].Thread, info.Size())
	if err != nil {
		return CodexPage{}, err
	}
	if selection != nil && selection.Choice == "" && !codexPaneMatches(page.Items, *selection) {
		if selection.AllowChoices {
			return codexChoices(home, matches), nil
		}
		return CodexPage{}, errCodexStatus
	}
	return page, nil
}

func verifyCodex(file *os.File, id, livePath string, expected os.FileInfo, shared bool) (string, error) {
	if livePath != "" {
		live, err := os.Stat(livePath)
		opened, statErr := file.Stat()
		if err != nil || statErr != nil || !os.SameFile(live, opened) {
			return "", errUnverified
		}
	}
	// Check metadata on the same descriptor from which messages will be read.
	var meta struct {
		Type    string
		Payload struct {
			ID, CWD, Originator, Timestamp string
			Source                         json.RawMessage
			ThreadSource                   string `json:"thread_source"`
		}
	}
	header, err := bufio.NewReaderSize(file, 256<<10).ReadSlice('\n')
	if err != nil || json.Unmarshal(header, &meta) != nil || meta.Type != "session_meta" || meta.Payload.ID != id || !filepath.IsAbs(meta.Payload.CWD) {
		return "", errUnverified
	}
	if shared {
		// The app server records "vscode" even for its terminal clients.
		// Require the TUI originator and a user thread in either case.
		source := string(meta.Payload.Source)
		if (source != `"cli"` && source != `"vscode"`) || meta.Payload.ThreadSource != "user" || meta.Payload.Originator != "codex-tui" {
			return "", errOtherCodex
		}
	}
	actual, err := os.Stat(meta.Payload.CWD)
	if err != nil || !os.SameFile(expected, actual) {
		if shared {
			return "", errOtherCodex
		}
		return "", errUnverified
	}
	return meta.Payload.Timestamp, nil
}

// Tool output sometimes pushes even the current prompt out of the last
// 4 MiB. Extend the read once in that case. Walk complete rows backwards
// so the limit on returned messages also bounds the number kept in memory.
func recentCodex(file *os.File, id string, size int64) (CodexPage, error) {
	const count = 100
	result := CodexPage{Thread: id, Items: []Item{}}
	haveUser := false
	end := size
scan:
	for _, window := range []int64{4 << 20, 16 << 20} {
		start := max(0, size-window)
		result.More = start > 0
		data := make([]byte, end-start)
		if _, err := file.ReadAt(data, start); err != nil {
			return CodexPage{}, errUnverified
		}
		// Skip an unfinished write. The first record may be a fragment
		// (or the header), so include it again if we extend the window.
		for i := bytes.LastIndexByte(data, '\n'); i >= 0; {
			j := bytes.LastIndexByte(data[:i], '\n')
			if j < 0 {
				end = start + int64(i) + 1
				break
			}
			line := data[j+1 : i]
			i = j
			role, message := codexMessage(line, id)
			if message == "" {
				continue
			}
			if len(result.Items) == count {
				result.More = true
				break scan
			}
			haveUser = haveUser || role == "user"
			text, cut := capText(message)
			pos := strconv.FormatInt(start+int64(j)+1, 10)
			result.Items = append(result.Items, Item{ID: pos, Kind: "text", Role: role, Text: text, Cut: cut})
		}
		if haveUser || start == 0 {
			break
		}
	}
	slices.Reverse(result.Items)
	return result, nil
}

// Codex writes user_message and agent_message in legacy history, and
// item_completed in paginated history. Only the latter carries a thread ID.
// Neither needs the parallel response_item stream used for model input.
func codexMessage(line []byte, thread string) (role, text string) {
	// Avoid decoding megabytes of tool output and model input on refresh.
	if !bytes.Contains(line, []byte(`"event_msg"`)) {
		return "", ""
	}
	var entry struct {
		Type    string
		Payload struct {
			Type, Message string
			ThreadID      string `json:"thread_id"`
			Item          struct {
				Type, Phase string
				Content     []struct{ Type, Text string }
				Moderation  struct {
					Moderated bool
					Display   *struct{ Mode string }
				}
			}
		}
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "event_msg" {
		return "", ""
	}
	event := entry.Payload
	if event.ThreadID != "" && event.ThreadID != thread {
		return "", ""
	}
	switch event.Type {
	case "user_message":
		return "user", event.Message
	case "agent_message":
		return "assistant", event.Message
	case "item_completed":
		if event.ThreadID == "" {
			return "", ""
		}
	default:
		return "", ""
	}

	item := event.Item
	var contentType string
	switch item.Type {
	case "UserMessage":
		role, contentType = "user", "text"
	case "AgentMessage":
		if item.Phase != "" && item.Phase != "commentary" && item.Phase != "final_answer" {
			return "", ""
		}
		if m := item.Moderation; m.Moderated || (m.Display != nil && m.Display.Mode != "show") {
			return "", ""
		}
		role, contentType = "assistant", "Text"
	default:
		return "", ""
	}
	var message strings.Builder
	for _, part := range item.Content {
		if part.Type == contentType {
			message.WriteString(part.Text)
		}
	}
	return role, message.String()
}
