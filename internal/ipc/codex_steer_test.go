//go:build darwin || linux

package ipc

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/tmux"
)

const steerRead = `{"method":"CodexMessages","args":{"id":"demo","check_reply":true,"check_actions":["steer"]}}`
const nextSteerText = "Compare the copies after checking the originals."

func steerToken(page map[string]any) string {
	actions, _ := page["actions"].(map[string]any)
	offer, _ := actions["steer"].(map[string]any)
	token, _ := offer["token"].(string)
	return token
}

func readSteerToken(t *testing.T, client *Client, id string) string {
	t.Helper()
	request := json.RawMessage(strings.Replace(steerRead, "demo", id, 1))
	page := chatWireResult(t, chatWireCall(t, client, request))
	token := steerToken(page)
	if token == "" || strings.Contains(token, "turn-one") || page["reply_busy"] != true ||
		page["reply_token"] != nil || page["waiting_for"] != nil {
		t.Fatalf("expected an opaque follow-up offer on a busy page, got %v", page)
	}
	return token
}

func steerWireRequest(id, thread, token, prompt string) map[string]any {
	return map[string]any{"method": "SteerChatTurn",
		"args": map[string]string{"id": id, "thread": thread, "token": token, "prompt": prompt}}
}

func TestCodexSteerDiscoveryWire(t *testing.T) {
	for _, tc := range []struct {
		name, flags, mode, args string
		offer, idle             bool
	}{
		{name: "opted in", flags: `[]`, offer: true},
		{name: "combined checks", flags: `[]`, args: `"check_reply":true,"check_actions":["stop","steer","question"]`, offer: true},
		{name: "legacy", flags: `[]`, args: `"check_reply":true`},
		{name: "no reply check", flags: `[]`, args: `"check_actions":["steer"]`},
		{name: "manual choice", flags: `[]`, args: `"check_reply":true,"check_actions":["steer"],"allow_choices":true,"choice":"` + replyID + `"`},
		{name: "idle", flags: `[]`, idle: true},
		{name: "completed turn", flags: `[]`, mode: "steer-completed"},
		{name: "older server", flags: `[]`, mode: "older-questions"},
		{name: "prerelease server", flags: `[]`, mode: "steer-prerelease"},
		{name: "missing flags"},
		{name: "null flags", flags: `null`},
		{name: "malformed flags", flags: `{}`},
		{name: "input wait", flags: `["waitingOnUserInput"]`},
		{name: "approval wait", flags: `["waitingOnApproval"]`},
		{name: "unknown flag", flags: `["futureWait"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplyFixture(t)
			f.mode.Store(tc.mode)
			f.activeFlags.Store(json.RawMessage(tc.flags))
			if !tc.idle {
				f.turn.Store("turn-one")
			}
			client, _ := serve(t, f.server)
			request := steerRead
			if tc.args != "" {
				request = `{"method":"CodexMessages","args":{"id":"demo",` + tc.args + `}}`
			}
			page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(request)))
			if (steerToken(page) != "") != tc.offer {
				t.Fatalf("expected steer offer %t, got %v", tc.offer, page)
			}
			if tc.offer {
				actions, _ := page["actions"].(map[string]any)
				offer, _ := actions["steer"].(map[string]any)
				if len(offer) != 1 || page["reply_busy"] != true || page["reply_token"] != nil ||
					page["waiting_for"] != nil || f.turnReads.Load() != 1 || f.statusReads.Load() != 1 {
					t.Fatalf("expected one verified active lookup and an opaque offer, got %v with %d status and %d turn reads",
						page, f.statusReads.Load(), f.turnReads.Load())
				}
				if tc.name == "combined checks" && (actions["stop"] == nil || actions["question"] != nil) {
					t.Fatalf("combined check lost Stop or offered a question without a wait: %v", actions)
				}
			}
		})
	}
}

func TestSteerChatTurnRechecksWire(t *testing.T) {
	f := newReplyFixture(t)
	f.turn.Store("turn-one")
	f.activeFlags.Store(json.RawMessage(`[]`))
	var changePane, changed atomic.Bool
	f.server.CodexPane = func(string) tmux.CodexPane {
		pane := f.pane
		if changed.Load() {
			pane.ClientPID = "544"
		}
		return pane
	}
	f.onTurns = func() {
		if changePane.Load() {
			changed.Store(true)
		}
	}

	client, _ := serve(t, f.server)
	token := readSteerToken(t, client, "demo")
	file, err := os.OpenFile(f.pane.Daemon[0], os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintln(file, `{"type":"event_msg","payload":{"type":"agent_message","message":"Checking one more file."}}`)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if current := readSteerToken(t, client, "demo"); current != token {
		t.Fatal("assistant output invalidated the follow-up for the same turn")
	}

	invalid := steerWireRequest("demo", replyID, token, replyText)
	invalid["args"].(map[string]string)["choice"] = replyID
	refuse := func(request map[string]any) {
		t.Helper()
		if reply := chatWireCall(t, client, request); reply["err"] == nil || f.steers.Load() != 0 {
			t.Fatalf("sent an invalid follow-up: %v", reply)
		}
	}
	refuse(invalid)
	refuse(steerWireRequest("demo", "different-thread", token, replyText))
	refuse(steerWireRequest("demo", replyID, "different-token", replyText))
	refuse(steerWireRequest("demo", replyID, token, "  "))
	refuse(steerWireRequest("demo", replyID, token, "typed\x00text"))
	f.activeFlags.Store(json.RawMessage(`["waitingOnApproval"]`))
	refuse(steerWireRequest("demo", replyID, token, replyText))
	f.activeFlags.Store(json.RawMessage(`[]`))
	f.turn.Store("turn-two")
	refuse(steerWireRequest("demo", replyID, token, replyText))

	current := readSteerToken(t, client, "demo")
	changePane.Store(true)
	refuse(steerWireRequest("demo", replyID, current, replyText))
	if !changed.Load() {
		t.Fatal("the pane did not change during the live turn check")
	}
	changePane.Store(false)
	changed.Store(false)
	reply := chatWireResult(t, chatWireCall(t, client, steerWireRequest("demo", replyID, current, replyText)))
	if len(reply) != 1 || reply["ok"] != true || f.steers.Load() != 1 || f.starts.Load() != 0 || f.stops.Load() != 0 {
		t.Fatalf("expected one active follow-up and no other writes: %v", reply)
	}
}

// The fixture holds one Codex response to distinguish an in-flight
// reservation from one held after a receipt.
func holdTurnReceipt(t *testing.T) (hold, wait, release func()) {
	t.Helper()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	return func() {
			close(entered)
			select {
			case <-proceed:
			case <-time.After(4 * time.Second):
				t.Error("fixture did not release the Codex response")
			}
		}, func() {
			t.Helper()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not reach the fixture")
			}
		}, func() { once.Do(func() { close(proceed) }) }
}

func TestSteerChatTurnDeduplicatesAcrossPanes(t *testing.T) {
	for _, tc := range []struct{ name, mode, receipt string }{
		{"accepted", "", "ok"},
		{"unknown delivery", "steer-lost", "unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplyFixture(t)
			f.mode.Store(tc.mode)
			f.turn.Store("turn-one")
			f.activeFlags.Store(json.RawMessage(`[]`))
			backend := f.server.Backend.(*fakeBackend)
			other := backend.sessions[0]
			other.ID, other.TmuxSession = "second", "second-pane"
			backend.sessions = append(backend.sessions, other)
			f.server.CodexPane = func(name string) tmux.CodexPane {
				pane := f.pane
				if name == other.TmuxSession {
					pane.ClientPID = "544"
				}
				return pane
			}
			hold, wait, release := holdTurnReceipt(t)
			defer release()
			f.onSteer = hold

			client, _ := serve(t, f.server)
			token := readSteerToken(t, client, "demo")
			otherToken := readSteerToken(t, client, "second")
			if token == otherToken {
				t.Fatal("the offer must identify the pane")
			}
			first := openChatWire(t, client, steerWireRequest("demo", replyID, token, replyText))
			wait()
			duplicate := steerWireRequest("second", replyID, otherToken, replyText)
			if reply := chatWireCall(t, client, duplicate); reply["err"] == nil {
				t.Fatalf("concurrent duplicate reached Codex: %v", reply)
			}
			release()
			var response map[string]any
			readLine(t, first, &response)
			if result := chatWireResult(t, response); len(result) != 1 || result[tc.receipt] != true {
				t.Fatalf("expected %s receipt, got %v", tc.receipt, result)
			}
			if reply := chatWireCall(t, client, duplicate); reply["err"] == nil || f.steers.Load() != 1 {
				t.Fatalf("late duplicate reached Codex: %v", reply)
			}

			f.mode.Store("")
			distinct := steerWireRequest("demo", replyID, token, nextSteerText)
			if result := chatWireResult(t, chatWireCall(t, client, distinct)); result["ok"] != true ||
				f.steers.Load() != 2 || f.starts.Load() != 0 || f.stops.Load() != 0 {
				t.Fatalf("the same offer must accept distinct text without a terminal write: %v", result)
			}
		})
	}
}

func TestSteerChatTurnAllowsRetryAfterRefusal(t *testing.T) {
	f := newReplyFixture(t)
	f.turn.Store("turn-one")
	f.activeFlags.Store(json.RawMessage(`[]`))
	f.mode.Store("steer-refused")
	client, _ := serve(t, f.server)
	token := readSteerToken(t, client, "demo")
	request := steerWireRequest("demo", replyID, token, replyText)
	reply := chatWireCall(t, client, request)
	if msg, _ := reply["err"].(string); msg == "" || strings.Contains(msg, "private detail") || f.steers.Load() != 1 {
		t.Fatalf("expected a public refusal after one attempt, got %v", reply)
	}
	f.mode.Store("")
	if result := chatWireResult(t, chatWireCall(t, client, request)); result["ok"] != true || f.steers.Load() != 2 || f.starts.Load() != 0 {
		t.Fatalf("expected an explicit retry to reach Codex once, got %v", result)
	}
}

func TestSteerChatTurnBlockedByPendingStop(t *testing.T) {
	f := newReplyFixture(t)
	f.turn.Store("turn-one")
	f.activeFlags.Store(json.RawMessage(`[]`))
	hold, wait, release := holdTurnReceipt(t)
	defer release()
	f.onStop = hold
	client, _ := serve(t, f.server)
	steer := readSteerToken(t, client, "demo")
	stop := readStopToken(t, client)
	pending := openChatWire(t, client, stopWireRequest(replyID, stop))
	wait()

	page := chatWireResult(t, chatWireCall(t, client, json.RawMessage(steerRead)))
	reply := chatWireCall(t, client, steerWireRequest("demo", replyID, steer, replyText))
	if steerToken(page) != "" || page["reply_busy"] != true || reply["err"] == nil || f.steers.Load() != 0 {
		t.Fatalf("pending Stop allowed a follow-up: page=%v, result=%v", page, reply)
	}
	release()
	var receipt map[string]any
	readLine(t, pending, &receipt)
	if chatWireResult(t, receipt)["ok"] != true || f.stops.Load() != 1 || f.starts.Load() != 0 {
		t.Fatalf("expected Stop alone to reach Codex: %v", receipt)
	}
}
