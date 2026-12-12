package chat

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var codexUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var errUnverified = errors.New("cannot verify the saved Codex thread")

// CodexPage is a bounded snapshot of text in a verified Codex thread.
type CodexPage struct {
	Thread string `json:"thread"`
	More   bool   `json:"more"`
	Items  []Item `json:"items"`
}

// CodexMessages only reads the session's pinned rollout. A directory can
// contain many threads. Neither mtime nor a matching cwd selects one.
func CodexMessages(id, cwd string) (CodexPage, error) {
	return codexMessages(id, cwd, "")
}

// CodexMessagesForRollout checks that the file found through the live process
// is the same file we read under the Codex sessions root.
func CodexMessagesForRollout(path, cwd string) (CodexPage, error) {
	const idLength = 36
	name, ok := strings.CutSuffix(filepath.Base(path), ".jsonl")
	start := len(name) - idLength
	if !ok || !filepath.IsAbs(path) || !strings.HasPrefix(name, "rollout-") || start < 1 || name[start-1] != '-' {
		return CodexPage{}, errUnverified
	}
	return codexMessages(name[start:], cwd, path)
}

func codexMessages(id, cwd, livePath string) (CodexPage, error) {
	if !codexUUID.MatchString(id) || !filepath.IsAbs(cwd) {
		return CodexPage{}, errUnverified
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return CodexPage{}, errUnverified
		}
		home = filepath.Join(dir, ".codex")
	}
	root, err := os.OpenRoot(filepath.Join(home, "sessions"))
	if err != nil {
		return CodexPage{}, errUnverified
	}
	defer root.Close()
	paths, err := fs.Glob(root.FS(), "*/*/*/rollout-*-"+id+".jsonl")
	if err != nil || len(paths) != 1 {
		return CodexPage{}, errUnverified
	}
	name := filepath.FromSlash(paths[0])
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return CodexPage{}, errUnverified
	}
	file, err := root.Open(name)
	if err != nil {
		return CodexPage{}, errUnverified
	}
	defer file.Close()
	if livePath != "" {
		live, err := os.Stat(livePath)
		opened, statErr := file.Stat()
		if err != nil || statErr != nil || !os.SameFile(live, opened) {
			return CodexPage{}, errUnverified
		}
	}
	// Check metadata on the same descriptor from which messages will be read.
	var meta struct {
		Type    string
		Payload struct{ ID, CWD string }
	}
	header, err := bufio.NewReaderSize(file, 256<<10).ReadSlice('\n')
	if err != nil || json.Unmarshal(header, &meta) != nil || meta.Type != "session_meta" || meta.Payload.ID != id || !filepath.IsAbs(meta.Payload.CWD) {
		return CodexPage{}, errUnverified
	}
	expected, err := os.Stat(cwd)
	if err != nil || !expected.IsDir() {
		return CodexPage{}, errUnverified
	}
	actual, err := os.Stat(meta.Payload.CWD)
	if err != nil || !os.SameFile(expected, actual) {
		return CodexPage{}, errUnverified
	}
	return recentCodex(file, id, info.Size())
}

// Limit work on large transcripts. A leading fragment, an unfinished write,
// tool output, hidden reasoning and raw response items never enter the UI.
func recentCodex(file *os.File, id string, size int64) (CodexPage, error) {
	const limit = 4 << 20
	const count = 100
	start := max(int64(0), size-limit)
	data, err := io.ReadAll(io.NewSectionReader(file, start, size-start))
	if err != nil {
		return CodexPage{}, errUnverified
	}
	result := CodexPage{Thread: id, More: start > 0, Items: []Item{}}
	offset := start
	for len(data) > 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !complete {
			break
		}
		data = rest
		pos := offset
		offset += int64(len(line) + 1)
		if pos == start {
			continue
		}
		var entry struct {
			Type    string
			Payload struct{ Type, Message string }
		}
		if json.Unmarshal(line, &entry) != nil || entry.Type != "event_msg" || entry.Payload.Message == "" {
			continue
		}
		var role string
		switch entry.Payload.Type {
		case "user_message":
			role = "user"
		case "agent_message":
			role = "assistant"
		default:
			continue
		}
		text, cut := capText(entry.Payload.Message)
		item := Item{ID: strconv.FormatInt(pos, 10), Kind: "text", Role: role, Text: text, Cut: cut}
		result.Items = append(result.Items, item)
	}
	if len(result.Items) > count {
		result.More = true
		result.Items = result.Items[len(result.Items)-count:]
	}
	return result, nil
}
