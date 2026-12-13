//go:build darwin || linux

package ipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/session"
)

// Use client-side JSON names so a shared Go tag change can't make both
// ends of these contract tests agree on a broken protocol.
func openChatWire(t *testing.T, client *Client, request any) *bufio.Reader {
	t.Helper()
	conn, err := client.dial()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		t.Fatal(err)
	}
	return bufio.NewReader(conn)
}

func chatWireCall(t *testing.T, client *Client, request any) map[string]any {
	t.Helper()
	var reply map[string]any
	readLine(t, openChatWire(t, client, request), &reply)
	return reply
}

func chatWireResult(t *testing.T, reply map[string]any) map[string]any {
	t.Helper()
	result, ok := reply["result"].(map[string]any)
	if _, hasError := reply["err"]; !ok || hasError {
		t.Fatalf("expected a successful result, got %v", reply)
	}
	return result
}

func TestCodexMessagesWire(t *testing.T) {
	f := newReplyFixture(t)
	client, _ := serve(t, f.server)
	for _, tc := range []struct {
		name, args, mode string
		canReply, busy   bool
	}{
		{name: "legacy", args: `{"id":"demo"}`, mode: "idle"},
		{name: "automatic reply", args: `{"id":"demo","allow_choices":true,"check_reply":true}`, mode: "idle", canReply: true},
		{name: "busy", args: `{"id":"demo","allow_choices":true,"check_reply":true}`, mode: "active", busy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.mode.Store(tc.mode)
			request := json.RawMessage(`{"method":"CodexMessages","args":` + tc.args + `}`)
			page := chatWireResult(t, chatWireCall(t, client, request))
			items, ok := page["items"].([]any)
			if page["thread"] != replyID || page["more"] != false || !ok || len(items) != 2 {
				t.Fatalf("expected two messages and explicit more=false, got %v", page)
			}
			item, ok := items[1].(map[string]any)
			id, _ := item["id"].(string)
			if !ok || id == "" || item["role"] != "assistant" || item["kind"] != "text" || item["ts"] != "" || item["text"] != "The upload is complete. The two files are ready to review." {
				t.Fatalf("wrong message shape: %v", items[1])
			}
			token, hasToken := page["reply_token"]
			tokenText, _ := token.(string)
			busy, hasBusy := page["reply_busy"]
			if hasToken != tc.canReply || (hasToken && tokenText == "") || hasBusy != tc.busy || (hasBusy && busy != true) {
				t.Fatalf("wrong reply fields: token present=%t, busy present=%t (%v)", hasToken, hasBusy, busy)
			}
			if _, ok := page["choices"]; ok {
				t.Fatal("automatic read returned picker choices")
			}
		})
	}
}

func TestCodexWaitingForWire(t *testing.T) {
	const read = `{"method":"CodexMessages","args":{"id":"demo","check_reply":true}}`
	const legacy = `{"method":"CodexMessages","args":{"id":"demo"}}`
	const input = `["waitingOnUserInput"]`
	f := newReplyFixture(t)
	client, _ := serve(t, f.server)

	idle := chatWireResult(t, chatWireCall(t, client, json.RawMessage(read)))
	token, _ := idle["reply_token"].(string)
	if token == "" {
		t.Fatal("automatic idle read returned no reply token")
	}

	for _, tc := range []struct {
		name, request, mode, flags, waitingFor string
		pending, busy, reply, checks           bool
	}{
		{name: "approval", request: read, mode: "active", flags: `["waitingOnApproval"]`, waitingFor: "approval", busy: true, checks: true},
		{name: "input", request: read, mode: "active", flags: input, waitingFor: "input", busy: true, checks: true},
		{name: "approval before input", request: read, mode: "active", flags: `["waitingOnApproval","waitingOnUserInput"]`, waitingFor: "input", busy: true, checks: true},
		{name: "input before approval", request: read, mode: "active", flags: `["waitingOnUserInput","waitingOnApproval"]`, waitingFor: "input", busy: true, checks: true},
		{name: "mixed flags", request: read, mode: "active", flags: `[null,42,1e1000,{"type":"waitingOnUserInput"},"futureFlag","waitingOnApproval"]`, waitingFor: "approval", busy: true, checks: true},
		{name: "clears while active", request: read, mode: "active", flags: `[]`, busy: true, checks: true},
		{name: "unknown flag", request: read, mode: "active", flags: `["futureFlag"]`, busy: true, checks: true},
		{name: "missing flags", request: read, mode: "active", busy: true, checks: true},
		{name: "malformed flags", request: read, mode: "active", flags: `{"type":"waitingOnUserInput"}`, busy: true, checks: true},
		{name: "legacy read", request: legacy, mode: "active", flags: input},
		{name: "wrong thread", request: read, mode: "id", flags: input, checks: true},
		{name: "pending send", request: read, mode: "idle", flags: input, pending: true, busy: true, checks: true},
		{name: "idle", request: read, mode: "idle", flags: input, reply: true, checks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.turn.Store("")
			if tc.mode == "id" {
				f.turn.Store("turn-one")
			}
			f.mode.Store(tc.mode)
			f.activeFlags.Store(json.RawMessage(tc.flags))
			if tc.pending {
				f.server.codexSends.Store(token, struct{}{})
				t.Cleanup(func() { f.server.codexSends.Delete(token) })
			}
			readsBefore := f.statusReads.Load()
			page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(tc.request)))
			wait, hasWait := page["waiting_for"]
			if (tc.waitingFor != "") != hasWait || (hasWait && wait != tc.waitingFor) {
				t.Fatalf("waiting_for = %v (present=%t), want %q", wait, hasWait, tc.waitingFor)
			}
			busy, hasBusy := page["reply_busy"]
			reply, hasReply := page["reply_token"]
			if hasBusy != tc.busy || (hasBusy && busy != true) || hasReply != tc.reply || (hasReply && reply != token) {
				t.Fatalf("unexpected busy or reply token: %v", page)
			}
			reads := f.statusReads.Load() - readsBefore
			if reads > 1 || (reads == 1) != tc.checks || f.turnReads.Load() != 0 || f.starts.Load() != 0 || f.stops.Load() != 0 {
				t.Fatalf("unexpected Codex calls for a read: thread reads=%d, turn reads=%d, starts=%d, stops=%d", reads, f.turnReads.Load(), f.starts.Load(), f.stops.Load())
			}
		})
	}
}

func TestCodexPickerWire(t *testing.T) {
	f := newReplyFixture(t)
	f.pane.Screen = ""
	f.mode.Store("active")
	f.activeFlags.Store(json.RawMessage(`["waitingOnUserInput"]`))
	index := filepath.Join(os.Getenv("CODEX_HOME"), "session_index.jsonl")
	if err := os.WriteFile(index, []byte(fmt.Sprintf("{\"id\":%q,\"thread_name\":\"Review files\"}\n", replyID)), 0600); err != nil {
		t.Fatal(err)
	}
	client, _ := serve(t, f.server)
	legacy := chatWireCall(t, client, json.RawMessage(`{"method":"CodexMessages","args":{"id":"demo"}}`))
	legacyError, _ := legacy["err"].(string)
	if legacyError == "" {
		t.Fatalf("expected a verification error for a legacy read, got %v", legacy)
	}
	page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(`{"method":"CodexMessages","args":{"id":"demo","allow_choices":true,"check_reply":true}}`)))
	items, itemsOK := page["items"].([]any)
	choices, choicesOK := page["choices"].([]any)
	if page["thread"] != "" || page["more"] != false || !itemsOK || len(items) != 0 || !choicesOK || len(choices) != 1 {
		t.Fatalf("expected one choice, an empty items array and explicit more=false, got %v", page)
	}
	choice, ok := choices[0].(map[string]any)
	if !ok || choice["thread"] != replyID || choice["title"] != "Review files" || choice["started_at"] != "2026-01-01T12:00:00Z" {
		t.Fatalf("wrong choice shape: %v", choices[0])
	}
	selected := chatWireResult(t, chatWireCall(t, client, map[string]any{
		"method": "CodexMessages",
		"args":   map[string]any{"id": "demo", "allow_choices": true, "check_reply": true, "choice": choice["thread"]},
	}))
	items, itemsOK = selected["items"].([]any)
	if selected["thread"] != replyID || selected["more"] != false || !itemsOK || len(items) != 2 {
		t.Fatalf("expected selected transcript, got %v", selected)
	}
	if f.statusReads.Load() != 0 {
		t.Fatal("picker read checked the Codex control socket")
	}
	for _, page := range []map[string]any{page, selected} {
		for _, key := range []string{"reply_token", "reply_busy", "waiting_for", "actions"} {
			if _, ok := page[key]; ok {
				t.Fatalf("manual read returned %q", key)
			}
		}
	}
}

func TestCodexHistoryWire(t *testing.T) {
	f := newCodexHistoryFixture(t)
	f.pane.Daemon = []string{f.write(t, historyThread, 102)}
	client, _ := serve(t, f.server)
	// A picker choice can read history without obtaining any action tokens.
	open := json.RawMessage(`{"method":"CodexMessages","args":{"id":"demo","allow_choices":true,"choice":"` + historyThread + `","check_reply":true,"check_actions":["stop"]}}`)
	recent := chatWireResult(t, chatWireCall(t, client, open))
	before, _ := recent["before"].(string)
	if recent["more"] != true || before == "" {
		t.Fatal("expected a cursor on the bounded read")
	}
	// A client sends exactly the same request as it would for Claude.
	pull := func(id string) map[string]any {
		return chatWireCall(t, client, map[string]any{
			"method": "ConversationHistory",
			"args":   map[string]any{"id": id, "before": before},
		})
	}
	older := chatWireResult(t, pull("demo"))
	items, ok := older["items"].([]any)
	if _, more := older["before"]; more || older["reset"] != false || older["more"] != false || !ok || len(items) != 2 {
		t.Fatalf("expected two earlier messages and no more pages, got %v", older)
	}
	for i, role := range []string{"user", "assistant"} {
		item, _ := items[i].(map[string]any)
		id, _ := item["id"].(string)
		if id == "" || item["role"] != role || item["kind"] != "text" || item["ts"] != "" || item["text"] != fmt.Sprintf("message %03d", i) {
			t.Fatalf("wrong historical item %d: %v", i, item)
		}
	}
	for _, page := range []map[string]any{recent, older} {
		for _, key := range []string{"reply_busy", "reply_token", "waiting_for", "actions"} {
			if _, present := page[key]; present {
				t.Fatalf("manual history returned %q", key)
			}
		}
	}
	// Both sessions have an eligible writer in the very same directory.
	wrong := pull("other")
	result, _ := wrong["result"].(map[string]any)
	if msg, _ := wrong["err"].(string); msg == "" || result["items"] != nil || result["before"] != nil {
		t.Fatalf("reused a cursor across sessions: %v", wrong)
	}

	// Opaque cursors move with the window. Only the transcript key tells
	// the reader whether a retained prefix still belongs to this file.
	key, _ := recent["transcript"].(string)
	if key == "" {
		t.Fatal("missing Codex transcript identity")
	}
	path := f.pane.Daemon[0]
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(codexHistoryMessage(historyThread, 102) + "\n")
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Fatalf("append: %v, close: %v", err, closeErr)
	}
	rolled := chatWireResult(t, chatWireCall(t, client, open))
	if rolled["transcript"] != key || rolled["before"] == before {
		t.Fatal("a live append must keep the transcript ID and move the cursor")
	}
	if err := os.Rename(path, path+".previous"); err != nil {
		t.Fatal(err)
	}
	f.write(t, historyThread, 104)
	replaced := chatWireResult(t, chatWireCall(t, client, open))
	if next, _ := replaced["transcript"].(string); next == "" || next == key {
		t.Fatal("a replacement rollout must invalidate retained messages even if the recent rows overlap")
	}
}

func TestSendCodexReplyWire(t *testing.T) {
	for _, tc := range []struct{ mode, want, absent string }{
		{mode: "idle", want: "ok", absent: "unconfirmed"},
		{mode: "lost", want: "unconfirmed", absent: "ok"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			f := newReplyFixture(t)
			client, _ := serve(t, f.server)
			read := json.RawMessage(`{"method":"CodexMessages","args":{"id":"demo","check_reply":true}}`)
			page := chatWireResult(t, chatWireCall(t, client, read))
			token, _ := page["reply_token"].(string)
			if token == "" {
				t.Fatal("automatic read returned no reply token")
			}
			args := map[string]any{"id": "demo", "thread": page["thread"], "token": token, "prompt": replyText}
			send := map[string]any{"method": "SendCodexReply", "args": args}
			if tc.mode == "idle" {
				file, err := os.OpenFile(f.pane.Daemon[0], os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = fmt.Fprintln(file, `{"type":"event_msg","payload":{"type":"agent_message","message":"I checked the file names again."}}`)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
				refusal := chatWireCall(t, client, send)
				msg, _ := refusal["err"].(string)
				result, _ := refusal["result"].(map[string]any)
				_, hasOK := result["ok"]
				_, hasUnconfirmed := result["unconfirmed"]
				if msg == "" || hasOK || hasUnconfirmed || f.starts.Load() != 0 {
					t.Fatalf("expected a stale draft error without a delivery result, got %v", refusal)
				}
				current := chatWireResult(t, chatWireCall(t, client, read))
				args["token"] = current["reply_token"]
			}
			f.mode.Store(tc.mode)
			result := chatWireResult(t, chatWireCall(t, client, send))
			if _, ok := result[tc.absent]; result[tc.want] != true || ok || f.starts.Load() != 1 {
				t.Fatalf("expected %q=true with %q absent and one send, got %v", tc.want, tc.absent, result)
			}
		})
	}
}

func TestSendPromptWire(t *testing.T) {
	const refusal = "a menu is open in the terminal"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "success", want: "ok"},
		{name: "unconfirmed", err: fmt.Errorf("capture failed: %w", chat.ErrPromptUnconfirmed), want: "unconfirmed"},
		{name: "refused", err: errors.New(refusal)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := serve(t, &Server{SendPrompt: func(id, prompt string) error {
				if id != "moomux:a" || prompt != "fix the test" {
					return fmt.Errorf("unexpected prompt %q for session %q", prompt, id)
				}
				return tc.err
			}})
			request := json.RawMessage(`{"method":"SendPrompt","args":{"id":"moomux:a","prompt":"fix the test"}}`)
			reply := chatWireCall(t, client, request)
			if tc.want == "" {
				result, _ := reply["result"].(map[string]any)
				_, hasOK := result["ok"]
				_, hasUnconfirmed := result["unconfirmed"]
				if reply["err"] != refusal || hasOK || hasUnconfirmed {
					t.Fatalf("expected a refusal without a delivery result, got %v", reply)
				}
				return
			}
			result := chatWireResult(t, reply)
			if len(result) != 1 || result[tc.want] != true {
				t.Fatalf("expected a result with only %q=true, got %v", tc.want, result)
			}
		})
	}
}

func TestClaudeConversationWire(t *testing.T) {
	worktree := claudeWorktree(t)
	transcript := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", prompt.EncodeCwd(worktree), "c1.jsonl")
	body, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	client, _ := serve(t, &Server{Backend: &fakeBackend{sessions: []session.Session{
		{ID: "moomux:a", Agent: "claude", WorktreePath: worktree, TmuxSession: "moomux-a"},
	}}})
	reader := openChatWire(t, client, json.RawMessage(`{"method":"Conversation","args":{"id":"moomux:a"}}`))
	var ack map[string]any
	readLine(t, reader, &ack)
	if chatWireResult(t, ack)["ok"] != true {
		t.Fatalf("expected an acknowledgement on the first line, got %v", ack)
	}
	var reset map[string]any
	readLine(t, reader, &reset)
	key, _ := reset["transcript"].(string)
	items, ok := reset["items"].([]any)
	if reset["reset"] != true || reset["more"] != false || key == "" || !ok || len(items) != 0 {
		t.Fatalf("expected an empty reset and opaque transcript key, got %v", reset)
	}
	if err := os.WriteFile(transcript, body, 0600); err != nil {
		t.Fatal(err)
	}
	var appendFrame map[string]any
	readLine(t, reader, &appendFrame)
	items, ok = appendFrame["items"].([]any)
	if _, hasTranscript := appendFrame["transcript"]; appendFrame["reset"] != false || appendFrame["more"] != false || hasTranscript || !ok || len(items) != 1 {
		t.Fatalf("expected an append with explicit reset=false and more=false, got %v", appendFrame)
	}
	item, ok := items[0].(map[string]any)
	if !ok || item["id"] != "u1:0" || item["role"] != "assistant" || item["kind"] != "text" || item["ts"] != "t" || item["text"] != "hi" {
		t.Fatalf("wrong message shape: %v", items[0])
	}
}
