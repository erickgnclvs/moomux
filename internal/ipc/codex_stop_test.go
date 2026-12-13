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
	for _, tc := range []struct{ name, mode, want, flags string }{
		{name: "accepted", want: "ok"},
		{name: "accepted while waiting", want: "ok", flags: `["waitingOnApproval"]`},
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
			f.activeFlags.Store(json.RawMessage(tc.flags))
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

// Codex replaces the input box while a question or approval is open. These
// captures have either a hidden cursor or one on an approval option.
const approvalOverlay = "\n    ▸ Running pwd\n\n  Would you like to run the following command?\n\n" +
	"  Environment: local\n  Reason: Check the current folder.\n\n  $ pwd\n\n" +
	"› 1. Yes, proceed (y)\n  2. No, and tell Codex what to do differently (esc)\n\n" +
	"  Press enter to confirm or esc to cancel\n"

func TestCodexWaitOverlayWire(t *testing.T) {
	const prompt = "› Did the two files finish uploading?\n"
	const input = `["waitingOnUserInput"]`
	const approval = `["waitingOnApproval"]`
	narrow := strings.Replace(approvalOverlay, "following command?", "following\n  command?", 1)
	narrow = strings.Replace(narrow, "to cancel", "to\n  cancel", 1)
	const request = `{"method":"CodexMessages","args":{"id":"demo","allow_choices":true,"check_reply":true,"check_actions":["stop"]}}`
	for _, tc := range []struct {
		name, screen, flags, want string
		idle, cursorOnOption      bool
	}{
		{name: "question", screen: prompt + questionOverlay, flags: input, want: "input"},
		{name: "wrapped footer", screen: prompt + strings.Replace(questionOverlay, " | esc", "\n  esc", 1), flags: input, want: "input"},
		{name: "command", screen: prompt + approvalOverlay, flags: approval, want: "approval"},
		{name: "wrapped command", screen: prompt + narrow, flags: approval, want: "approval"},
		{name: "wrapped command after completion", screen: prompt + narrow, flags: approval, cursorOnOption: true, idle: true},
		{name: "visible option", screen: prompt + approvalOverlay, flags: approval, cursorOnOption: true, want: "approval"},
		{name: "visible option after completion", screen: prompt + approvalOverlay, flags: approval, cursorOnOption: true, idle: true},
		{name: "visible option with wrong flag", screen: prompt + approvalOverlay, flags: input, cursorOnOption: true},
		{name: "unsupported approval", screen: prompt + strings.Replace(approvalOverlay, "run the following command", "continue", 1), flags: approval, cursorOnOption: true},
		{name: "both waits", screen: prompt + approvalOverlay, flags: `["waitingOnUserInput","waitingOnApproval"]`, want: "input"},
		{name: "no history", screen: questionOverlay, flags: input},
		{name: "prompt repeated inside approval", screen: strings.Replace(approvalOverlay, "Check the current folder.", prompt, 1), flags: approval, cursorOnOption: true},
		{name: "other turn", screen: prompt + "\n› Check the other album instead.\n" + questionOverlay, flags: input},
		{name: "answer only", screen: "• The upload is complete. The two files are ready to review.\n" + approvalOverlay, flags: approval},
		{name: "different wait", screen: prompt + approvalOverlay, flags: input},
		{name: "no wait", screen: prompt + questionOverlay, flags: `[]`},
		{name: "finished", screen: prompt + questionOverlay, flags: input, idle: true},
		{name: "copied question", screen: prompt + questionOverlay + "\n  Some other screen", flags: input},
		{name: "prompt in choice", screen: "› Different prompt.\n" + strings.Replace(questionOverlay, "Family", prompt, 1), flags: input},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplyFixture(t)
			f.pane.Screen = tc.screen
			f.pane.CursorY = -1
			if tc.cursorOnOption {
				f.pane.CursorY = strings.Count(tc.screen[:strings.Index(tc.screen, "  2. No")], "\n")
			}
			f.activeFlags.Store(json.RawMessage(tc.flags))
			if !tc.idle {
				f.turn.Store("turn-one")
			}
			client, _ := serve(t, f.server)
			page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(request)))
			if page["reply_token"] != nil {
				t.Fatal("offered Send from an overlay", page)
			}
			if tc.want == "" {
				if f.turnReads.Load() != 0 {
					t.Fatal("listed turns for an unverified overlay")
				}
				if page["thread"] != "" || page["choices"] == nil || page["waiting_for"] != nil || page["reply_busy"] != nil || page["actions"] != nil || len(page["items"].([]any)) != 0 {
					t.Fatalf("unverified overlay bypassed picker: %v", page)
				}
				return
			}
			if page["thread"] != replyID || page["waiting_for"] != tc.want || page["reply_busy"] != true || page["actions"] == nil || f.statusReads.Load() != 1 {
				t.Fatalf("expected verified wait with one live read, got %v, reads=%d", page, f.statusReads.Load())
			}
			token := page["actions"].(map[string]any)["stop"].(map[string]any)["token"].(string)
			result := chatWireResult(t, chatWireCall(t, client, stopWireRequest(replyID, token)))
			if result["ok"] != true || f.stops.Load() != 1 || f.statusReads.Load() != 2 {
				t.Fatalf("expected one verified Stop: %v", result)
			}
		})
	}
}

func TestCodexWaitRejectsStaleSend(t *testing.T) {
	f := newReplyFixture(t)
	page, err := f.server.codexMessages(f.request)
	if err != nil || page.ReplyToken == "" {
		t.Fatalf("missing idle token: %v", err)
	}
	// The server is idle but the last approval menu is still visible. Its
	// selected option and blank borders look like a shaded input box.
	f.pane.Screen = "› Did the two files finish uploading?\n" + approvalOverlay
	f.pane.CursorY = strings.Count(f.pane.Screen[:strings.Index(f.pane.Screen, "  2. No")], "\n")
	client, _ := serve(t, f.server)
	reply := chatWireCall(t, client, map[string]any{
		"method": "SendCodexReply",
		"args":   map[string]string{"id": "demo", "thread": replyID, "token": page.ReplyToken, "prompt": replyText},
	})
	if reply["err"] == nil || f.starts.Load() != 0 {
		t.Fatalf("sent a reply through a stale approval menu: %v", reply)
	}
}

func TestStopChatTurnRechecksWait(t *testing.T) {
	for _, change := range []string{"status", "pane"} {
		t.Run(change, func(t *testing.T) {
			f := newReplyFixture(t)
			f.turn.Store("turn-one")
			f.activeFlags.Store(json.RawMessage(`["waitingOnUserInput"]`))
			var changed atomic.Bool
			f.server.CodexPane = func(string) tmux.CodexPane {
				pane := f.pane
				pane.CursorY = -1
				pane.Screen = "› Did the two files finish uploading?\n"
				if changed.Load() {
					pane.Screen += approvalOverlay
				} else {
					pane.Screen += questionOverlay
				}
				return pane
			}
			f.onTurns = func() {
				if change == "pane" && f.turnReads.Load() == 2 {
					changed.Store(true)
				}
			}
			client, _ := serve(t, f.server)
			token := readStopToken(t, client)
			if change == "status" {
				f.activeFlags.Store(json.RawMessage(`["waitingOnApproval"]`))
			}
			reply := chatWireCall(t, client, stopWireRequest(replyID, token))
			if reply["err"] == nil || f.stops.Load() != 0 {
				t.Fatalf("interrupted despite a disagreement between the pane and server: %v", reply)
			}
		})
	}
}
