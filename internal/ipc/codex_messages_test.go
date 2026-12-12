package ipc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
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
	server.CodexPane = func(name string) tmux.CodexPane {
		if name == neighbor.TmuxSession {
			return tmux.CodexPane{Rollout: neighborPath}
		}
		if name != "tm" {
			t.Fatal(name)
		}
		return tmux.CodexPane{Rollout: openPath}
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
	server.CodexPane = func(string) tmux.CodexPane { t.Fatal("a saved binding must never fall back"); return tmux.CodexPane{} }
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

// Existing daemon sessions have no binding. The server should read a top-level
// CLI chat in this pane, not a subagent that shares the worktree or another
// client's session in a different directory.
func TestCodexDaemonMessages(t *testing.T) {
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", "2026", "01", "02")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(id, cwd, source, kind, question, reply string) string {
		t.Helper()
		path := filepath.Join(dir, "rollout-demo-"+id+".jsonl")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		enc := json.NewEncoder(f)
		header := map[string]any{"id": id, "cwd": cwd, "source": json.RawMessage(source), "thread_source": kind, "originator": "codex-tui"}
		for _, entry := range []map[string]any{
			{"type": "session_meta", "payload": header},
			{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": question}},
			{"type": "event_msg", "payload": map[string]any{"type": "agent_message", "message": reply}},
		} {
			if err := enc.Encode(entry); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	const id = "019a1234-0000-7000-8000-000000000111"
	const other = "019a1234-0000-7000-8000-000000000222"
	const child = "019a1234-0000-7000-8000-000000000333"
	const question = "Which tests check read-only access to this conversation?"
	const answer = "The conversation tests check which agent owns the active transcript."
	a := write(id, work, `"cli"`, "user", question, answer)
	b := write(other, t.TempDir(), `"cli"`, "user", question, "different project")
	sub := write(child, work, `{"subagent":{}}`, "subagent", question, "private subagent")
	sess := session.Session{ID: "live", Agent: "codex", TmuxSession: "marked-pane", WorktreePath: work}
	backend := &fakeBackend{sessions: []session.Session{sess}}
	pane := tmux.CodexPane{Daemon: []string{sub, a, b}, Screen: "› Which tests check read-only\n  access to this conversation?\n\n• Working\n──────────\n› Type your message\n──────────"}
	server := Server{Backend: backend, RunningAgent: func(string) string { return "codex" }, CodexPane: func(name string) tmux.CodexPane {
		if name != sess.TmuxSession {
			t.Fatal("checked a different pane")
		}
		return pane
	}}
	check := func(ok bool) {
		t.Helper()
		got, err := server.dispatch("CodexMessages", Args{ID: sess.ID})
		if (err == nil) != ok {
			t.Fatalf("want success %t, got %v", ok, err)
		}
		if ok {
			data, err := json.Marshal(got)
			if err != nil || !strings.Contains(string(data), answer) || strings.Contains(string(data), "subagent") || strings.Contains(string(data), "different project") {
				t.Fatalf("wrong reply: %s", data)
			}
		}
		if backend.sessions[0].Conversation != nil {
			t.Fatal("reading pinned the session")
		}
	}
	check(true)
	// A terminal using the standalone app server records vscode as its
	// source. The originating client and thread kind still identify the TUI.
	write(id, work, `"vscode"`, "user", question, answer)
	check(true)
	// An editor can have a top-level user thread at the same path.
	raw, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, []byte(strings.Replace(string(raw), "codex-tui", "editor", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	write(id, work, `"cli"`, "user", question, answer)
	// On a phone, the last prompt can already have scrolled away.
	pane.Screen = "• " + answer + "\n\n──────────\n› \n──────────"
	check(true)
	good := pane.Screen
	for _, screen := range []string{"", "› Something else", "──────────\n› " + question + "\n──────────", "• Looking up the tests in a different chat."} {
		pane.Screen = screen
		check(false)
	}
	pane.Screen = good
	pane.Daemon = []string{sub, b}
	check(false)
	pane.Daemon = []string{sub, a, b}
	write(other, work, `"cli"`, "user", "A different prompt", "a neighbor")
	check(false)
	write(other, work, `"cli"`, "user", question, answer)
	check(false)
	if _, err := server.dispatch("CodexMessages", Args{ID: sess.ID}); err == nil || !strings.Contains(err.Error(), "show /status in Codex") {
		t.Fatalf("missing recovery advice for two live chats: %v", err)
	}
	// A status modal identifies the exact session even with two writers.
	// Neither the ID in the body of a message nor the parent ID is a link.
	pane.Screen = "  >_ Session status       v1.0.0\n   Overview   Configuration   Session\n\n  Session:  " + id + "\n  ←/→ tabs · ↑/↓ select · esc close"
	check(true)
	pane.Screen = "  >_ Session status       v1.0.0\n  ‹  Configuration   Session\n\n  Session:\n           " + id[:18] + "\n           " + id[18:] + "\n  ←→  ↑/↓  c all  esc"
	check(true)
	for _, screen := range []string{
		"› Session: " + id,
		"  >_ Session status       v1.0.0\n  Configuration Session\n  Forked from: " + id + "\n  ←→  ↑/↓  c all  esc",
		"  >_ Session status       v1.0.0\n  Configuration Session\n  Session: " + child + "\n  ←→  ↑/↓  c all  esc",
		"  >_ Session status       v1.0.0\n  Configuration Session\n  Session: " + id + "\n  Session: " + other + "\n  ←→  ↑/↓  c all  esc",
	} {
		pane.Screen = screen
		check(false)
	}
	// A missing or invalid saved link never authorizes discovery.
	pane.Daemon = []string{a}
	backend.sessions[0].Conversation = &conversation.Reference{Agent: "codex"}
	if _, err := server.dispatch("CodexMessages", Args{ID: sess.ID}); err == nil {
		t.Fatal("fell back from an unbound fresh start")
	}
}
