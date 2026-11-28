// Package conversation identifies agent conversations without ever selecting
// an older conversation by "latest" or by modification time.
package conversation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
// one that can be resumed. Never fall back to --continue.
func ClaudeSaved(cwd, id string) (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	root := os.Getenv("CLAUDE_CONFIG_DIR")
	if root == "" {
		root = filepath.Join(home, ".claude")
	}
	paths := cwdPaths(cwd)
	for _, p := range paths {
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

func cwdPaths(cwd string) []string {
	paths := []string{cwd}
	if real, err := filepath.EvalSymlinks(cwd); err == nil && real != cwd {
		paths = append(paths, real)
	}
	return paths
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func history(agent, cwd string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	var databases []string
	var query string
	switch agent {
	case "codex":
		root := os.Getenv("CODEX_HOME")
		if root == "" {
			root = filepath.Join(home, ".codex")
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
		databases = []string{filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")}
		var uris []string
		for _, p := range cwdPaths(cwd) {
			uris = append(uris, quote("file://"+(&url.URL{Path: p}).EscapedPath()), quote("file://"+p))
		}
		query = `SELECT DISTINCT c.conversation_id AS id FROM conversation_summaries c, json_each(c.workspace_uris) j
WHERE json_valid(c.workspace_uris) AND j.value IN (` + strings.Join(uris, ",") + ")"
	default:
		return nil, fmt.Errorf("cannot discover %s conversations", agent)
	}
	var ids []string
	for _, db := range databases {
		if _, err := os.Stat(db); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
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
