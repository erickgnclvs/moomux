//go:build darwin || linux

package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

const replyID = "019a1234-0000-7000-8000-000000000111"
const replyText = "Check the two files, please.\nKeep the originals. 🐮"

type replyFixture struct {
	server      *Server
	pane        tmux.CodexPane
	request     Args
	mode        atomic.Value
	turn        atomic.Value
	activeFlags atomic.Value
	statusReads atomic.Int32
	starts      atomic.Int32
	turnReads   atomic.Int32
	stops       atomic.Int32
	steers      atomic.Int32
	onTurns     func()
	onStop      func()
	onSteer     func()
	question    questionFixture
}

// Use a real Unix socket so the peer check and the wire format run together.
func newReplyFixture(t *testing.T) *replyFixture {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "mm-reply-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("CODEX_HOME", home)
	work := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "01", "01")
	control := filepath.Join(home, "app-server-control")
	for _, p := range []string{dir, control} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "rollout-demo-"+replyID+".jsonl")
	const question = "Did the two files finish uploading?"
	data := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q,"source":"vscode","thread_source":"user","originator":"codex-tui","timestamp":"2026-01-01T12:00:00Z"}}
{"type":"event_msg","payload":{"type":"user_message","message":%q}}
{"type":"event_msg","payload":{"type":"agent_message","message":"The upload is complete. The two files are ready to review."}}
`, replyID, work, question)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	sess := session.Session{ID: "demo", TmuxSession: "marked", WorktreePath: work, Agent: "codex"}
	f := &replyFixture{
		pane:    tmux.CodexPane{ClientPID: "543", DaemonPID: os.Getpid(), Daemon: []string{file}, CursorY: 3, Screen: "› " + question + "\n\n──────────\n› Type your message\n──────────"},
		request: Args{ID: sess.ID, AllowChoices: true, CheckReply: true},
	}
	f.server = &Server{Backend: &fakeBackend{sessions: []session.Session{sess}}, RunningAgent: func(string) string { return "codex" }, CodexPane: func(string) tmux.CodexPane { return f.pane }}
	f.mode.Store("idle")
	f.turn.Store("")
	listener, err := net.Listen("unix", filepath.Join(control, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for {
			var req struct {
				ID     int
				Method string
				Params map[string]any
				Result json.RawMessage
			}
			if wsjson.Read(ctx, ws, &req) != nil {
				return
			}
			mode := f.mode.Load().(string)
			turn := f.turn.Load().(string)
			response := map[string]any{"id": req.ID, "result": map[string]any{}}
			switch req.Method {
			case "initialize":
				response["result"] = map[string]string{"userAgent": "codex_cli_rs/0.177.4 (Linux)"}
				if mode == "older-questions" {
					response["result"] = map[string]string{"userAgent": "codex_cli_rs/0.177.3 (Linux)"}
				}
				if mode == "steer-prerelease" {
					response["result"] = map[string]string{"userAgent": "codex_cli_rs/0.177.4-beta (Linux)"}
				}
			case "initialized":
				continue
			case "thread/read":
				f.statusReads.Add(1)
				if !reflect.DeepEqual(req.Params, map[string]any{"threadId": replyID, "includeTurns": false}) {
					t.Errorf("unexpected read: %v", req.Params)
					return
				}
				state := "idle"
				if mode == "active" || mode == "notLoaded" {
					state = mode
				}
				if turn != "" {
					state = "active"
				}
				status := map[string]any{"type": state}
				if flags, _ := f.activeFlags.Load().(json.RawMessage); len(flags) != 0 {
					status["activeFlags"] = flags
				}
				thread := map[string]any{"id": replyID, "path": file, "cwd": work, "originator": "codex-tui", "status": status}
				switch mode {
				case "id", "path", "cwd", "originator":
					thread[mode] = "other"
				case "ephemeral":
					thread[mode] = true
				}
				response["result"] = map[string]any{"thread": thread}
			case "thread/turns/list":
				f.turnReads.Add(1)
				if f.onTurns != nil {
					f.onTurns()
				}
				if req.Params["threadId"] != replyID || turn == "" {
					t.Errorf("unexpected turn list: %v", req.Params)
					return
				}
				if mode == "stop-list-error" {
					response = map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "private detail"}}
				} else {
					status := "inProgress"
					if mode == "steer-completed" {
						status = "completed"
					}
					response["result"] = map[string]any{"data": []map[string]string{{"id": turn, "status": status}}, "nextCursor": nil}
				}
			case "thread/resume":
				if !reflect.DeepEqual(req.Params, map[string]any{"threadId": replyID, "excludeTurns": true}) {
					t.Errorf("unexpected resume: %v", req.Params)
					return
				}
				if !f.question.replay(ctx, ws, req.ID, turn, file, work, mode) {
					return
				}
				continue
			case "": // A response to the question sent by the fixture.
				if !f.question.answer(t, ctx, ws, req.ID, req.Result, mode) {
					return
				}
				continue
			case "turn/interrupt":
				f.stops.Add(1)
				if !reflect.DeepEqual(req.Params, map[string]any{"threadId": replyID, "turnId": turn}) || turn == "" {
					t.Errorf("unexpected interrupt: %v", req.Params)
					return
				}
				if f.onStop != nil {
					f.onStop()
				}
				switch mode {
				case "stop-lost":
					return
				case "stop-shutdown":
					response = map[string]any{"id": req.ID, "error": map[string]any{"code": -32603, "message": "thread shut down before turn interruption completed"}}
				case "stop-reject":
					response = map[string]any{"id": req.ID, "error": map[string]any{"code": -32600, "message": "private detail"}}
				}
			case "turn/steer":
				number := f.steers.Add(1)
				expected := func(text string) map[string]any {
					return map[string]any{"threadId": replyID, "expectedTurnId": turn,
						"input": []any{map[string]any{"type": "text", "text": text}}}
				}
				if turn == "" || !reflect.DeepEqual(req.Params, expected(replyText)) && !reflect.DeepEqual(req.Params, expected(nextSteerText)) {
					t.Errorf("unexpected steer: %v", req.Params)
					return
				}
				if number == 1 && f.onSteer != nil {
					f.onSteer()
				}
				switch mode {
				case "steer-lost":
					return
				case "steer-refused":
					response = map[string]any{"id": req.ID, "error": map[string]any{"code": -32600, "message": "private detail"}}
				default:
					response["result"] = map[string]string{"turnId": turn}
				}
			case "turn/start":
				f.starts.Add(1)
				expected := map[string]any{"threadId": replyID, "input": []any{map[string]any{"type": "text", "text": replyText}}}
				if !reflect.DeepEqual(req.Params, expected) {
					t.Errorf("unexpected turn: %v", req.Params)
					return
				}
				switch mode {
				case "lost":
					return
				case "reject":
					response = map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "private detail"}}
				case "missing":
				default:
					response["result"] = map[string]any{"turn": map[string]string{"id": "accepted", "status": "inProgress"}}
				}
			default:
				t.Errorf("unexpected method %q", req.Method)
				return
			}
			update := json.RawMessage(`{"method":"thread/status/changed","params":{"threadId":"unrelated"}}`)
			if wsjson.Write(ctx, ws, update) != nil || wsjson.Write(ctx, ws, response) != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Close() })
	return f
}

func (f *replyFixture) page(t *testing.T) chat.CodexPage {
	t.Helper()
	result, err := f.server.dispatch("CodexMessages", f.request)
	if err != nil {
		t.Fatal(err)
	}
	return result.(chat.CodexPage)
}

func (f *replyFixture) draft(t *testing.T) Args {
	t.Helper()
	page := f.page(t)
	if page.ReplyToken == "" || page.Thread != replyID || page.ReplyBusy {
		t.Fatalf("missing reply permission: %+v", page)
	}
	return Args{ID: f.request.ID, Thread: page.Thread, Token: page.ReplyToken, Prompt: replyText}
}

func TestCodexReplyWithShadedInput(t *testing.T) {
	f := newReplyFixture(t)
	const answer = "The upload is complete. The two files are ready to review."
	f.pane.Screen = "• The upload is complete. The two files are\n  ready to review.\n\n\n› Start a follow-up\n  in the same chat\n\n  ? for shortcuts"
	f.pane.CursorY = 5
	a := f.draft(t)

	// If the only matching text is now in the draft, a fresh read and
	// the last check before a write must both refuse the destination.
	f.pane.Screen = "• A different conversation entirely.\n\n\n› Did the two files finish uploading?\n\n  ? for shortcuts"
	f.pane.CursorY = 3
	if p := f.page(t); p.ReplyToken != "" || p.Thread != "" || len(p.Choices) != 1 {
		t.Fatalf("draft identified a thread: %+v", p)
	}
	if _, err := f.server.dispatch("SendCodexReply", a); err == nil || f.starts.Load() != 0 {
		t.Fatal("sent a reply after the visible conversation changed")
	}
	f.pane.Screen = "• " + answer + "\n\n\n› Ask Codex to do anything\n\n  ? for shortcuts"
	f.request.Choice = replyID
	if p := f.page(t); p.ReplyToken != "" || p.ReplyBusy || len(p.Items) != 2 {
		t.Fatal("a manual selection enabled replies")
	}
}

func TestCodexReplyChecksWrappedLink(t *testing.T) {
	f := newReplyFixture(t)
	file, err := os.OpenFile(f.pane.Daemon[0], os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintln(file, `{"type":"event_msg","payload":{"type":"agent_message","message":"See [the shared update](https://example.test/community/conversations/comments/12345) for the full result."}}`)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}

	// At 48 columns, the last part of the URL is on the next row.
	f.pane.Columns = 48
	f.pane.CursorY = 5
	f.pane.Screen = "• See the shared update\n  (https://example.test/community/conversations/\n  comments/12345) for the full result.\n\n\n› Ask Codex to do anything\n\n  ? for shortcuts"
	request := f.draft(t)
	f.pane.Columns = 60
	if p := f.page(t); p.ReplyToken != "" || p.Thread != "" {
		t.Fatal("removed a space inside the link away from the pane edge")
	}
	f.pane.Columns = 48
	f.pane.Screen = strings.Replace(f.pane.Screen, "12345", "12346", 1)
	if p := f.page(t); p.ReplyToken != "" || p.Thread != "" || len(p.Choices) != 1 {
		t.Fatalf("wrong link identified the thread: %+v", p)
	}
	if _, err := f.server.dispatch("SendCodexReply", request); err == nil || f.starts.Load() != 0 {
		t.Fatal("sent after the visible link changed")
	}
}

func TestCodexReplyRequiresLiveServer(t *testing.T) {
	f := newReplyFixture(t)
	check := func(busy bool) {
		t.Helper()
		p := f.page(t)
		if p.ReplyToken != "" || p.ReplyBusy != busy || len(p.Items) != 2 {
			t.Fatalf("bad read-only page: %+v", p)
		}
	}
	f.request.CheckReply = false
	check(false)
	f.request.CheckReply = true
	f.request.Choice = replyID
	check(false)
	f.request.Choice = ""
	f.pane.DaemonPID++
	check(false)
	f.pane.DaemonPID--
	f.pane.Rollout = f.pane.Daemon[0]
	check(false)
	f.pane.Rollout = ""
	s := &f.server.Backend.(*fakeBackend).sessions[0]
	s.Conversation = &conversation.Reference{Agent: "codex", ID: replyID}
	check(false)
	s.Conversation = nil
	for _, mode := range []string{"notLoaded", "id", "path", "cwd", "originator", "ephemeral", "active"} {
		f.mode.Store(mode)
		check(mode == "active")
	}
	if f.starts.Load() != 0 {
		t.Fatal("a read started a turn")
	}
}

func TestCodexReplyRechecksBeforeWrite(t *testing.T) {
	f := newReplyFixture(t)
	args := f.draft(t)
	block := func(a Args) {
		t.Helper()
		if _, err := f.server.dispatch("SendCodexReply", a); err == nil || f.starts.Load() != 0 {
			t.Fatalf("accepted changed target or invalid input: %+v", a)
		}
	}
	for _, mutate := range []func(*Args){
		func(a *Args) { a.Prompt = "  \n" },
		func(a *Args) { a.Prompt = "test\x00" },
		func(a *Args) { a.Token = "" },
		func(a *Args) { a.Token = "forged" },
		func(a *Args) { a.Thread = "other" },
		func(a *Args) { a.Choice = replyID },
		func(a *Args) { a.ID = "other" },
	} {
		a := args
		mutate(&a)
		block(a)
	}
	for _, mode := range []string{"notLoaded", "id", "path", "cwd", "active"} {
		f.mode.Store(mode)
		block(args)
	}
	f.mode.Store("idle")
	f.pane.ClientPID = "544"
	block(args)
	f.pane.ClientPID = "543"
	var checks int
	f.server.CodexPane = func(string) tmux.CodexPane {
		checks++
		p := f.pane
		if checks > 1 {
			p.Screen = ""
		}
		return p
	}
	block(args)
	if checks < 2 {
		t.Error("did not recheck the pane after connecting")
	}
	f.server.CodexPane = func(string) tmux.CodexPane { return f.pane }
	f.server.Backend.(*fakeBackend).sessions[0].Archived = true
	block(args)
}

func TestCodexReplyRejectsStaleRevision(t *testing.T) {
	f := newReplyFixture(t)
	first := f.draft(t)
	// A new message in the same file can repeat the exact text of an older one.
	file, err := os.OpenFile(f.pane.Daemon[0], os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintln(file, `{"type":"event_msg","payload":{"type":"agent_message","message":"The upload is complete. The two files are ready to review."}}`)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	current := f.draft(t)
	if current.Token == first.Token {
		t.Fatal("the reply token did not change")
	}
	if _, err := f.server.dispatch("SendCodexReply", first); err == nil || f.starts.Load() != 0 {
		t.Fatal("sent a stale draft")
	}
	if _, err := f.server.dispatch("SendCodexReply", current); err != nil || f.starts.Load() != 1 {
		t.Fatalf("fresh reply failed: %v", err)
	}
}

func TestCodexReplyOneTurn(t *testing.T) {
	f := newReplyFixture(t)
	args := f.draft(t)
	f.mode.Store("reject")
	if _, err := f.server.dispatch("SendCodexReply", args); err == nil || err.Error() == "private detail" {
		t.Fatalf("refusal: %v", err)
	}
	f.mode.Store("idle")
	results := make(chan bool, 2)
	for range 2 {
		go func() {
			got, err := f.server.dispatch("SendCodexReply", args)
			results <- err == nil && got.(Result).OK
		}()
	}
	if a, b := <-results, <-results; a == b || f.starts.Load() != 2 {
		t.Fatalf("wrong number of starts: %d (%t %t)", f.starts.Load(), a, b)
	}
	if p := f.page(t); !p.ReplyBusy || p.ReplyToken != "" {
		t.Error("stale transcript allowed another send")
	}
}

func TestCodexReplyUnconfirmed(t *testing.T) {
	for _, mode := range []string{"lost", "missing"} {
		t.Run(mode, func(t *testing.T) {
			f := newReplyFixture(t)
			args := f.draft(t)
			f.mode.Store(mode)
			got, err := f.server.dispatch("SendCodexReply", args)
			if err != nil || !got.(Result).Unconfirmed || got.(Result).OK {
				t.Fatalf("delivery result: %+v, %v", got, err)
			}
			if _, err = f.server.dispatch("SendCodexReply", args); err == nil || f.starts.Load() != 1 {
				t.Fatal("replayed an unconfirmed turn")
			}
		})
	}
}
