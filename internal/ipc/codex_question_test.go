//go:build darwin || linux

package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/erickgnclvs/moomux/internal/tmux"
)

type questionFixture struct {
	joins, answers, id atomic.Int32
	selected           atomic.Value
}

func (q *questionFixture) replay(ctx context.Context, ws *websocket.Conn, id int, turn, path, cwd, mode string) bool {
	q.joins.Add(1)
	thread := map[string]any{
		"id": replyID, "path": path, "cwd": cwd, "originator": "codex-tui", "ephemeral": false,
		"status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnUserInput"}},
	}
	result := map[string]any{"thread": thread, "collaborationMode": map[string]string{"mode": "plan"}}
	label := "Trips"
	if mode == "changed-option" {
		label = "New album"
	}
	request := fmt.Sprintf(`{"method":"item/tool/requestUserInput","id":%d,"params":{"threadId":%q,"turnId":%q,"itemId":"private-item","questions":[{"id":"private-album","header":"Photos","question":"Which album?","isOther":true,"isSecret":false,"options":[{"label":"Family","description":"Use the family album."},{"label":%q,"description":"Use the travel album."}]}],"isBlocking":true,"autoResolutionMs":null}}`, q.id.Load(), replyID, turn, label)
	return wsjson.Write(ctx, ws, map[string]any{"id": id, "result": result}) == nil && wsjson.Write(ctx, ws, json.RawMessage(request)) == nil
}

func (q *questionFixture) answer(t *testing.T, ctx context.Context, ws *websocket.Conn, id int, result json.RawMessage, mode string) bool {
	q.answers.Add(1)
	var value struct {
		Answers map[string]struct{ Answers []string }
	}
	if id != int(q.id.Load()) || json.Unmarshal(result, &value) != nil || len(value.Answers) != 1 || len(value.Answers["private-album"].Answers) != 1 {
		t.Errorf("bad question response: %d %s", id, result)
		return false
	}
	q.selected.Store(value.Answers["private-album"].Answers[0])
	if mode == "question-lost" {
		return false
	}
	return wsjson.Write(ctx, ws, map[string]any{
		"method": "serverRequest/resolved", "emittedAtMs": 1000,
		"params": map[string]any{"threadId": replyID, "requestId": id},
	}) == nil
}

func newQuestionFixture(t *testing.T) *replyFixture {
	t.Helper()
	f := newReplyFixture(t)
	f.turn.Store("private-turn")
	f.activeFlags.Store(json.RawMessage(`["waitingOnUserInput"]`))
	f.request.CheckActions = []string{"stop", "question"}
	return f
}

func TestCodexQuestionDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, flags, mode string
		actions           []string
		question, stop    bool
	}{
		{"explicit", `["waitingOnUserInput"]`, "", []string{"question", "stop"}, true, true},
		{"independent", `["waitingOnUserInput"]`, "", []string{"question"}, true, false},
		{"older app", `["waitingOnUserInput"]`, "", []string{"stop"}, false, true},
		{"older server", `["waitingOnUserInput"]`, "older-questions", []string{"question", "stop"}, false, true},
		{"approval", `["waitingOnApproval"]`, "", []string{"question", "stop"}, false, true},
		{"mixed", `["waitingOnApproval","waitingOnUserInput"]`, "", []string{"question"}, false, false},
		{"ordinary work", `[]`, "", []string{"question"}, false, false},
		{"unknown", `["waitingOnUserInput","future"]`, "", []string{"question"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuestionFixture(t)
			f.mode.Store(tc.mode)
			f.activeFlags.Store(json.RawMessage(tc.flags))
			f.request.CheckActions = tc.actions
			page := f.page(t)
			if (page.Actions["question"].Token != "") != tc.question || (page.Actions["stop"].Token != "") != tc.stop || page.ReplyToken != "" || !page.ReplyBusy {
				t.Fatalf("wrong offers: %+v", page)
			}
			f.request.Choice = replyID
			if page := f.page(t); len(page.Actions) != 0 || page.ReplyBusy || page.WaitingFor != "" {
				t.Fatalf("picker gave access: %+v", page)
			}
			f.request.Choice = ""
			f.request.CheckReply = false
			if page := f.page(t); len(page.Actions) != 0 || page.ReplyBusy {
				t.Fatalf("passive read gave access: %+v", page)
			}
			if f.question.joins.Load() != 0 || f.question.answers.Load() != 0 {
				t.Fatal("reading Chat joined an active thread")
			}
		})
	}
}

func questionWire(t *testing.T, c *Client, method, token string) map[string]any {
	t.Helper()
	return chatWireCall(t, c, map[string]any{"method": method, "args": map[string]string{"id": "demo", "thread": replyID, "token": token}})
}

func previewQuestion(t *testing.T, c *Client, token string) []string {
	t.Helper()
	card := chatWireResult(t, questionWire(t, c, "OpenChatQuestion", token))
	choices, _ := card["options"].([]any)
	if len(card) != 3 || card["header"] != "Photos" || card["question"] != "Which album?" || len(choices) != 2 {
		t.Fatalf("unexpected question: %v", card)
	}
	var tokens []string
	for i, want := range []string{"Family", "Trips"} {
		option, _ := choices[i].(map[string]any)
		token, _ := option["token"].(string)
		if len(option) != 3 || option["label"] != want || option["description"] == "" || token == "" || strings.Contains(token, "private") || strings.Contains(token, want) {
			t.Fatalf("unsafe or incomplete option: %v", option)
		}
		tokens = append(tokens, token)
	}
	if tokens[0] == tokens[1] {
		t.Fatal("both answers share one token")
	}
	return tokens
}

func TestChatQuestionWire(t *testing.T) {
	f := newQuestionFixture(t)
	c, _ := serve(t, f.server)
	read := json.RawMessage(`{"method":"CodexMessages","args":{"id":"demo","allow_choices":true,"check_reply":true,"check_actions":["stop","question"]}}`)
	page := chatWireResult(t, chatWireCall(t, c, read))
	actions, _ := page["actions"].(map[string]any)
	get := func(k string) string { v, _ := actions[k].(map[string]any); s, _ := v["token"].(string); return s }
	token, stop := get("question"), get("stop")
	if token == "" || token == stop || stop == "" || page["waiting_for"] != "input" || strings.Contains(fmt.Sprint(page), "private-") || f.question.joins.Load() != 0 {
		t.Fatalf("unverified offers: %v", page)
	}
	for _, bad := range []struct{ method, token string }{
		{"OpenChatQuestion", stop}, {"OpenChatQuestion", "forged"}, {"AnswerChatQuestion", token}, {"AnswerChatQuestion", stop},
	} {
		if r := questionWire(t, c, bad.method, bad.token); r["err"] == nil {
			t.Fatalf("wrong action accepted: %v", r)
		}
	}
	if f.question.joins.Load() != 0 {
		t.Fatal("joined on invalid capability")
	}
	tokens := previewQuestion(t, c, token)
	if f.question.joins.Load() != 1 || f.question.answers.Load() != 0 {
		t.Fatal("preview must join once without answering")
	}
	bad := tokens[1][:len(tokens[1])-1] + "!"
	if questionWire(t, c, "AnswerChatQuestion", bad)["err"] == nil || f.question.joins.Load() != 1 {
		t.Fatal("joined with edited answer token")
	}
	result := chatWireResult(t, questionWire(t, c, "AnswerChatQuestion", tokens[1]))
	if !reflect.DeepEqual(result, map[string]any{"resolved": true}) || f.question.selected.Load() != "Trips" || f.question.joins.Load() != 2 {
		t.Fatalf("wrong resolution: %v", result)
	}
	if questionWire(t, c, "AnswerChatQuestion", tokens[0])["err"] == nil {
		t.Fatal("a different answer was accepted for a closed request")
	}
	// Codex can ask the exact same question twice in the same turn.
	f.question.id.Add(1)
	if questionWire(t, c, "AnswerChatQuestion", tokens[0])["err"] == nil {
		t.Fatal("a previous request answered the next question")
	}
	next := previewQuestion(t, c, token)
	if tokens[0] == next[0] || questionWire(t, c, "AnswerChatQuestion", next[0])["err"] != nil || f.question.selected.Load() != "Family" {
		t.Fatal("new request was not independently answerable")
	}
	if f.question.answers.Load() != 2 || f.starts.Load() != 0 || f.stops.Load() != 0 {
		t.Fatal("extra write")
	}
}

func TestChatQuestionStaleTarget(t *testing.T) {
	for _, which := range []string{"another pane", "pane after join", "new turn", "approval", "changed choices", "new envelope", "manual", "raw answer", "wrong thread"} {
		t.Run(which, func(t *testing.T) {
			f := newQuestionFixture(t)
			var switched atomic.Bool
			f.server.CodexPane = func(string) tmux.CodexPane {
				pane := f.pane
				if switched.Load() || which == "pane after join" && f.question.joins.Load() >= 2 {
					pane.ClientPID = "9988"
				}
				return pane
			}
			c, _ := serve(t, f.server)
			key := f.page(t).Actions["question"].Token
			args := Args{ID: "demo", Thread: replyID, Token: previewQuestion(t, c, key)[0]}
			switch which {
			case "another pane":
				switched.Store(true)
			case "new turn":
				f.turn.Store("next")
			case "approval":
				f.activeFlags.Store(json.RawMessage(`["waitingOnApproval"]`))
			case "changed choices":
				f.mode.Store("changed-option")
			case "new envelope":
				f.question.id.Add(1)
			case "manual":
				args.Choice = replyID
			case "raw answer":
				args.Text = "Family"
			case "wrong thread":
				args.Thread = "other"
			}
			if _, err := f.server.dispatch("AnswerChatQuestion", args); err == nil || f.question.answers.Load() != 0 {
				t.Fatal("answered for stale target")
			}
			if which != "pane after join" && which != "changed choices" && which != "new envelope" && f.question.joins.Load() != 1 {
				t.Fatal("joined without a valid turn and action")
			}
		})
	}
}

func TestChatQuestionSingleAnswer(t *testing.T) {
	for _, mode := range []string{"accepted", "question-lost"} {
		t.Run(mode, func(t *testing.T) {
			f := newQuestionFixture(t)
			f.mode.Store(mode)
			c, _ := serve(t, f.server)
			key := f.page(t).Actions["question"].Token
			a, b := previewQuestion(t, c, key), previewQuestion(t, c, key)
			results := make(chan any, 2)
			for _, token := range []string{a[0], b[1]} {
				go func() {
					result, err := f.server.dispatch("AnswerChatQuestion", Args{ID: "demo", Thread: replyID, Token: token})
					if err != nil {
						result = nil
					}
					results <- result
				}()
			}
			x, y := <-results, <-results
			if (x == nil) == (y == nil) || f.question.answers.Load() != 1 {
				t.Fatalf("competing answers: %#v, %#v", x, y)
			}
			if x == nil {
				x = y
			}
			raw, _ := json.Marshal(x)
			want := `{"resolved":true}`
			if mode == "question-lost" {
				want = `{"unconfirmed":true}`
			}
			if string(raw) != want {
				t.Fatalf("bad receipt: %s", raw)
			}
			if _, err := f.server.dispatch("AnswerChatQuestion", Args{ID: "demo", Thread: replyID, Token: a[0]}); err == nil || f.question.answers.Load() != 1 {
				t.Fatal("repeated a submitted answer")
			}
		})
	}
}
