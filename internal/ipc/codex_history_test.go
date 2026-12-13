package ipc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

const historyThread = "019a1234-0000-7000-8000-000000000111"
const otherHistoryThread = "019a1234-0000-7000-8000-000000000222"

const questionOverlay = "\n\n  Question 1/1 (1 unanswered)\n  Which album should I use?\n\n" +
	"  › 1. Family             Private album\n    2. Trips              Travel album\n\n" +
	"  tab to add notes | enter to submit answer | esc to interrupt\n"

type codexHistoryFixture struct {
	dir, work string
	backend   *fakeBackend
	server    *Server
	pane      tmux.CodexPane
	agent     string
}

func newCodexHistoryFixture(t *testing.T) *codexHistoryFixture {
	t.Helper()
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", "2025", "11", "01")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f := &codexHistoryFixture{dir: dir, work: work, agent: "codex"}
	f.backend = &fakeBackend{sessions: []session.Session{
		{ID: "demo", Agent: "codex", TmuxSession: "demo-pane", WorktreePath: work},
		{ID: "other", Agent: "codex", TmuxSession: "other-pane", WorktreePath: work},
	}}
	f.server = &Server{
		Backend: f.backend, RunningAgent: func(string) string { return f.agent },
		CodexPane: func(string) tmux.CodexPane { return f.pane },
	}
	return f
}

func (f *codexHistoryFixture) write(t *testing.T, thread string, count int) string {
	t.Helper()
	path := filepath.Join(f.dir, "rollout-demo-"+thread+".jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(file)
	header := map[string]string{"id": thread, "cwd": f.work, "originator": "codex-tui", "source": "cli", "thread_source": "user"}
	if err := enc.Encode(map[string]any{"type": "session_meta", "payload": header}); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		if _, err := file.WriteString(codexHistoryMessage(thread, i) + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func codexHistoryMessage(thread string, i int) string {
	if i%2 == 0 {
		return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"user_message","message":"message %03d"}}`, i)
	}
	return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"item_completed","thread_id":%q,"item":{"type":"AgentMessage","content":[{"type":"Text","text":"message %03d"}]}}}`, thread, i)
}

func (f *codexHistoryFixture) open(t *testing.T, args Args) (chat.CodexPage, string) {
	t.Helper()
	got, err := f.server.dispatch("CodexMessages", args)
	if err != nil {
		t.Fatal(err)
	}
	page := got.(chat.CodexPage)
	return page, page.Before
}

func (f *codexHistoryFixture) earlier(t *testing.T, before string) chat.Frame {
	t.Helper()
	got, err := f.server.dispatch("ConversationHistory", Args{ID: "demo", Before: before})
	if err != nil {
		t.Fatal(err)
	}
	return got.(chat.Frame)
}

func checkCodexHistoryMessages(t *testing.T, rows []chat.Item, start, end int) {
	t.Helper()
	if len(rows) != end-start {
		t.Fatalf("got %d rows, want %d", len(rows), end-start)
	}
	for i, row := range rows {
		want := fmt.Sprintf("message %03d", start+i)
		if row.Text != want || row.Kind != "text" {
			t.Fatalf("row %d = %+v, want %q", i, row, want)
		}
	}
}

func TestCodexHistoryOrdersPagesAndIgnoresAppends(t *testing.T) {
	f := newCodexHistoryFixture(t)
	path := f.write(t, historyThread, 215)
	f.pane.Rollout = path
	appendText := func(value string) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(value); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	appendText(codexHistoryMessage(historyThread, 215))
	newest, before := f.open(t, Args{ID: "demo"})
	checkCodexHistoryMessages(t, newest.Items, 115, 215)
	if !newest.More || before == "" {
		t.Fatal("opening page omitted its earlier cursor")
	}
	appendText("\n" + codexHistoryMessage(historyThread, 216))
	middle := f.earlier(t, before)
	checkCodexHistoryMessages(t, middle.Items, 15, 115)
	if middle.Reset || !middle.More || middle.Before == "" || middle.Before == before {
		t.Fatalf("invalid history page: reset=%v more=%v before=%q", middle.Reset, middle.More, middle.Before)
	}
	oldest := f.earlier(t, middle.Before)
	checkCodexHistoryMessages(t, oldest.Items, 0, 15)
	if oldest.Reset || oldest.More || oldest.Before != "" {
		t.Fatalf("invalid oldest page: reset=%v more=%v before=%q", oldest.Reset, oldest.More, oldest.Before)
	}
}

func TestCodexHistoryRechecksManualSelection(t *testing.T) {
	f := newCodexHistoryFixture(t)
	first := f.write(t, historyThread, 102)
	second := f.write(t, otherHistoryThread, 102)
	f.pane.Daemon = []string{first, second}
	picker, before := f.open(t, Args{ID: "demo", AllowChoices: true})
	if len(picker.Choices) != 2 || before != "" {
		t.Fatalf("invalid picker: choices=%d cursor=%q", len(picker.Choices), before)
	}
	page, before := f.open(t, Args{ID: "demo", AllowChoices: true, Choice: historyThread, CheckReply: true, CheckActions: []string{"stop"}})
	if page.Thread != historyThread || before == "" || page.ReplyToken != "" || page.ReplyBusy || len(page.Actions) > 0 {
		t.Fatal("manual selection did not return a read-only cursor")
	}
	checkCodexHistoryMessages(t, f.earlier(t, before).Items, 0, 2)
	reject := func(id, cursor string) {
		t.Helper()
		if _, err := f.server.dispatch("ConversationHistory", Args{ID: id, Before: cursor}); err == nil {
			t.Fatal("accepted a stale or unrelated history cursor")
		}
	}
	reject("other", before)
	reject("demo", before+"x")
	f.agent = "claude"
	reject("demo", before)
	f.agent = "codex"
	f.pane.Daemon = []string{second}
	reject("demo", before)
	f.pane.Daemon = []string{first, second}
	f.pane.Screen = "  >_ Session status v1.0.0\n  ‹ Configuration Session\n  Session: " + otherHistoryThread + "\n  ←→ esc"
	reject("demo", before)
	f.pane.Screen = ""
	f.pane = tmux.CodexPane{Rollout: first}
	reject("demo", before)
	f.pane = tmux.CodexPane{Daemon: []string{first, second}}
	f.backend.sessions[0].Conversation = &conversation.Reference{Agent: "codex", ID: historyThread}
	reject("demo", before)
}

func TestCodexHistoryRejectsChangedFile(t *testing.T) {
	for _, change := range []string{"truncate", "replace", "boundary", "thread"} {
		t.Run(change, func(t *testing.T) {
			f := newCodexHistoryFixture(t)
			path := f.write(t, historyThread, 102)
			f.pane.Rollout = path
			recent, before := f.open(t, Args{ID: "demo"})
			if before == "" {
				t.Fatal("missing cursor")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "truncate":
				boundary, parseErr := strconv.ParseInt(recent.Items[0].ID, 10, 64)
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				err = os.Truncate(path, boundary+20)
			case "replace":
				// A replacement can have identical bytes and a valid session header.
				replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
				if err := os.WriteFile(replacement, data, 0600); err != nil {
					t.Fatal(err)
				}
				err = os.Rename(replacement, path)
			case "boundary":
				mutated := strings.Replace(string(data), "message 002", "message 202", 1)
				err = os.WriteFile(path, []byte(mutated), 0600)
			case "thread":
				f.pane.Rollout = f.write(t, otherHistoryThread, 102)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.server.dispatch("ConversationHistory", Args{ID: "demo", Before: before})
			if err == nil || len(got.(chat.Frame).Items) != 0 {
				t.Fatalf("accepted changed %s: %v", change, err)
			}
		})
	}
}

func TestCodexHistoryBoundedToolGap(t *testing.T) {
	for _, tc := range []struct {
		name string
		gap  int
	}{
		{"reachable", 7},
		{"beyond window", 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexHistoryFixture(t)
			path := f.write(t, historyThread, 1)
			f.backend.sessions[0].Conversation = &conversation.Reference{Agent: "codex", ID: historyThread}
			appendLog := func(gap, start, end int) {
				t.Helper()
				file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				chunk := `{"type":"response_item","payload":{"type":"function_call_output","output":"` + strings.Repeat("x", (1<<20)-100) + "\"}}\n"
				for range gap {
					if _, err := file.WriteString(chunk); err != nil {
						t.Fatal(err)
					}
				}
				for i := start; i < end; i++ {
					if _, err := file.WriteString(codexHistoryMessage(historyThread, i) + "\n"); err != nil {
						t.Fatal(err)
					}
				}
			}
			appendLog(tc.gap, 1, 3)
			recent, before := f.open(t, Args{ID: "demo"})
			checkCodexHistoryMessages(t, recent.Items, 1, 3)
			if !recent.More {
				t.Fatal("opening page lost the existing bounded-read indicator")
			}
			if tc.gap < 16 {
				if before == "" {
					t.Fatal("messages before a reachable tool gap need a cursor")
				}
				appendLog(0, 3, 4)
				_, stillBefore := f.open(t, Args{ID: "demo"})
				if stillBefore != before {
					t.Fatal("appending a new row moved a cursor with the same boundary")
				}
				earlier := f.earlier(t, before)
				checkCodexHistoryMessages(t, earlier.Items, 0, 1)
				if earlier.More || earlier.Before != "" {
					t.Fatal("offered a cursor after the oldest message")
				}
				return
			}
			if before != "" {
				t.Fatal("offered a cursor across a gap outside the read limit")
			}
			appendLog(0, 3, 103)
			_, before = f.open(t, Args{ID: "demo"})
			if before == "" {
				t.Fatal("opening page lost the reachable messages above the gap")
			}
			earlier := f.earlier(t, before)
			checkCodexHistoryMessages(t, earlier.Items, 1, 3)
			if !earlier.More || earlier.Before != "" {
				t.Fatal("history must retain the bounded-read indicator without promising an empty page")
			}
		})
	}
}

func TestCodexHistoryRechecksAutomaticPane(t *testing.T) {
	f := newCodexHistoryFixture(t)
	path := f.write(t, historyThread, 102)
	const question = "Which tests validate the marked pane?"
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "message 100", question, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	f.pane = tmux.CodexPane{
		Daemon:  []string{path},
		Screen:  "› " + question + "\n\n• message 101\n\n─────────\n› \n─────────",
		CursorY: 5,
	}
	_, before := f.open(t, Args{ID: "demo"})
	if before == "" {
		t.Fatal("missing automatic cursor")
	}
	checkCodexHistoryMessages(t, f.earlier(t, before).Items, 0, 2)
	f.pane.Screen = "› " + question + "\n" + questionOverlay
	f.pane.CursorY = -1
	checkCodexHistoryMessages(t, f.earlier(t, before).Items, 0, 2)
	f.pane.Screen = "› A different chat\n" + questionOverlay
	if got, err := f.server.dispatch("ConversationHistory", Args{ID: "demo", Before: before}); err == nil || len(got.(chat.Frame).Items) > 0 {
		t.Fatal("history accepted a different conversation under a question")
	}
	f.pane.Screen = "› a different chat\n\n─────────\n› \n─────────"
	f.pane.CursorY = 3
	if got, err := f.server.dispatch("ConversationHistory", Args{ID: "demo", Before: before}); err == nil || len(got.(chat.Frame).Items) > 0 {
		t.Fatal("history accepted a writer that no longer matches the pane")
	}
}
