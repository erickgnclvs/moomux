//go:build darwin || linux

package ipc

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

const stopRead = `{"method":"CodexMessages","args":{"id":"demo","check_reply":true,"check_actions":["unknown","stop"]}}`

func readStopToken(t *testing.T, client *Client) string {
	t.Helper()
	page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(stopRead)))
	actions, _ := page["actions"].(map[string]any)
	stop, _ := actions["stop"].(map[string]any)
	token, _ := stop["token"].(string)
	if page["reply_busy"] != true || token == "" || len(actions) != 1 || strings.Contains(token, "turn-one") {
		t.Fatalf("expected busy with one opaque Stop action, got %v", page)
	}
	return token
}

func stopWireRequest(thread, token string) map[string]any {
	return map[string]any{"method": "StopChatTurn", "args": map[string]string{"id": "demo", "thread": thread, "token": token}}
}

func TestCodexStopDiscoveryWire(t *testing.T) {
	for _, tc := range []struct {
		name, mode, turn, args string
		busy, checks           bool
	}{
		{name: "legacy", turn: "turn-one", args: `"check_reply":true`, busy: true},
		{name: "unsupported action", turn: "turn-one", args: `"check_reply":true,"check_actions":["unknown"]`, busy: true},
		{name: "without reply check", turn: "turn-one", args: `"check_actions":["stop"]`},
		{name: "idle", args: `"check_reply":true,"check_actions":["stop"]`},
		{name: "manual choice", turn: "turn-one", args: `"check_reply":true,"check_actions":["stop"],"allow_choices":true,"choice":"` + replyID + `"`},
		{name: "pinned", turn: "turn-one", args: `"check_reply":true,"check_actions":["stop"]`},
		{name: "turn lookup refused", mode: "stop-list-error", turn: "turn-one", args: `"check_reply":true,"check_actions":["stop"]`, busy: true, checks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplyFixture(t)
			f.mode.Store(tc.mode)
			f.turn.Store(tc.turn)
			if tc.name == "pinned" {
				f.server.Backend.(*fakeBackend).sessions[0].Conversation = &conversation.Reference{Agent: "codex", ID: replyID}
			}
			client, _ := serve(t, f.server)
			args := `{"method":"CodexMessages","args":{"id":"demo",` + tc.args + `}}`
			page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(args)))
			_, hasActions := page["actions"]
			if hasActions || (page["reply_busy"] == true) != tc.busy || (f.turnReads.Load() != 0) != tc.checks {
				t.Fatalf("unexpected Stop discovery: %v, turn reads=%d", page, f.turnReads.Load())
			}
		})
	}
}

func TestStopChatTurnWire(t *testing.T) {
	for _, tc := range []struct{ name, mode, want string }{
		{name: "accepted", want: "ok"},
		{name: "unknown delivery", mode: "stop-lost", want: "unconfirmed"},
		{name: "shutdown after admission", mode: "stop-shutdown", want: "unconfirmed"},
		{name: "refused", mode: "stop-reject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplyFixture(t)
			f.server.Interrupt = func(string) error {
				t.Error("Stop fell back to terminal interrupt")
				return nil
			}
			f.turn.Store("turn-one")
			client, _ := serve(t, f.server)
			token := readStopToken(t, client)
			f.turn.Store("turn-two")
			current := readStopToken(t, client)
			// More transcript output during the same turn must leave Stop valid.
			file, err := os.OpenFile(f.pane.Daemon[0], os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = fmt.Fprintln(file, `{"type":"event_msg","payload":{"type":"agent_message","message":"Checking one more file."}}`)
			file.Close()
			if err != nil {
				t.Fatal(err)
			}
			for _, bad := range []map[string]any{
				stopWireRequest(replyID, token),
				stopWireRequest("stale-thread", current),
				stopWireRequest(replyID, "wrong-token"),
			} {
				reply := chatWireCall(t, client, bad)
				msg, _ := reply["err"].(string)
				if msg == "" || f.stops.Load() != 0 {
					t.Fatalf("accepted an obsolete Stop: %v", reply)
				}
			}
			f.mode.Store(tc.mode)
			request := stopWireRequest(replyID, current)
			if tc.want == "" {
				reply := chatWireCall(t, client, request)
				if msg, _ := reply["err"].(string); msg == "" || strings.Contains(msg, "private detail") {
					t.Fatalf("expected a public refusal, got %v", reply)
				}
			} else {
				// Two independent socket calls may arrive together.
				first := openChatWire(t, client, request)
				second := openChatWire(t, client, request)
				var reply, duplicate map[string]any
				readLine(t, first, &reply)
				readLine(t, second, &duplicate)
				if reply["err"] != nil {
					reply, duplicate = duplicate, reply
				}
				if duplicate["err"] == nil {
					t.Fatalf("accepted concurrent Stop: %v", duplicate)
				}
				result := chatWireResult(t, reply)
				if result[tc.want] != true || (result["ok"] == true) == (result["unconfirmed"] == true) {
					t.Fatalf("expected %q alone, got %v", tc.want, result)
				}
				page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(stopRead)))
				if _, hasActions := page["actions"]; hasActions || page["reply_busy"] != true {
					t.Fatalf("operation still offered after delivery may have occurred: %v", page)
				}
				if duplicate := chatWireCall(t, client, request); duplicate["err"] == nil {
					t.Fatalf("accepted a repeated Stop: %v", duplicate)
				}
			}
			if f.stops.Load() != 1 || f.starts.Load() != 0 {
				t.Fatalf("expected one interrupt and no starts, got %d stops, %d starts", f.stops.Load(), f.starts.Load())
			}
		})
	}
}

func TestCodexStopHiddenWhileReplyPending(t *testing.T) {
	f := newReplyFixture(t)
	client, _ := serve(t, f.server)
	page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(stopRead)))
	send := map[string]any{
		"method": "SendCodexReply",
		"args":   map[string]any{"id": "demo", "thread": page["thread"], "token": page["reply_token"], "prompt": replyText},
	}
	if result := chatWireResult(t, chatWireCall(t, client, send)); result["ok"] != true {
		t.Fatalf("reply failed: %v", result)
	}
	page = chatWireResult(t, chatWireCall(t, client, json.RawMessage(stopRead)))
	if _, hasActions := page["actions"]; hasActions || page["reply_busy"] != true || f.turnReads.Load() != 0 {
		t.Fatalf("pending send must stay busy without a turn lookup: %v", page)
	}
}

func TestStopChatTurnRemainsReservedAfterPaneReconnects(t *testing.T) {
	f := newReplyFixture(t)
	f.turn.Store("turn-one")
	var reconnected atomic.Bool
	f.server.CodexPane = func(string) tmux.CodexPane {
		pane := f.pane
		if reconnected.Load() {
			pane.ClientPID = "544"
		}
		return pane
	}
	client, _ := serve(t, f.server)
	before := readStopToken(t, client)
	reconnected.Store(true)
	after := readStopToken(t, client)
	if before == after {
		t.Fatal("reconnecting must invalidate the old Stop token")
	}
	reconnected.Store(false)
	f.mode.Store("stop-lost")
	if result := chatWireResult(t, chatWireCall(t, client, stopWireRequest(replyID, before))); result["unconfirmed"] != true {
		t.Fatalf("expected unconfirmed Stop, got %v", result)
	}

	reconnected.Store(true)
	page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(stopRead)))
	if _, hasActions := page["actions"]; hasActions {
		t.Errorf("reconnected pane still offers Stop for the same turn: %v", page)
	}
	reply := chatWireCall(t, client, stopWireRequest(replyID, after))
	if reply["err"] == nil || f.stops.Load() != 1 {
		t.Fatalf("reconnected pane sent a second Stop: %v", reply)
	}
}

func TestStopChatTurnChecksLiveTurnOnce(t *testing.T) {
	f := newReplyFixture(t)
	f.turn.Store("turn-one")
	client, _ := serve(t, f.server)
	token := readStopToken(t, client)
	before := f.turnReads.Load()
	reply := chatWireResult(t, chatWireCall(t, client, stopWireRequest(replyID, token)))
	if reads := f.turnReads.Load() - before; reply["ok"] != true || reads != 1 {
		t.Fatalf("expected one preflight turn lookup, got %d with result %v", reads, reply)
	}
}

func TestStopChatTurnRechecksPane(t *testing.T) {
	f := newReplyFixture(t)
	f.turn.Store("turn-one")
	var paneChanged atomic.Bool
	f.server.CodexPane = func(string) tmux.CodexPane {
		pane := f.pane
		if paneChanged.Load() {
			pane.ClientPID = "544"
		}
		return pane
	}
	f.onTurns = func() {
		if f.turnReads.Load() == 2 {
			paneChanged.Store(true)
		}
	}
	client, _ := serve(t, f.server)
	token := readStopToken(t, client)
	reply := chatWireCall(t, client, stopWireRequest(replyID, token))
	if reply["err"] == nil || !paneChanged.Load() || f.stops.Load() != 0 {
		t.Fatalf("accepted Stop after the pane client changed: %v", reply)
	}
}
