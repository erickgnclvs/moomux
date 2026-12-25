package chat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Paginated Codex transcripts use completed turn items instead of legacy
// user_message and agent_message events. A response_item can describe the
// same message, hidden instructions, or tool output. It is never a chat row.
func TestCodexCompletedItems(t *testing.T) {
	const thread = "019a1234-0000-7000-8000-000000000111"
	const other = "019a1234-0000-7000-8000-000000000222"
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", "2025", "11", "01")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-example-"+thread+".jsonl")
	header, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]string{"id": thread, "cwd": cwd, "history_mode": "paginated"}})
	if err != nil {
		t.Fatal(err)
	}
	item := func(body string) string {
		return `{"type":"event_msg","payload":{"type":"item_completed","thread_id":"` + thread + `","turn_id":"turn","item":` + body + `}}` + "\n"
	}
	user := item(`{"type":"UserMessage","id":"u","content":[{"type":"local_image","path":"secret.png"},{"type":"text","text":"[Image #1] Check "},{"type":"text","text":"these results"},{"type":"image","url":"hidden"}]}`)
	answer := item(`{"type":"AgentMessage","id":"a","phase":"final_answer","content":[{"type":"Text","text":"All "},{"type":"Text","text":"done."}]}`)
	work := item(`{"type":"AgentMessage","id":"w","phase":"commentary","content":[{"type":"Text","text":"Checking."}]}`)
	excluded := []string{
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"duplicate"}]}}` + "\n",
		strings.Replace(answer, thread, other, 1),
		strings.Replace(answer, `"thread_id":"`+thread+`",`, "", 1),
		strings.Replace(answer, "item_completed", "item_started", 1),
		strings.Replace(answer, "final_answer", "analysis", 1),
		strings.Replace(answer, `"id":"a"`, `"moderation":{"display":{"mode":"hide"}}`, 1),
		strings.Replace(answer, `"id":"a"`, `"moderation":{"moderated":true}`, 1),
		strings.Replace(answer, "AgentMessage", "Reasoning", 1),
		strings.Replace(answer, "AgentMessage", "CommandExecution", 1),
		item(`{"type":"UserMessage","content":[{"type":"local_image","path":"secret.png"}]}`),
		item(`{"type":"AgentMessage","content":[{"type":"Unknown","text":"hidden"}]}`),
		"broken\n",
	}
	prefix := string(header) + "\n" + strings.Join(excluded, "")
	body := prefix + user + work + answer + strings.TrimSpace(user)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	for _, read := range []func() (CodexPage, error){
		func() (CodexPage, error) { return (CodexRead{}).PinnedMessages(thread, cwd) },
		func() (CodexPage, error) { return (CodexRead{}).RolloutMessages(path, cwd) },
	} {
		got, err := read()
		if err != nil || len(got.Items) != 3 || got.Thread != thread || got.More {
			t.Fatalf("read %d completed messages, want 3, err %v", len(got.Items), err)
		}
		for i, want := range []struct {
			role, text string
			pos        int
		}{
			{"user", "[Image #1] Check these results", len(prefix)},
			{"assistant", "Checking.", len(prefix + user)},
			{"assistant", "All done.", len(prefix + user + work)},
		} {
			row := got.Items[i]
			if row.Kind != "text" || row.Role != want.role || row.Text != want.text || row.ID != strconv.Itoa(want.pos) || row.Cut {
				t.Errorf("row %d: %+v", i, row)
			}
		}
	}
}

// With paginated transcripts even one turn of tool output can fill the
// normal window. The newest question should still be available with its reply.
func TestRecentCodexLongTurn(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const header = "{}\n"
	const ask = "{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"question\"}}\n"
	const answer = "{\"type\":\"event_msg\",\"payload\":{\"type\":\"agent_message\",\"message\":\"answer\"}}\n"
	const start = "{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call_output\",\"output\":\""
	const end = "\"}}\n"
	for _, n := range []int{4 << 20, (4 << 20) - len(answer) - len(end) - len(start) - 15, 17 << 20} {
		if _, err = f.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		record := header + ask + start + strings.Repeat("x", n) + end + answer
		size, err := f.WriteString(record)
		if err != nil {
			t.Fatal(err)
		}
		page, err := recentCodex(f, "example", int64(size), false)
		if err != nil || len(page.items) == 0 {
			t.Fatalf("no answer for %d: %v", n, err)
		}
		last := page.items[len(page.items)-1]
		if last.Text != "answer" || last.ID != strconv.Itoa(size-len(answer)) {
			t.Errorf("last at %d: %+v", n, last)
		}
		if n > 16<<20 {
			if len(page.items) != 1 || !page.more {
				t.Fatal("read beyond the extended limit")
			}
		} else if len(page.items) != 2 || page.items[0].ID != strconv.Itoa(len(header)) || page.items[0].Text != "question" || page.more {
			t.Errorf("question missing at %d: %+v", n, page)
		}
	}
}

func TestCodexDuplicateRollout(t *testing.T) {
	const id = "019a1234-0000-7000-8000-000000000111"
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	header, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]string{
		"id": id, "cwd": work, "source": "cli", "thread_source": "user", "originator": "codex-tui",
	}})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, day := range []string{"01", "02"} {
		dir := filepath.Join(home, "sessions", "2025", "01", day)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(dir, "rollout-example-"+id+".jsonl")
		if err := os.WriteFile(name, append(header, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, name)
	}
	if _, err := (CodexRead{}).PinnedMessages(id, work); err == nil {
		t.Fatal("ambiguous pinned ID")
	}
	if _, err := (CodexRead{}).RolloutMessages(paths[0], work); err == nil {
		t.Fatal("ambiguous live ID")
	}
	if _, err := (CodexRead{}).DaemonMessages(paths, work, CodexSelection{}); err == nil {
		t.Fatal("ambiguous daemon ID")
	}
}

func TestRecentCodexWindowBoundary(t *testing.T) {
	const opening = "{}\n"
	const question = `{"type":"event_msg","payload":{"type":"user_message","message":"question"}}` + "\n"
	const start = `{"type":"event_msg","payload":{"type":"agent_message","message":"`
	const end = "\"}}\n"
	file, err := os.CreateTemp(t.TempDir(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, tc := range []struct {
		name, ending string
		items        int
	}{
		{"partial tail", "", 1},
		{"complete large row", end, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := file.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			size, err := file.WriteString(opening + question + start + strings.Repeat("x", 5<<20) + tc.ending)
			if err != nil {
				t.Fatal(err)
			}
			window, err := recentCodex(file, "example", int64(size), false)
			if err != nil || len(window.items) != tc.items || window.items[0].Text != "question" || window.more {
				t.Fatalf("got %d items, more=%v, err=%v", len(window.items), window.more, err)
			}
			if tc.items == 2 && (!window.items[1].Cut || window.items[1].ID != strconv.Itoa(len(opening+question))) {
				t.Fatal("long text row is missing its original offset or cut marker")
			}
		})
	}
}
