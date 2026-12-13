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
