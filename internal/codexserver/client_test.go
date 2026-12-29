package codexserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	activeTurnPage = `"result":{"data":[{"id":"turn-a","status":"inProgress"}],"nextCursor":null}`
	rejection      = `"error":{"code":-32600,"message":"rejected"}`
)

func TestActiveTurn(t *testing.T) {
	for _, test := range []struct {
		name, response, want string
	}{
		{"active", activeTurnPage, "turn-a"},
		{"missing", `"result":{"data":[]}`, ""},
		{"idle", `"result":{"data":[{"id":"turn-a","status":"completed"}]}`, ""},
		{"ambiguous", `"result":{"data":[{"id":"turn-a","status":"inProgress"},{"id":"turn-b","status":"inProgress"}]}`, ""},
		{"blank ID", `"result":{"data":[{"id":" ","status":"inProgress"}]}`, ""},
		{"malformed", `"result":{"data":[{"id":7,"status":"inProgress"}]}`, ""},
		{"unsupported", `"error":{"code":-32601,"message":"method not found"}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, ctx := testClient(t, func(_ Target) []exchange {
				return []exchange{turnList(test.response)}
			})
			turn, err := client.ActiveTurn(ctx)
			var wantErr error
			if test.want == "" {
				wantErr = ErrUnavailable
			}
			if turn != test.want || !errors.Is(err, wantErr) {
				t.Fatalf("ActiveTurn = (%q, %v), want (%q, %v)", turn, err, test.want, wantErr)
			}
		})
	}
}

func TestInterrupt(t *testing.T) {
	for _, test := range []struct {
		name, turn, state, latest, receipt string
		want                               error
	}{
		{"targeted", "turn-a", "active", activeTurnPage, `"result":{}`, nil},
		{"additive receipt", "turn-a", "active", activeTurnPage, `"result":{"extra":true}`, nil},
		{"refused", "turn-a", "active", activeTurnPage, rejection, ErrRejected},
		{"lost receipt", "turn-a", "active", activeTurnPage, "disconnect", ErrUncertain},
		{"missing receipt", "turn-a", "active", activeTurnPage, `"result":null`, ErrUncertain},
		{"wrong receipt type", "turn-a", "active", activeTurnPage, `"result":[]`, ErrUncertain},
		{"malformed error", "turn-a", "active", activeTurnPage, `"error":{}`, ErrUncertain},
		{"shutdown after admission", "turn-a", "active", activeTurnPage, `"error":{"code":-32603,"message":"thread shut down"}`, ErrUncertain},
		{"idle", "turn-a", "idle", "", "", ErrUnavailable},
		{"stale", "turn-a", "active", strings.ReplaceAll(activeTurnPage, "turn-a", "turn-b"), "", ErrUnavailable},
		{"empty target", "", "", "", "", ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, ctx := testClient(t, func(target Target) []exchange {
				var script []exchange
				if test.state != "" {
					script = append(script, threadRead(target, test.state))
				}
				if test.latest != "" {
					script = append(script, turnList(test.latest))
				}
				if test.receipt != "" {
					script = append(script, exchange{"turn/interrupt", map[string]any{"threadId": "thread", "turnId": "turn-a"}, test.receipt})
				}
				return script
			})
			var verify func(string, ThreadStatus) error
			if test.turn != "" {
				verify = func(active string, _ ThreadStatus) error {
					if active != test.turn {
						return ErrUnavailable
					}
					return nil
				}
			}
			if err := client.Interrupt(ctx, verify); !errors.Is(err, test.want) {
				t.Fatalf("Interrupt = %v, want %v", err, test.want)
			}
		})
	}
}

func TestTargetedInterruptSupport(t *testing.T) {
	for _, test := range []struct {
		userAgent string
		want      bool
	}{
		{"codex_cli_rs/0.170.0 (Linux)", false},
		{"codex_cli_rs/0.171.0 (Linux)", true},
		{"codex_cli_rs/0.177.4 (Linux)", true},
		{"codex_cli_rs/0.171.0-alpha.1 (Linux)", false},
		{"codex_cli_rs (Linux)", false},
		{"", false},
	} {
		if got := supportsTargetedInterrupt(test.userAgent); got != test.want {
			t.Errorf("supportsTargetedInterrupt(%q) = %v, want %v", test.userAgent, got, test.want)
		}
	}
	client, ctx := testClient(t, func(_ Target) []exchange { return nil })
	client.targetedInterrupt = false
	if turn, err := client.ActiveTurn(ctx); turn != "" || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ActiveTurn on older server = (%q, %v)", turn, err)
	}
	if err := client.Interrupt(ctx, func(string, ThreadStatus) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Interrupt on older server = %v", err)
	}
}

func TestStartIgnoresUnsolicitedMessages(t *testing.T) {
	client, ctx := testClient(t, func(target Target) []exchange {
		return []exchange{
			threadRead(target, "idle"),
			{"turn/start", map[string]any{"threadId": "thread", "input": []any{map[string]any{"type": "text", "text": "A reply"}}}, `"result":{"turn":{"id":"turn-a"}}`},
		}
	})
	client.targetedInterrupt = false
	if err := client.Start(ctx, "A reply"); err != nil {
		t.Fatal(err)
	}
}

type exchange struct {
	method   string
	params   map[string]any
	response string
}

func turnList(response string) exchange {
	return exchange{"thread/turns/list", map[string]any{
		"threadId": "thread", "limit": float64(1), "sortDirection": "desc", "itemsView": "notLoaded",
	}, response}
}

func threadRead(target Target, state string) exchange {
	return exchange{"thread/read", map[string]any{"threadId": "thread", "includeTurns": false},
		fmt.Sprintf(`"result":{"thread":{"id":"thread","path":%q,"cwd":%q,"originator":"codex-tui","status":{"type":%q}}}`, target.Rollout, target.CWD, state)}
}

func testClient(t *testing.T, exchanges func(Target) []exchange) (*Client, context.Context) {
	t.Helper()
	worktree := t.TempDir()
	target := Target{Thread: "thread", CWD: worktree, Rollout: filepath.Join(worktree, "rollout.jsonl")}
	if err := os.WriteFile(target.Rollout, nil, 0600); err != nil {
		t.Fatal(err)
	}
	script := exchanges(target)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		for i, want := range script {
			var request struct {
				ID     int
				Method string
				Params map[string]any
			}
			if err := wsjson.Read(ctx, conn, &request); err != nil {
				t.Error(err)
				return
			}
			if request.ID != i+1 || request.Method != want.method || !reflect.DeepEqual(request.Params, want.params) {
				t.Errorf("request %d = %+v, want %s %v", i+1, request, want.method, want.params)
				return
			}
			if want.response == "disconnect" {
				return
			}
			frames := []string{
				`{"method":"turn/started"}`,
				fmt.Sprintf(`{"id":"%d","result":{}}`, request.ID),
				`{"id":"question","method":"item/tool/requestUserInput","params":{}}`,
				fmt.Sprintf(`{"id":%d,"method":"item/tool/requestUserInput","params":{}}`, request.ID),
				fmt.Sprintf(`{"id":%d,"result":{}}`, request.ID-1),
				fmt.Sprintf(`{"id":%d,%s}`, request.ID, want.response),
			}
			for _, frame := range frames {
				if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
					t.Error(err)
					return
				}
			}
		}
		var extra json.RawMessage
		if err := wsjson.Read(ctx, conn, &extra); err == nil {
			t.Errorf("unexpected extra request %s", extra)
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{conn: conn, target: target, targetedInterrupt: true}
	t.Cleanup(func() {
		client.Close()
		<-done
	})
	return client, ctx
}

func TestSteeringCapability(t *testing.T) {
	for _, tt := range []struct {
		name, version, state, flags string
		want                        bool
	}{
		{"supported", "0.177.4", "active", `[]`, true},
		{"newer", "0.178.0", "active", `[]`, true},
		{"older", "0.177.3", "active", `[]`, false},
		{"prerelease", "0.177.4-alpha.1", "active", `[]`, false},
		{"idle", "0.177.4", "idle", `[]`, false},
		{"active flags missing", "0.177.4", "active", "", false},
		{"active flags null", "0.177.4", "active", `null`, false},
		{"active flags malformed", "0.177.4", "active", `{}`, false},
		{"unknown flag", "0.177.4", "active", `["futureWait"]`, false},
		{"question", "0.177.4", "active", `["waitingOnUserInput"]`, false},
		{"approval", "0.177.4", "active", `["waitingOnApproval"]`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, ctx := testClient(t, func(target Target) []exchange {
				return []exchange{steeringStatus(target, tt.state, tt.flags)}
			})
			client.steeringSupported = supportsTurnSteering("codex_cli_rs/" + tt.version + " (Linux)")
			status, err := client.Status(ctx)
			if err != nil || status.CanSteer != tt.want || status.Active != (tt.state == "active") {
				t.Fatalf("Status = (%+v, %v), want CanSteer %v and state %s", status, err, tt.want, tt.state)
			}
		})
	}
}

func TestSteer(t *testing.T) {
	const prompt = "Check the fixture label.\nKeep the sample."
	for _, tt := range []struct {
		name, version, flags, latest, receipt string
		want                                  error
	}{
		{"same turn", "0.177.4", `[]`, activeTurnPage, `"result":{"turnId":"turn-a"}`, nil},
		{"authoritative refusal", "0.177.4", `[]`, activeTurnPage, rejection, ErrRejected},
		{"unknown method", "0.177.4", `[]`, activeTurnPage, `"error":{"code":-32601,"message":"unknown method"}`, ErrRejected},
		{"wrong turn receipt", "0.177.4", `[]`, activeTurnPage, `"result":{"turnId":"turn-b"}`, ErrUncertain},
		{"contradictory turn receipt", "0.177.4", `[]`, activeTurnPage, `"result":{"turnId":"turn-b","turnId":"turn-a"}`, ErrUncertain},
		{"case-aliased turn receipt", "0.177.4", `[]`, activeTurnPage, `"result":{"TurnID":"turn-b","turnId":"turn-a"}`, ErrUncertain},
		{"duplicate response ID", "0.177.4", `[]`, activeTurnPage, `"id":3,"result":{"turnId":"turn-a"}`, ErrUncertain},
		{"case-aliased response ID", "0.177.4", `[]`, activeTurnPage, `"ID":3,"result":{"turnId":"turn-a"}`, ErrUncertain},
		{"duplicate result", "0.177.4", `[]`, activeTurnPage, `"result":{"turnId":"turn-b"},"result":{"turnId":"turn-a"}`, ErrUncertain},
		{"case-aliased result", "0.177.4", `[]`, activeTurnPage, `"Result":{"turnId":"turn-b"},"result":{"turnId":"turn-a"}`, ErrUncertain},
		{"case-aliased error", "0.177.4", `[]`, activeTurnPage, `"Error":{"code":-32600,"message":"rejected"}`, ErrUncertain},
		{"duplicate error code", "0.177.4", `[]`, activeTurnPage, `"error":{"code":-32603,"code":-32600,"message":"rejected"}`, ErrUncertain},
		{"case-aliased error code", "0.177.4", `[]`, activeTurnPage, `"error":{"CODE":-32603,"code":-32600,"message":"rejected"}`, ErrUncertain},
		{"duplicate error message", "0.177.4", `[]`, activeTurnPage, `"error":{"code":-32600,"message":"internal failure","message":"rejected"}`, ErrUncertain},
		{"result with error", "0.177.4", `[]`, activeTurnPage, `"error":null,"result":{"turnId":"turn-a"}`, ErrUncertain},
		{"missing turn receipt", "0.177.4", `[]`, activeTurnPage, `"result":{}`, ErrUncertain},
		{"lost receipt", "0.177.4", `[]`, activeTurnPage, "disconnect", ErrUncertain},
		{"internal error after admission", "0.177.4", `[]`, activeTurnPage, `"error":{"code":-32603,"message":"internal error"}`, ErrUncertain},
		{"stale target", "0.177.4", `[]`, strings.ReplaceAll(activeTurnPage, "turn-a", "turn-b"), "", ErrUnavailable},
		{"waiting", "0.177.4", `["waitingOnUserInput"]`, "", "", ErrUnavailable},
		{"older server", "0.177.3", "", "", "", ErrUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, ctx := testClient(t, func(target Target) []exchange {
				var script []exchange
				if tt.flags != "" {
					script = append(script, steeringStatus(target, "active", tt.flags))
				}
				if tt.latest != "" {
					script = append(script, turnList(tt.latest))
				}
				if tt.receipt != "" {
					script = append(script, exchange{"turn/steer", map[string]any{
						"threadId": "thread", "expectedTurnId": "turn-a",
						"input": []any{map[string]any{"type": "text", "text": prompt}},
					}, tt.receipt})
				}
				return script
			})
			client.steeringSupported = supportsTurnSteering("codex_cli_rs/" + tt.version)
			checked := false
			err := client.Steer(ctx, prompt, func(turn string, status ThreadStatus) error {
				checked = true
				if !status.Active || !status.CanSteer || turn != "turn-a" {
					return ErrUnavailable
				}
				return nil
			})
			if !errors.Is(err, tt.want) || checked != (tt.latest != "") {
				t.Fatalf("Steer = %v, verified = %v. Want %v, verified = %v", err, checked, tt.want, tt.latest != "")
			}
		})
	}
}

func TestDeliver(t *testing.T) {
	const started = `"result":{"turn":{"id":"turn-b"}}`
	for _, tt := range []struct {
		name, version, state, flags, receipt string
		want                                 error
	}{
		{"idle", "0.180.0", "idle", "", started, nil},
		{"busy", "0.180.0", "active", `[]`, started, nil},
		{"waiting for an answer", "0.180.0", "active", `["waitingOnUserInput"]`, "", ErrUnavailable},
		{"waiting for approval", "0.180.0", "active", `["waitingOnApproval"]`, "", ErrUnavailable},
		{"refused", "0.180.0", "idle", "", rejection, ErrRejected},
		{"no receipt", "0.180.0", "idle", "", `"result":{}`, ErrUncertain},
		{"older server", "0.179.9", "", "", "", ErrUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, ctx := testClient(t, func(target Target) []exchange {
				var script []exchange
				if tt.state != "" {
					script = append(script, steeringStatus(target, tt.state, tt.flags))
				}
				if tt.receipt != "" {
					// No user input: the text is only ever a tool's output.
					script = append(script, exchange{"turn/start", map[string]any{
						"threadId": "thread", "input": []any{},
						"toolOutput": map[string]any{"name": "sample", "namespace": nil, "output": "a notice", "kind": "delegation"},
					}, tt.receipt})
				}
				return script
			})
			userAgent := "codex_cli_rs/" + tt.version
			client.steeringSupported, client.deliverySupported = supportsTurnSteering(userAgent), supportsDelivery(userAgent)
			if err := client.Deliver(ctx, "sample", "a notice"); !errors.Is(err, tt.want) {
				t.Fatalf("Deliver = %v, want %v", err, tt.want)
			}
		})
	}
}

func steeringStatus(target Target, state, flags string) exchange {
	read := threadRead(target, state)
	if flags != "" {
		read.response = strings.Replace(read.response, `"status":{"type":`, `"status":{"activeFlags":`+flags+`,"type":`, 1)
	}
	return read
}
