package watcher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

// ConversationState reads only the selected conversation. Native pane state
// takes precedence; this is the fallback for agents without it. Never merge
// old records just because they share the worktree path.
func ConversationState(home, cwd string, ref conversation.Reference) State {
	switch ref.Agent {
	case "claude":
		root := os.Getenv("CLAUDE_CONFIG_DIR")
		if root == "" {
			root = filepath.Join(home, ".claude")
		}
		files, _ := filepath.Glob(filepath.Join(root, "sessions", "*.json"))
		state := Unknown
		for _, file := range files {
			rs, err := parseFile(file)
			if err != nil || rs.SessionID != ref.ID || ref.ID == "" {
				continue
			}
			st := classify(rs)
			if st == Done {
				got := question(cachedParse{rs: rs}, filepath.Join(root, "projects"))
				if got.asks {
					st = NeedsInput
				}
			}
			state = max(state, st)
		}
		return state
	case "antigravity":
		ref, err := conversation.Resolve(ref, cwd)
		if err != nil || ref.ID == "" {
			return Unknown
		}
		db := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
		if _, err := os.Stat(db); err != nil {
			return Unknown
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		id := "'" + strings.ReplaceAll(ref.ID, "'", "''") + "'"
		rows, err := querySQLite(ctx, db,
			"SELECT conversation_id, CASE WHEN not_fully_idle = 1 AND killed = 0 AND CAST(strftime('%s', substr(last_modified_time, 1, 19)) AS INTEGER) > CAST(strftime('%s', 'now') AS INTEGER) - 600 THEN CAST(strftime('%s', 'now') AS INTEGER) * 1000 ELSE CAST(strftime('%s', substr(last_modified_time, 1, 19)) AS INTEGER) * 1000 END FROM conversation_summaries WHERE conversation_id = "+id)
		if err != nil {
			rows, err = querySQLite(ctx, db,
				"SELECT conversation_id, CAST(strftime('%s', substr(last_modified_time, 1, 19)) AS INTEGER) * 1000 FROM conversation_summaries WHERE conversation_id = "+id)
			if err != nil {
				return Unknown
			}
		}
		if updated, ok := rows[ref.ID]; ok {
			if time.Since(time.UnixMilli(updated)) < 10*time.Second {
				return Working
			}
			return Done
		}
	}
	return Unknown
}
