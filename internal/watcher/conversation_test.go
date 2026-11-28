package watcher

import (
	"os"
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
