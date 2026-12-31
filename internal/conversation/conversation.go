// Package conversation identifies agent conversations without ever selecting
// an older conversation by "latest" or by modification time, except for
// HasHistory and LatestOpenCode, which serve a revive in a session's own
// worktree, where the latest conversation is the session's.
package conversation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/erickgnclvs/moomux/internal/prompt"
)

// Reference is core-owned persistence. Before is the set of conversations
// excluded when an agent cannot accept a preassigned ID. An exclusion set
// cannot establish ownership of a new conversation; only ID permits resume.
// Generation binds native hook callbacks to the process launched for this attempt.
type Reference struct {
	Agent      string   `json:"agent"`
	ID         string   `json:"id,omitempty"`
	Before     []string `json:"before,omitempty"`
	Generation string   `json:"generation,omitempty"`
}

func New(agent, cwd string) (*Reference, error) {
	r := &Reference{Agent: agent}
	switch agent {
	case "claude", "opencode":
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		r.ID = fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
		if agent == "opencode" {
			r.ID = "ses_" + strings.ReplaceAll(r.ID, "-", "")
		}
	case "codex", "antigravity":
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return nil, err
		}
		r.Generation = fmt.Sprintf("%x", token[:])
		var err error
		r.Before, err = history(agent, cwd)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported agent %q", agent)
	}
	return r, nil
}

// Resolve preserves a pinned identity. Without one, only an unchanged history
// permits another empty launch. Even one new ID may belong to another terminal:
// a failed or unsaved launch gives us no evidence of conversation ownership.
func Resolve(r Reference, cwd string) (Reference, error) {
	if r.ID != "" {
		return r, nil
	}
	ids, err := history(r.Agent, cwd)
	if err != nil {
		return r, err
	}
	var fresh []string
	for _, id := range ids {
		if !slices.Contains(r.Before, id) {
			fresh = append(fresh, id)
		}
	}
	switch len(fresh) {
	case 0:
		return r, nil
	case 1:
		return r, fmt.Errorf("cannot verify ownership of the new %s conversation; resume it explicitly in the agent or use Start fresh", r.Agent)
	default:
		return r, fmt.Errorf("multiple new %s conversations in this worktree; cannot safely choose one", r.Agent)
	}
}

// ClaudeSaved distinguishes a preassigned but still empty conversation from
// one that can be resumed. A pinned (Start fresh) ID never falls back to
// --continue.
func ClaudeSaved(cwd, id string) (bool, error) {
	root, err := claudeDir()
	if err != nil {
		return false, err
	}
	for _, p := range cwdPaths(cwd) {
		encoded := prompt.EncodeCwd(p)
		_, err := os.Stat(filepath.Join(root, "projects", encoded, id+".jsonl"))
		if err == nil {
			return true, nil
		}
		if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

// ClaudeTranscript is the transcript a read-only chat view shows for the
// Claude session in cwd. It may pick by recency where Resolve must not,
// because it never resumes anything, and what it picks among is Claude's
// own per-process record of the conversation each running Claude has open
// (sessions/<pid>.json): the newest one for cwd is the conversation on
// screen, and it follows /clear, which a pinned ID does not. The pinned ID,
// set only by Start fresh, is the fallback when no process record names cwd.
// A live ID's transcript is written only with its first prompt: until then
// the path returned does not exist yet, and the chat is empty, not missing.
// It is never traded for an older pinned one: that would show the wrong
// conversation.
//
// A plain project runs every session in one folder, so cwd alone can name
// a neighbour's Claude. Claude records the tmux pane it runs in
// ("<session>:@<window>.%<pane>"), once, at startup: a record naming
// tmuxSession, or one of its panes (tmux keeps pane ids across a session
// rename, the name in the record goes stale), is this session's and wins;
// any other tmux pane is never used; a record with no pane (an older
// Claude, or one outside tmux) counts only when no record is this session's.
func ClaudeTranscript(cwd, tmuxSession string, panes []string, pinnedID string) (string, error) {
	return claudeTranscript(cwd, tmuxSession, panes, pinnedID, "")
}

// ClaudePaneTranscript requires a unique live record for the exact pane.
// A pinned conversation, a session name or a shared cwd is fine for display
// but cannot authorize editing a particular input box.
func ClaudePaneTranscript(cwd, pane string) (string, error) {
	if pane == "" {
		return "", errors.New("missing Claude pane")
	}
	return claudeTranscript(cwd, "", []string{pane}, "", pane)
}

func claudeTranscript(cwd, tmuxSession string, panes []string, pinnedID, requiredPane string) (string, error) {
	root, err := claudeDir()
	if err != nil {
		return "", err
	}
	paths := cwdPaths(cwd)
	// rank: 1 is this session's (by name or pane), 0 names none; newest is within rank.
	id, rank, newest, liveCWD := pinnedID, -1, int64(-1), ""
	for _, live := range ClaudeRunning() {
		if !slices.Contains(paths, filepath.Clean(live.CWD)) {
			continue
		}
		if requiredPane != "" {
			if !strings.HasSuffix(live.Tmux, "."+requiredPane) {
				continue
			}
			if id != "" {
				return "", errors.New("ambiguous Claude pane")
			}
		}
		r := 0
		if live.Tmux != "" {
			name, _, _ := strings.Cut(live.Tmux, ":")
			pane := live.Tmux[strings.LastIndex(live.Tmux, ".")+1:]
			// ponytail: a pane moved into another session (join-pane) still
			// counts here by its old name; check panes alone if that matters.
			if name != tmuxSession && !slices.Contains(panes, pane) {
				continue
			}
			r = 1
		}
		if r > rank || r == rank && live.UpdatedAt > newest {
			id, rank, newest, liveCWD = live.SessionID, r, live.UpdatedAt, filepath.Clean(live.CWD)
		}
	}
	// The ID becomes a file name: one that is not a bare name names nothing.
	if id != "" && filepath.Base(id) == id && id != ".." {
		for _, p := range paths {
			t := filepath.Join(root, "projects", prompt.EncodeCwd(p), id+".jsonl")
			if _, err := os.Stat(t); err == nil {
				return t, nil
			}
		}
		// Claude writes it under the cwd it recorded.
		if liveCWD != "" {
			return filepath.Join(root, "projects", prompt.EncodeCwd(liveCWD), id+".jsonl"), nil
		}
	}
	return "", errors.New("no claude conversation found for this session")
}

// ClaudeRecord is a running Claude's own record of the conversation it has
// open (sessions/<pid>.json). It follows /clear, and Claude deletes it on exit.
type ClaudeRecord struct {
	CWD       string `json:"cwd"`
	SessionID string `json:"sessionId"`
	UpdatedAt int64  `json:"updatedAt"`
	PID       int    `json:"pid"`
	Version   string `json:"version"`
	Status    string `json:"status"`
	Tmux      string `json:"tmux"` // "<session>:@<window>.%<pane>", recorded once at startup
}

// InTurn reports whether this Claude is alive and may still be writing. A
// killed Claude leaves its record behind saying "busy", so the process
// counts too. "shell" is a finished turn with a command still running.
func (r ClaudeRecord) InTurn() bool {
	return r.Status != "idle" && r.Status != "shell" &&
		r.PID > 0 && !errors.Is(syscall.Kill(r.PID, 0), syscall.ESRCH)
}

// ClaudeSettings is the user's Claude Code settings file.
func ClaudeSettings() (string, error) {
	root, err := claudeDir()
	return filepath.Join(root, "settings.json"), err
}

// ClaudeRunning lists the records of every running Claude.
func ClaudeRunning() []ClaudeRecord {
	root, err := claudeDir()
	if err != nil {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(root, "sessions", "*.json"))
	var out []ClaudeRecord
	for _, f := range files {
		data, err := os.ReadFile(f)
		var r ClaudeRecord
		// Half-written (Claude mid-save) or foreign files are skipped.
		if err != nil || json.Unmarshal(data, &r) != nil || r.SessionID == "" {
			continue
		}
		out = append(out, r)
	}
	return out
}

// HasHistory reports whether agent recorded any conversation in cwd, which
// is what an agent's own "continue the latest here" option picks from. That
// latest is the session's own only when cwd is its own worktree: in a shared
// folder it may be a neighbour's.
func HasHistory(agent, cwd string) (bool, error) {
	if agent != "claude" {
		ids, err := history(agent, cwd)
		return len(ids) > 0, err
	}
	root, err := claudeDir()
	if err != nil {
		return false, err
	}
	for _, p := range cwdPaths(cwd) {
		entries, _ := os.ReadDir(filepath.Join(root, "projects", prompt.EncodeCwd(p)))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".jsonl") {
				return true, nil
			}
		}
	}
	return false, nil
}

// LatestOpenCode returns the newest top-level OpenCode session in cwd, or
// "". OpenCode's own --continue picks per project, and every worktree of a
// repo is one project to it, so a sibling worktree's session could win.
func LatestOpenCode(cwd string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	db := prompt.OpenCodeDB(home)
	if _, err := os.Stat(db); err != nil {
		return "" // sqlite3 would create an empty database here
	}
	var dirs []string
	for _, p := range cwdPaths(cwd) {
		dirs = append(dirs, quote(p))
	}
	where := " WHERE directory IN (" + strings.Join(dirs, ",") + ") AND parent_id IS NULL ORDER BY time_updated DESC LIMIT 1"
	// v2 first; a table or column this install lacks fails that query only.
	for _, table := range []string{"session_v2", "session"} {
		if ids, err := queryIDs(db, "SELECT id FROM "+table+where); err == nil && len(ids) > 0 {
			return ids[0]
		}
	}
	return ""
}

// OpenCodeShown is the OpenCode v2 conversation in cwd that paneTitle, the
// terminal title OpenCode sets, names. It is "" unless exactly one fits.
func OpenCodeShown(cwd, paneTitle string) string {
	title, ok := strings.CutPrefix(paneTitle, "OC | ")
	home, err := os.UserHomeDir()
	if !ok || err != nil {
		return ""
	}
	var dirs []string
	for _, p := range cwdPaths(cwd) {
		dirs = append(dirs, quote(p))
	}
	match := "title = " + quote(title)
	// A long title may be cut short on the pane.
	if head, cut := strings.CutSuffix(strings.TrimSuffix(title, "…"), "..."); (cut || head != title) && head != "" {
		match = "(" + match + " OR instr(title, " + quote(head) + ") = 1)"
	}
	db := prompt.OpenCodeDB(home)
	if _, err := os.Stat(db); err != nil {
		return "" // sqlite3 would create an empty database here
	}
	ids, err := queryIDs(db, "SELECT id FROM session_v2 WHERE parent_id IS NULL AND directory IN ("+strings.Join(dirs, ",")+") AND "+match)
	if err != nil || len(ids) != 1 {
		return ""
	}
	return ids[0]
}

// OpenCodeFolder is the directory the OpenCode v2 conversation id started in,
// or "".
func OpenCodeFolder(id string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	db := prompt.OpenCodeDB(home)
	if _, err := os.Stat(db); err != nil {
		return ""
	}
	dirs, err := queryIDs(db, "SELECT directory AS id FROM session_v2 WHERE id = "+quote(id))
	if err != nil || len(dirs) != 1 {
		return ""
	}
	return dirs[0]
}

// CodexFolder is the directory Codex thread id started in, or "".
func CodexFolder(id string) string {
	return codexFolder(id, id)
}

// CodexRolloutFolder checks the metadata of the segment held by the live writer.
func CodexRolloutFolder(path string) string {
	key := CodexRolloutKey(path)
	id, _, segmented := strings.Cut(key, "_")
	if !segmented {
		return CodexFolder(id)
	}
	return codexFolder(id, key)
}

func codexFolder(id, key string) string {
	if id == "" {
		return ""
	}
	home, err := CodexHome()
	if err != nil {
		return ""
	}
	paths, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*-"+key+".jsonl"))
	if len(paths) != 1 || CodexRolloutID(paths[0]) != id {
		return ""
	}
	f, err := os.Open(paths[0])
	if err != nil {
		return ""
	}
	defer f.Close()
	var meta struct {
		Payload struct{ ID, CWD string }
	}
	if json.NewDecoder(f).Decode(&meta) != nil || meta.Payload.ID != id {
		return ""
	}
	return meta.Payload.CWD
}

// LatestAntigravity returns the newest top-level Antigravity conversation in
// cwd, or "". Antigravity's own --continue falls back to parent/child
// directories, so querying conversation_summaries.db for cwd directly keeps
// revives scoped to this worktree and skips subagent rows (non_top_level = 1).
func LatestAntigravity(cwd string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	db := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
	info, err := os.Stat(db)
	if err != nil || (info.Mode().IsRegular() && info.Size() == 0) {
		return ""
	}
	in := strings.Join(antigravityURIs(cwd), ",")
	base := `SELECT c.conversation_id AS id FROM conversation_summaries c, json_each(c.workspace_uris) j
WHERE json_valid(c.workspace_uris) AND j.value IN (` + in + `)`
	order := ` ORDER BY datetime(substr(c.last_modified_time, 1, 19)) DESC, c.conversation_id DESC LIMIT 1`
	ids, err := queryIDs(db, base+` AND c.non_top_level = 0`+order)
	if err != nil && isMissingColumn(err) {
		ids, err = queryIDs(db, base+order)
	}
	if err == nil && len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func antigravityURIs(cwd string) []string {
	var uris []string
	for _, p := range cwdPaths(cwd) {
		uris = append(uris, quote("file://"+(&url.URL{Path: p}).EscapedPath()), quote("file://"+p))
	}
	return uris
}

func isMissingColumn(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && strings.Contains(string(exit.Stderr), "no such column")
}

const rolloutUUID = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`

var rolloutName = regexp.MustCompile(`^rollout-.+-(` + rolloutUUID + `(?:_` + rolloutUUID + `)?)\.jsonl$`)

// CodexRolloutKey includes the optional segment UUID. Older segments can
// coexist with the live one and must never supply its messages.
func CodexRolloutKey(path string) string {
	match := rolloutName.FindStringSubmatch(filepath.Base(path))
	if match == nil {
		return ""
	}
	return match[1]
}

// CodexRolloutID is the thread ID used by the writer lock and session metadata.
func CodexRolloutID(path string) string {
	id, _, _ := strings.Cut(CodexRolloutKey(path), "_")
	return id
}

// CodexHome locates both the daemon's process record and its session files.
// Mixing homes would let a client of one server name another server's files.
func CodexHome() (string, error) {
	if root := os.Getenv("CODEX_HOME"); root != "" {
		return root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

func claudeDir() (string, error) {
	if root := os.Getenv("CLAUDE_CONFIG_DIR"); root != "" {
		return root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

func cwdPaths(cwd string) []string {
	paths := []string{cwd}
	if real, err := filepath.EvalSymlinks(cwd); err == nil && real != cwd {
		paths = append(paths, real)
	}
	return paths
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func history(agent, cwd string) ([]string, error) {
	var databases []string
	var query string
	switch agent {
	case "codex":
		root, err := CodexHome()
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(root)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, entry := range entries {
			if match, _ := filepath.Match("state_*.sqlite", entry.Name()); match {
				databases = append(databases, filepath.Join(root, entry.Name()))
			}
		}
		var paths []string
		for _, p := range cwdPaths(cwd) {
			paths = append(paths, quote(p))
		}
		query = "SELECT id FROM threads WHERE cwd IN (" + strings.Join(paths, ",") + ")"
	case "antigravity":
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		databases = []string{filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")}
		query = `SELECT DISTINCT c.conversation_id AS id FROM conversation_summaries c, json_each(c.workspace_uris) j
WHERE json_valid(c.workspace_uris) AND j.value IN (` + strings.Join(antigravityURIs(cwd), ",") + ")"
	default:
		return nil, fmt.Errorf("cannot discover %s conversations", agent)
	}
	var ids []string
	for _, db := range databases {
		info, err := os.Stat(db)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// An empty state file has no schema or saved conversations yet.
		if info.Mode().IsRegular() && info.Size() == 0 {
			continue
		}
		rows, err := queryIDs(db, query)
		if err != nil {
			return nil, fmt.Errorf("read %s conversation history: %w", agent, err)
		}
		ids = append(ids, rows...)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func queryIDs(db, query string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sqlite3", "-readonly", "-json", db, query)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		return nil, nil
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ID == "" {
			return nil, fmt.Errorf("conversation has no ID")
		}
		ids = append(ids, row.ID)
	}
	return ids, nil
}
