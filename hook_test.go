package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
)

func TestBindConversationNativePayloads(t *testing.T) {
	for _, agent := range []string{"codex", "antigravity"} {
		t.Run(agent, func(t *testing.T) {
			store := &session.Store{Path: filepath.Join(t.TempDir(), "sessions.json")}
			s := session.Session{ID: "demo:fresh", Agent: agent, WorktreePath: t.TempDir(),
				Conversation: &conversation.Reference{Agent: agent, Generation: "this-launch"}}
			if err := store.Put(s); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MOOMUX_FRESH_STORE", store.Path)
			t.Setenv("MOOMUX_FRESH_ID", s.ID)
			t.Setenv("MOOMUX_FRESH_GENERATION", "this-launch")
			var payload any = map[string]any{"session_id": "native-id", "cwd": s.WorktreePath}
			if agent == "antigravity" {
				payload = map[string]any{"conversationId": "native-id", "workspacePaths": []string{s.WorktreePath}}
			}
			data, _ := json.Marshal(payload)
			if err := bindConversationHook(agent, strings.NewReader(string(data))); err != nil {
				t.Fatal(err)
			}
			if err := store.Reload(); err != nil {
				t.Fatal(err)
			}
			got, _ := store.Get(s.ID)
			if got.Conversation.ID != "native-id" {
				t.Fatalf("native identity was not bound: %+v", got.Conversation)
			}
		})
	}
}

func TestBindConversationAntigravityAcceptsCWDFallback(t *testing.T) {
	store := &session.Store{Path: filepath.Join(t.TempDir(), "sessions.json")}
	s := session.Session{ID: "demo:fresh", Agent: "antigravity", WorktreePath: t.TempDir(),
		Conversation: &conversation.Reference{Agent: "antigravity", Generation: "this-launch"}}
	if err := store.Put(s); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOOMUX_FRESH_STORE", store.Path)
	t.Setenv("MOOMUX_FRESH_ID", s.ID)
	t.Setenv("MOOMUX_FRESH_GENERATION", "this-launch")
	data, _ := json.Marshal(map[string]any{"conversationId": "native-id", "cwd": s.WorktreePath})
	if err := bindConversationHook("antigravity", strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	got, _ := store.Get(s.ID)
	if got.Conversation.ID != "native-id" {
		t.Fatalf("cwd fallback did not bind conversation: %+v", got.Conversation)
	}
}

// A Claude session started before the hooks were removed keeps running
// them until it restarts: they must succeed, and leave nothing behind.
func TestRunHookClaudeIsANoOp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, action := range []string{"set", "clear"} {
		if err := runHook([]string{"claude", action}); err != nil {
			t.Fatalf("moomux hook claude %s: %v", action, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("hook wrote under ~/.claude: stat err = %v", err)
	}
}

func TestHandleCodexHookSetWritesMarker(t *testing.T) {
	home := t.TempDir()
	payload := `{"cwd":"/wt/a"}`
	if err := handleCodexHook("set", strings.NewReader(payload), home); err != nil {
		t.Fatalf("handleCodexHook set: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".codex", "moomux-notify"))
	if err != nil {
		t.Fatalf("read marker dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly one marker file, got %v", entries)
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "moomux-notify", entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "needs-input") || !strings.Contains(string(data), "/wt/a") {
		t.Fatalf("unexpected marker contents: %s", data)
	}
}

func TestHandleCodexHookClearRemovesMarker(t *testing.T) {
	home := t.TempDir()
	if err := handleCodexHook("set", strings.NewReader(`{"cwd":"/wt/a"}`), home); err != nil {
		t.Fatalf("handleCodexHook set: %v", err)
	}
	if err := handleCodexHook("clear", strings.NewReader(`{"cwd":"/wt/a"}`), home); err != nil {
		t.Fatalf("handleCodexHook clear: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".codex", "moomux-notify"))
	if err != nil {
		t.Fatalf("read marker dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected marker removed, dir has %v", entries)
	}
}

func TestHandleCodexHookRejectsMissingCWD(t *testing.T) {
	home := t.TempDir()
	if err := handleCodexHook("set", strings.NewReader(`{"session_id":"sess1"}`), home); err == nil {
		t.Fatal("expected an error for missing cwd")
	}
}

func TestRunHookRejectsBadArgs(t *testing.T) {
	cases := [][]string{
		nil,
		{"claude"},
		{"claude", "nope"},
		{"unsupported-agent", "set"},
	}
	for _, args := range cases {
		if err := runHook(args); err == nil {
			t.Fatalf("expected an error for args %v", args)
		}
	}
}
