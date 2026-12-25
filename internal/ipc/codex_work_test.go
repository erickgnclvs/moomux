package ipc

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/chat"
)

func codexStepLine(i int) string {
	return fmt.Sprintf(`{"timestamp":"2025-11-01T12:00:00.000Z","type":"event_msg","payload":{"type":"item_completed","thread_id":%q,"item":{"type":"CommandExecution","id":"exec-%d","command":["/bin/sh","-c","step %d"],"status":"completed","aggregated_output":"ok"},"started_at_ms":1762000000120,"completed_at_ms":1762000001340}}`, historyThread, i, i)
}

// A step after the newest message must not change what a reply is tied to.
func TestCodexWorkLeavesReplyTokensAlone(t *testing.T) {
	f := newReplyFixture(t)
	before := f.page(t)
	appendLine(t, f.pane.Daemon[0], codexStepLine(1)) // replyID is historyThread
	plain := f.page(t)
	f.request.Work = true
	work := f.page(t)
	if before.ReplyToken == "" || plain.ReplyToken != before.ReplyToken || work.ReplyToken != before.ReplyToken {
		t.Fatalf("reply tokens differ: %q, %q, %q", before.ReplyToken, plain.ReplyToken, work.ReplyToken)
	}
	if len(plain.Items) != 2 || len(work.Items) != 4 {
		t.Fatalf("got %d items without work and %d with, want 2 and 4", len(plain.Items), len(work.Items))
	}
}

// Rows that scroll out of the live page come back from history under the
// same IDs, and steps too large for a page cost no message.
func TestCodexWorkIDsAndCap(t *testing.T) {
	f := newCodexHistoryFixture(t)
	path := f.write(t, historyThread, 0)
	f.pane.Rollout = path
	add := func(from, to int) {
		for i := from; i < to; i++ {
			appendLine(t, path, codexHistoryMessage(historyThread, i))
			appendLine(t, path, strings.Replace(codexStepLine(i), `"ok"`, `"`+strings.Repeat("x", 1900)+`"`, 1))
		}
	}
	ids := func(items []chat.Item, kind string) (ids []string) {
		for _, it := range items {
			if it.Kind == kind {
				ids = append(ids, it.ID)
			}
		}
		return ids
	}
	add(0, 100)
	plain, _ := f.open(t, Args{ID: "demo"})
	live, _ := f.open(t, Args{ID: "demo", Work: true})
	calls := ids(live.Items, "tool_call")
	if !live.WorkCut || len(calls) == 0 || len(calls) >= 100 {
		t.Fatalf("want a page over the step cap, got %d steps, cut=%v", len(calls), live.WorkCut)
	}
	if !slices.Equal(ids(live.Items, "text"), ids(plain.Items, "text")) || live.More != plain.More || live.Before != plain.Before {
		t.Fatal("the step cap changed the messages or paging")
	}
	add(100, 200)
	now, _ := f.open(t, Args{ID: "demo", Work: true})
	got, err := f.server.dispatch("ConversationHistory", Args{ID: "demo", Before: now.Before, Work: true})
	if err != nil {
		t.Fatal(err)
	}
	earlier := got.(chat.Frame)
	if !slices.Equal(ids(earlier.Items, "text"), ids(live.Items, "text")) || !slices.Equal(ids(earlier.Items, "tool_call"), calls) {
		t.Fatal("rows changed IDs between the live page and history")
	}
}

func TestCodexWorkUnchanged(t *testing.T) {
	f := newReplyFixture(t)
	f.request.Work = true
	first := f.page(t)
	f.request.Revision = first.Revision
	same := f.page(t)
	if first.Revision == "" || first.Unchanged || !same.Unchanged || same.Items == nil || len(same.Items) != 0 {
		t.Fatalf("a second read must send no items: %+v", same)
	}
	if same.ReplyToken != first.ReplyToken || same.Transcript != first.Transcript || same.Revision != first.Revision {
		t.Fatal("an unchanged page must keep its other fields")
	}
	f.mode.Store("active") // the turn's state moves without a new item
	if p := f.page(t); !p.Unchanged || !p.ReplyBusy || p.ReplyToken != "" {
		t.Fatalf("an unchanged page hid the turn's state: %+v", p)
	}
	appendLine(t, f.pane.Daemon[0], codexStepLine(1))
	if p := f.page(t); p.Unchanged || len(p.Items) != 4 || p.Revision == first.Revision {
		t.Fatalf("a new step was not sent: %+v", p)
	}
	f.request.Work = false
	if p := f.page(t); p.Revision != "" || p.Unchanged || len(p.Items) != 2 {
		t.Fatal("revision without work must do nothing")
	}
}

// Each message is followed by one step. Pages must hold every step exactly
// once, in order, and the same messages with and without work.
func TestCodexWorkPages(t *testing.T) {
	f := newCodexHistoryFixture(t)
	path := f.write(t, historyThread, 0)
	f.pane.Rollout = path
	for i := range 230 {
		appendLine(t, path, codexHistoryMessage(historyThread, i))
		appendLine(t, path, codexStepLine(i))
	}
	ask := func(method, args string) (raw string, page chat.CodexPage) {
		t.Helper()
		var a Args
		if err := json.Unmarshal([]byte(args), &a); err != nil {
			t.Fatal(err)
		}
		got, err := f.server.dispatch(method, a)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &page); err != nil {
			t.Fatal(err)
		}
		return string(data), page
	}
	plain, old := ask("CodexMessages", `{"id":"demo"}`)
	if strings.Contains(plain, "tool_call") || strings.Contains(plain, "work_cut") || len(old.Items) != 100 {
		t.Fatalf("a client that did not ask got %d items: %.300s", len(old.Items), plain)
	}
	_, page := ask("CodexMessages", `{"id":"demo","work":true}`)
	if page.Transcript != old.Transcript || page.Before != old.Before || page.More != old.More {
		t.Fatal("work changed the page's identity or cursor")
	}
	messages := func(items []chat.Item) (texts []chat.Item) {
		for _, it := range items {
			if it.Kind == "text" {
				texts = append(texts, it)
			}
		}
		return texts
	}
	if !reflect.DeepEqual(messages(page.Items), old.Items) {
		t.Fatal("work changed the messages")
	}
	items := page.Items
	for before := page.Before; before != ""; {
		_, earlier := ask("ConversationHistory", fmt.Sprintf(`{"id":"demo","work":true,"before":%q}`, before))
		items, before = append(earlier.Items, items...), earlier.Before
	}
	if len(items) != 3*230 {
		t.Fatalf("pages hold %d items, want 230 messages, calls and results", len(items))
	}
	for i := range 230 {
		message, call, result := items[3*i], items[3*i+1], items[3*i+2]
		if message.Text != fmt.Sprintf("message %03d", i) || call.Summary != fmt.Sprintf("step %d", i) ||
			call.Kind != "tool_call" || result.Kind != "tool_result" || result.ToolID != call.ToolID || result.TS <= call.TS {
			t.Fatalf("row %d: %+v %+v %+v", i, message, call, result)
		}
	}
	// The first page read again from its end is the history page's twin.
	_, plainEarlier := ask("ConversationHistory", fmt.Sprintf(`{"id":"demo","before":%q}`, page.Before))
	_, workEarlier := ask("ConversationHistory", fmt.Sprintf(`{"id":"demo","work":true,"before":%q}`, page.Before))
	if !reflect.DeepEqual(messages(workEarlier.Items), plainEarlier.Items) || workEarlier.Before != plainEarlier.Before || workEarlier.More != plainEarlier.More {
		t.Fatal("work changed an earlier page's messages or paging")
	}
	// IDs hold as the file grows, and an unfinished step waits.
	line := codexStepLine(230)
	appendRaw(t, path, line[:40])
	_, again := ask("CodexMessages", `{"id":"demo","work":true}`)
	if len(again.Items) != len(page.Items) || again.Items[7].ID != page.Items[7].ID {
		t.Fatal("a half-written step changed the page")
	}
	appendRaw(t, path, line[40:]+"\n")
	_, again = ask("CodexMessages", `{"id":"demo","work":true}`)
	if n := len(again.Items); n != len(page.Items)+2 || again.Items[n-2].Summary != "step 230" {
		t.Fatalf("a finished step after the last message is missing: %d items", n)
	}
	appendLine(t, path, `{"timestamp":"2025-11-01T12:00:05.000Z","type":"event_msg","payload":{"type":"user_message","message":"thanks"}}`)
	_, old = ask("CodexMessages", `{"id":"demo"}`)
	if last := old.Items[len(old.Items)-1]; last.Text != "thanks" || last.TS != "2025-11-01T12:00:05.000Z" {
		t.Fatalf("message without its time: %+v", last)
	}
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	appendRaw(t, path, line+"\n")
}

func appendRaw(t *testing.T, path, s string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(s); err != nil {
		t.Fatal(err)
	}
}
