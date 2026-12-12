package ipc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
)

func TestCodexMessages(t *testing.T) {
	const id = "019a1234-0000-7000-8000-000000000111"
	const other = "019a1234-0000-7000-8000-000000000222"
	root, work := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", root)
	folder := filepath.Join(root, "sessions", "2025", "11", "01")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, pin, cwd, body string) {
		meta, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]string{"id": pin, "cwd": cwd}})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(folder, "rollout-2025-11-01T14-00-00-"+name+".jsonl")
		if err := os.WriteFile(path, []byte(string(meta)+"\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const ask = "{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"hello\"}}\n"
	const answer = "{\"type\":\"event_msg\",\"payload\":{\"type\":\"agent_message\",\"message\":\"world\"}}"
	const hidden = "{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"message\":\"hidden\"}}\n"
	write(other, other, work, strings.ReplaceAll(ask, "hello", "neighbor"))
	write(id, id, work, ask+hidden+answer)
	pin := &conversation.Reference{Agent: "codex", ID: id}
	item := session.Session{ID: "s", TmuxSession: "tm", WorktreePath: work, Agent: "codex", Conversation: pin}
	neighbor := session.Session{ID: "other", TmuxSession: "other-pane", WorktreePath: work, Agent: "codex"}
	agent := "codex"
	backend := &fakeBackend{sessions: []session.Session{item, neighbor}}
	server := Server{Backend: backend, RunningAgent: func(name string) string {
		if name == neighbor.TmuxSession {
			return "codex"
		}
		if name != "tm" {
			t.Fatal(name)
		}
		return agent
	}}
	readSession := func(sessionID string, ok bool) string {
		t.Helper()
		reply, err := server.dispatch("CodexMessages", Args{ID: sessionID})
		if (err == nil) != ok {
			t.Fatalf("allowed=%t, error=%v", ok, err)
		}
		data, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	read := func(ok bool) string {
		t.Helper()
		return readSession(item.ID, ok)
	}
	if got := read(true); !strings.Contains(got, "hello") || strings.Contains(got, "world") || strings.Contains(got, "neighbor") || strings.Contains(got, "hidden") || strings.Contains(got, work) {
		t.Fatal(got)
	}
	write(id, id, work, ask+hidden+answer+"\n")
	if got := read(true); !strings.Contains(got, "world") || !strings.Contains(got, "assistant") {
		t.Fatal(got)
	}
	write(id, id, work, strings.Repeat(ask, 115)+answer+"\n")
	if got := read(true); !strings.Contains(got, "world") || !strings.Contains(got, "\"more\":true") || strings.Count(got, "hello") >= 115 {
		t.Fatal("expected bounded recent messages")
	}
	// A normal launch has no saved pin. Only the rollout held by the live
	// pane may identify it, even with two threads in the same directory.
	backend.sessions[0].Conversation = nil
	read(false)
	openPath := filepath.Join(folder, "rollout-2025-11-01T14-00-00-"+id+".jsonl")
	neighborPath := filepath.Join(folder, "rollout-2025-11-01T14-00-00-"+other+".jsonl")
	server.CodexRollout = func(name string) string {
		if name == neighbor.TmuxSession {
			return neighborPath
		}
		if name != "tm" {
			t.Fatal(name)
		}
		return openPath
	}
	if got := read(true); !strings.Contains(got, "world") || strings.Contains(got, "neighbor") {
		t.Fatal(got)
	}
	if got := readSession(neighbor.ID, true); !strings.Contains(got, "neighbor") || strings.Contains(got, "world") {
		t.Fatal(got)
	}
	// A pane with no uniquely identified rollout cannot borrow its neighbor's.
	savedNeighborPath := neighborPath
	neighborPath = ""
	readSession(neighbor.ID, false)
	neighborPath = savedNeighborPath
	if backend.sessions[0].Conversation != nil {
		t.Fatal("reader changed the session")
	}
	original := openPath
	openPath = filepath.Join(root, filepath.Base(original))
	if err := os.WriteFile(openPath, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	read(false)
	openPath = original
	write(id, id, t.TempDir(), ask)
	read(false)
	write(id, id, work, ask)
	agent = "claude"
	read(false)
	agent = "codex"
	backend.sessions[0].Conversation = pin
	server.CodexRollout = func(string) string { t.Fatal("a saved binding must never fall back"); return "" }
	write(id, other, work, ask)
	read(false)
	write(id, id, t.TempDir(), ask)
	read(false)
	write(id, id, work, ask)
	agent = "claude"
	read(false)
	agent = "codex"
	pin.Agent = "claude"
	read(false)
	pin.Agent = "codex"
	pin.ID = ""
	read(false)
	pin.ID = "../*"
	read(false)
	if _, err := server.dispatch("CodexMessages", Args{ID: "missing"}); err == nil {
		t.Fatal("unknown session accepted")
	}
}
