package watcher

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

func TestConversationStateIgnoresOldSameWorktreeRecords(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old.json"), []byte(`{"cwd":"/work","sessionId":"old","status":"waiting"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := conversation.Reference{Agent: "claude", ID: "fresh"}
	if got := ConversationState(home, "/work", ref); got != Unknown {
		t.Fatalf("old state leaked into fresh conversation: %s", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "fresh.json"), []byte(`{"cwd":"/work","sessionId":"fresh","status":"busy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ConversationState(home, "/work", ref); got != Working {
		t.Fatalf("fresh state = %s", got)
	}
}

func TestConversationStateAntigravityRespectsActiveAndStaleness(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}
	home := t.TempDir()
	db := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	schema := `CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		last_modified_time TEXT NOT NULL,
		workspace_uris TEXT NOT NULL,
		not_fully_idle INTEGER NOT NULL DEFAULT 0,
		killed INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO conversation_summaries VALUES
		('active-long-turn', datetime('now','-2 minutes') || ' -0000 UTC', '["file:///wt"]', 1, 0),
		('stuck-parked', datetime('now','-2 hours') || '+00:00', '["file:///wt"]', 1, 0),
		('idle', datetime('now','-2 minutes') || '+00:00', '["file:///wt"]', 0, 0);`
	if out, err := exec.Command(sqlite3, db, schema).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}

	if got := ConversationState(home, "/wt", conversation.Reference{Agent: "antigravity", ID: "active-long-turn"}); got != Working {
		t.Fatalf("active-long-turn = %s, want Working", got)
	}
	if got := ConversationState(home, "/wt", conversation.Reference{Agent: "antigravity", ID: "stuck-parked"}); got != Done {
		t.Fatalf("stuck-parked = %s, want Done", got)
	}
	if got := ConversationState(home, "/wt", conversation.Reference{Agent: "antigravity", ID: "idle"}); got != Done {
		t.Fatalf("idle = %s, want Done", got)
	}
}
