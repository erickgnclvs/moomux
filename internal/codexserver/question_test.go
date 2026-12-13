package codexserver

import (
	"bytes"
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
	inputFlags     = `["waitingOnUserInput"]`
	resumeRequest  = `{"method":"thread/resume","id":1,"params":{"threadId":"thread","excludeTurns":true}}`
	questionParams = `{"threadId":"thread","turnId":"turn-a","itemId":"item","questions":[{"id":"palette","header":" Palette ","question":"Which\n color?","isOther":true,"isSecret":false,"options":[{"label":"Amber","description":" Warm "},{"label":" Slate  blue ","description":"Cool"}]}],"isBlocking":true,"autoResolutionMs":null}`
	waitCleared    = `{"method":"thread/status/changed","params":{"threadId":"thread","status":{"type":"active","activeFlags":[]}}}`
)

func questionFrame(id, params string) string {
	return fmt.Sprintf(`{"method":"item/tool/requestUserInput","id":%s,"params":%s}`, id, params)
}

func resolutionFrame(id string) string {
	return fmt.Sprintf(`{"method":"serverRequest/resolved","params":{"threadId":"thread","requestId":%s}}`, id)
}

func questionThread(target Target, flags string) string {
	return fmt.Sprintf(`{"id":"thread","path":%q,"cwd":%q,"originator":"codex-tui","ephemeral":false,"status":{"type":"active","activeFlags":%s}}`,
		target.Rollout, target.CWD, flags)
}

func questionResume(target Target, mode, flags string) string {
	return fmt.Sprintf(`{"id":1,"result":{"thread":%s,"collaborationMode":{"mode":%q}}}`, questionThread(target, flags), mode)
}

type questionSocket struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
}

func (s questionSocket) send(frames ...string) {
	s.t.Helper()
	for _, frame := range frames {
		if err := s.conn.Write(s.ctx, websocket.MessageText, []byte(frame)); err != nil {
			s.t.Error(err)
			return
		}
	}
}

func (s questionSocket) receive(want string) bool {
	s.t.Helper()
	var actual json.RawMessage
	if err := wsjson.Read(s.ctx, s.conn, &actual); err != nil {
		s.t.Error(err)
		return false
	}
	decode := func(raw []byte) any {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var out any
		if err := d.Decode(&out); err != nil {
			s.t.Error(err)
		}
		return out
	}
	if !reflect.DeepEqual(decode(actual), decode([]byte(want))) {
		s.t.Errorf("got %s, want %s", actual, want)
		return false
	}
	return true
}

func (s questionSocket) verify(target Target, first int, frames ...string) {
	s.t.Helper()
	if !s.receive(fmt.Sprintf(`{"method":"thread/read","id":%d,"params":{"threadId":"thread","includeTurns":false}}`, first)) {
		return
	}
	s.send(frames...)
	s.send(fmt.Sprintf(`{"id":%d,"result":{"thread":%s}}`, first, questionThread(target, inputFlags)))
	if s.receive(fmt.Sprintf(`{"method":"thread/turns/list","id":%d,"params":{"threadId":"thread","limit":1,"sortDirection":"desc","itemsView":"notLoaded"}}`, first+1)) {
		s.send(fmt.Sprintf(`{"id":%d,%s}`, first+1, activeTurnPage))
	}
}

func questionClient(t *testing.T, script func(questionSocket, Target)) (*Client, context.Context) {
	t.Helper()
	target := Target{Thread: "thread", CWD: t.TempDir()}
	target.Rollout = filepath.Join(target.CWD, "rollout.jsonl")
	if err := os.WriteFile(target.Rollout, nil, 0600); err != nil {
		t.Fatal(err)
	}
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
		script(questionSocket{t, ctx, conn}, target)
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
	client := &Client{conn: conn, target: target, targetedInterrupt: true, questionsSupported: true}
	t.Cleanup(func() {
		client.Close()
		<-done
	})
	return client, ctx
}

func samePane() bool { return true }

func TestQuestionAnswer(t *testing.T) {
	for _, test := range []struct {
		name, id    string
		replayFirst bool
	}{
		{"numeric zero before resume result", "0", true},
		{"string zero after resume result", `"0"`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, ctx := questionClient(t, func(s questionSocket, target Target) {
				if !s.receive(resumeRequest) {
					return
				}
				resumed := questionResume(target, "plan", inputFlags)
				replayed := questionFrame(test.id, questionParams)
				if test.replayFirst {
					s.send(replayed, resumed)
				} else {
					s.send(resumed, replayed)
				}
				s.verify(target, 2)
				s.verify(target, 4)
				if s.receive(fmt.Sprintf(`{"id":%s,"result":{"answers":{"palette":{"answers":[" Slate  blue "]}}}}`, test.id)) {
					resolved := resolutionFrame(test.id)
					// The managed daemon timestamps notifications outside params.
					if test.id == "0" {
						resolved = strings.TrimSuffix(resolved, "}") + `,"emittedAtMs":1000}`
					}
					s.send(waitCleared, resolved)
				}
			})
			q, err := client.Question(ctx, "turn-a")
			if err != nil {
				t.Fatal(err)
			}
			want := []QuestionOption{{Label: "Amber", Description: "Warm"}, {Label: "Slate blue", Description: "Cool"}}
			if q.Header != "Palette" || q.Text != "Which color?" || !reflect.DeepEqual(q.Options, want) || q.Fingerprint() == "" {
				t.Fatalf("unexpected preview %+v", q)
			}
			foreignClient := Client{}
			for _, err := range []error{
				client.Answer(ctx, q, -1, samePane),
				client.Answer(ctx, q, len(q.Options), samePane),
				foreignClient.Answer(ctx, q, 0, samePane),
			} {
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("invalid Answer: %v", err)
				}
			}
			q.Options[0].Label = "Modified label"
			if err := client.Answer(ctx, q, 0, samePane); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("modified Answer: %v", err)
			}
			q.Options[0] = want[0]
			if err := client.Answer(ctx, q, 1, samePane); err != nil {
				t.Fatalf("Answer: %v", err)
			}
			if err := client.Answer(ctx, q, 1, samePane); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("duplicate Answer: %v", err)
			}
		})
	}
}

func TestQuestionFingerprint(t *testing.T) {
	digest := func(id, params string) string {
		t.Helper()
		client, ctx := questionClient(t, func(s questionSocket, target Target) {
			if s.receive(resumeRequest) {
				s.send(questionFrame(id, params), questionResume(target, "plan", inputFlags))
				s.verify(target, 2)
			}
		})
		q, err := client.Question(ctx, "turn-a")
		if err != nil {
			t.Fatal(err)
		}
		return q.Fingerprint()
	}
	var ordered any
	if err := json.Unmarshal([]byte(questionParams), &ordered); err != nil {
		t.Fatal(err)
	}
	reordered, err := json.Marshal(ordered)
	if err != nil {
		t.Fatal(err)
	}
	original := digest("0", questionParams)
	if original == "" || original != digest("0", string(reordered)) {
		t.Fatal("fingerprint changed after rejoin with reordered fields")
	}
	for _, test := range []struct{ id, old, new string }{
		{`"0"`, "", ""},
		{"1", "", ""},
		{"0", `"itemId":"item"`, `"itemId":"other"`},
		{"0", `"id":"palette"`, `"id":"other"`},
		{"0", `"isOther":true`, `"isOther":false`},
		{"0", `" Palette "`, `"Palette"`},
		{"0", `" Slate  blue "`, `"Slate blue"`},
		{"0", `"Cool"`, `"Chilly"`},
		{"0", `,"autoResolutionMs":null`, ""},
	} {
		params := strings.Replace(questionParams, test.old, test.new, 1)
		if got := digest(test.id, params); got == original {
			t.Errorf("request change %q, %q -> %q kept the fingerprint", test.id, test.old, test.new)
		}
	}
}

func TestQuestionDeclinesUnsupportedRequests(t *testing.T) {
	for _, test := range []struct{ name, old, new string }{
		{"secret", `"isSecret":false`, `"isSecret":true`},
		{"missing secret flag", `"isSecret":false,`, ""},
		{"null other flag", `"isOther":true`, `"isOther":null`},
		{"not blocking", `"isBlocking":true`, `"isBlocking":false`},
		{"missing blocking flag", `,"isBlocking":true`, ""},
		{"timeout", `"autoResolutionMs":null`, `"autoResolutionMs":0`},
		{"wrong thread", `"threadId":"thread"`, `"threadId":"other"`},
		{"wrong turn", `"turn-a"`, `"turn-b"`},
		{"wrong item ID", `"itemId":"item"`, `"itemId":null`},
		{"duplicate field", `"id":"palette"`, `"id":"different","id":"palette"`},
		{"duplicate normalized label", `"label":" Slate  blue "`, `"label":" Amber "`},
		{"unknown field", `"isBlocking":true`, `"isBlocking":true,"answerMode":"new"`},
		{"malformed option", `"description":"Cool"`, `"description":null`},
		{"control characters", `"description":"Cool"`, `"description":"\u001b[31m"`},
		{"oversized option", `"description":"Cool"`, fmt.Sprintf(`"description":%q`, strings.Repeat("x", 8192))},
		{"multiple questions", `"questions":[{`, `"questions":[{"id":"other","header":"Other","question":"Another?"},{`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, ctx := questionClient(t, func(s questionSocket, target Target) {
				if s.receive(resumeRequest) {
					s.send(questionFrame("0", strings.Replace(questionParams, test.old, test.new, 1)), questionResume(target, "plan", inputFlags))
				}
			})
			if _, err := client.Question(ctx, "turn-a"); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Question: %v", err)
			}
		})
	}
}

func TestQuestionRequiresVerifiedPlanWithoutApproval(t *testing.T) {
	for _, test := range []struct{ name, old, new string }{
		{"default mode", `"mode":"plan"`, `"mode":"default"`},
		{"mixed wait", inputFlags, `["waitingOnUserInput","waitingOnApproval"]`},
		{"unknown wait", inputFlags, `["waitingOnUserInput","newFlag"]`},
		{"wrong path", `"path":`, `"oldPath":`},
		{"wrong CWD", `"cwd":`, `"oldCwd":`},
		{"wrong originator", `"codex-tui"`, `"other"`},
		{"wrong thread ID", `"id":"thread"`, `"id":"other"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, ctx := questionClient(t, func(s questionSocket, target Target) {
				if s.receive(resumeRequest) {
					s.send(questionFrame("0", questionParams), strings.Replace(questionResume(target, "plan", inputFlags), test.old, test.new, 1))
				}
			})
			if _, err := client.Question(ctx, "turn-a"); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Question: %v", err)
			}
		})
	}
}

func TestAnswerRefusesChangesBeforeSubmit(t *testing.T) {
	for _, test := range []struct{ name, frame string }{
		{"resolution queued across calls", resolutionFrame("0")},
		{"duplicate replay", questionFrame("0", questionParams)},
		{"competing question", questionFrame("1", questionParams)},
		{"competing approval", `{"method":"item/commandExecution/requestApproval","id":1,"params":{"threadId":"thread"}}`},
		{"turn advanced", `{"method":"turn/started","params":{"threadId":"thread","turn":{"id":"turn-b","status":"inProgress"}}}`},
		{"turn ended", `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn-a","status":"completed"}}}`},
		{"wait cleared", waitCleared},
		{"thread settings changed", `{"method":"thread/settings/updated","params":{"threadId":"thread","threadSettings":{}}}`},
		{"malformed competing request", strings.Replace(questionFrame("1", questionParams), `"threadId":"thread"`, `"threadId":"thread","threadId":"other"`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, ctx := questionClient(t, func(s questionSocket, target Target) {
				if !s.receive(resumeRequest) {
					return
				}
				s.send(questionFrame("0", questionParams), questionResume(target, "plan", inputFlags))
				s.verify(target, 2)
				if s.receive(`{"method":"thread/read","id":4,"params":{"threadId":"thread","includeTurns":false}}`) {
					s.send(test.frame, fmt.Sprintf(`{"id":4,"result":{"thread":%s}}`, questionThread(target, inputFlags)))
					// If the client misses the event, keep the passive turn
					// read live so the fixture can detect a stale reply.
					var next struct {
						ID     int
						Method string
					}
					if wsjson.Read(s.ctx, s.conn, &next) == nil {
						if next.ID != 5 || next.Method != "thread/turns/list" {
							t.Errorf("unexpected request after stale event: %+v", next)
							return
						}
						s.send(fmt.Sprintf(`{"id":5,%s}`, activeTurnPage))
					}
				}
			})
			q, err := client.Question(ctx, "turn-a")
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Answer(ctx, q, 0, samePane); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Answer: %v", err)
			}
		})
	}
}

func TestQuestionDeclinesTurnChangeAfterResume(t *testing.T) {
	client, ctx := questionClient(t, func(s questionSocket, target Target) {
		if !s.receive(resumeRequest) {
			return
		}
		s.send(questionFrame("0", questionParams), questionResume(target, "plan", inputFlags))
		if !s.receive(`{"method":"thread/read","id":2,"params":{"threadId":"thread","includeTurns":false}}`) {
			return
		}
		s.send(fmt.Sprintf(`{"id":2,"result":{"thread":%s}}`, questionThread(target, inputFlags)))
		if s.receive(`{"method":"thread/turns/list","id":3,"params":{"threadId":"thread","limit":1,"sortDirection":"desc","itemsView":"notLoaded"}}`) {
			s.send(fmt.Sprintf(`{"id":3,%s}`, strings.Replace(activeTurnPage, "turn-a", "turn-b", 1)))
		}
	})
	if _, err := client.Question(ctx, "turn-a"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Question: %v", err)
	}
}

func TestAnswerOnlyMatchedResolutionConfirmsClosure(t *testing.T) {
	for _, frame := range []string{
		resolutionFrame(`"0"`), resolutionFrame("1"),
		strings.Replace(resolutionFrame("0"), `"thread"`, `"other"`, 1),
		`{"id":0,"result":{}}`,
		`{"id":1,"method":"serverRequest/resolved","params":{"threadId":"thread","requestId":0}}`,
		`{"method":"serverRequest/resolved","params":{"threadId":"thread","requestId":0},"error":{}}`,
	} {
		t.Run(frame, func(t *testing.T) {
			client, ctx := questionClient(t, func(s questionSocket, target Target) {
				if !s.receive(resumeRequest) {
					return
				}
				s.send(questionFrame("0", questionParams), questionResume(target, "plan", inputFlags))
				s.verify(target, 2)
				s.verify(target, 4)
				if s.receive(`{"id":0,"result":{"answers":{"palette":{"answers":["Amber"]}}}}`) {
					s.send(frame)
					s.conn.CloseNow()
				}
			})
			q, err := client.Question(ctx, "turn-a")
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Answer(ctx, q, 0, samePane); !errors.Is(err, ErrUncertain) {
				t.Fatalf("Answer: %v", err)
			}
		})
	}
}

func TestQuestionSupport(t *testing.T) {
	for _, test := range []struct {
		agent string
		want  bool
	}{
		{"codex_cli_rs/0.177.3 (Linux)", false},
		{"codex_cli_rs/0.177.4 (Linux)", true},
		{"codex_cli_rs/0.178.0 (Linux)", true},
		{"codex_cli_rs/1.0.0 (Linux)", true},
		{"codex_cli_rs/1.0.0-alpha.1 (Linux)", false},
		{"codex_cli_rs (Linux)", false},
	} {
		if got := supportsQuestions(test.agent); got != test.want {
			t.Errorf("supportsQuestions(%q) = %v, want %v", test.agent, got, test.want)
		}
	}
	client, ctx := questionClient(t, func(questionSocket, Target) {})
	client.questionsSupported = false
	if client.SupportsQuestions() {
		t.Fatal("disabled capability advertised")
	}
	if _, err := client.Question(ctx, "turn-a"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Question: %v", err)
	}
}
