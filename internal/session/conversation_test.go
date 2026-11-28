package session

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

func TestBindConversationRequiresLaunchOwnership(t *testing.T) {
	store := &Store{Path: filepath.Join(t.TempDir(), "sessions.json")}
	s := Session{ID: "demo:fresh", Agent: "codex", WorktreePath: t.TempDir(),
		Conversation: &conversation.Reference{Agent: "codex", Generation: "current", Before: []string{"old"}}}
	if err := store.Put(s); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ agent, token, id, cwd string }{
		{"codex", "stale", "new", s.WorktreePath},
		{"antigravity", "current", "new", s.WorktreePath},
		{"codex", "current", "new", "/other/workspace"},
		{"codex", "current", "old", s.WorktreePath},
		{"codex", "current", "", s.WorktreePath},
	} {
		if err := store.BindConversation(s.ID, tc.agent, tc.token, tc.id, []string{tc.cwd}); err == nil {
			t.Fatalf("accepted invalid binding %+v", tc)
		}
		got, _ := store.Get(s.ID)
		if !reflect.DeepEqual(got, s) {
			t.Fatalf("refused binding mutated session: %+v", got)
		}
	}
	if err := store.BindConversation(s.ID, "codex", "current", "owned", []string{s.WorktreePath}); err != nil {
		t.Fatal(err)
	}
	if err := store.BindConversation(s.ID, "codex", "current", "nested-agent", []string{s.WorktreePath}); err == nil {
		t.Fatal("a nested agent replaced the root conversation")
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	got, _ := store.Get(s.ID)
	if got.Conversation.ID != "owned" {
		t.Fatalf("bound ID was not durable: %+v", got.Conversation)
	}
}
