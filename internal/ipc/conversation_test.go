package ipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/session"
)

// claudeWorktree sets up a scratch CLAUDE_CONFIG_DIR holding a live Claude
// process record for a worktree and its one-line transcript, and returns the
// worktree path.
func claudeWorktree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	wt := "/work/moomux-a"
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "sessions", "42.json"), `{"pid":42,"sessionId":"c1","cwd":"`+wt+`","updatedAt":1,"tmux":"moomux-a:@1.%1"}`)
	write(filepath.Join(root, "projects", prompt.EncodeCwd(wt), "c1.jsonl"),
		`{"type":"assistant","uuid":"u1","timestamp":"t","message":{"content":[{"type":"text","text":"hi"}]}}`+"\n")
	return wt
}

// openConversation sends a Conversation request on a fresh connection and
// returns a reader over the server's answer.
func openConversation(t *testing.T, c *Client, id string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := c.dial()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(request{Method: "Conversation", Args: Args{ID: id}}); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

func readLine(t *testing.T, r *bufio.Reader, v any) {
	t.Helper()
	line, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read: %v (got %q)", err, line)
	}
	if err := json.Unmarshal(line, v); err != nil {
		t.Fatalf("decode %q: %v", line, err)
	}
}

func TestConversationStreams(t *testing.T) {
	wt := claudeWorktree(t)
	c, _ := start(t, &fakeBackend{sessions: []session.Session{{ID: "moomux:a", Agent: "claude", WorktreePath: wt, TmuxSession: "moomux-a"}}}, &config.Config{}, nil)
	_, r := openConversation(t, c, "moomux:a")
	var ok response
	readLine(t, r, &ok)
	if !ok.Result.OK || ok.Err != "" {
		t.Fatalf("first line = %+v, want ok", ok)
	}
	var f chat.Frame
	readLine(t, r, &f)
	if !f.Reset || f.More || len(f.Items) != 1 || f.Items[0].Text != "hi" || f.Items[0].ID != "u1:0" {
		t.Fatalf("frame = %+v, want a reset with the one item", f)
	}
}

func TestConversationHistory(t *testing.T) {
	wt := claudeWorktree(t)
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", prompt.EncodeCwd(wt))
	var log strings.Builder
	log.WriteString(`{"type":"user","uuid":"ask","message":{"content":"Fix the retry count."}}` + "\n")
	// The first page splits an entry with two visible blocks and one skipped block.
	log.WriteString(`{"type":"assistant","uuid":"a","message":{"content":[{"type":"text","text":"one"},{"type":"thinking"},{"type":"text","text":"two"}]}}` + "\n")
	for i := range 599 {
		fmt.Fprintf(&log, "{\"type\":\"assistant\",\"uuid\":\"m%d\",\"message\":{\"content\":\"message %d\"}}\n", i, i)
	}
	path := filepath.Join(dir, "c1.jsonl")
	if err := os.WriteFile(path, []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := start(t, &fakeBackend{sessions: []session.Session{{ID: "s", WorktreePath: wt, TmuxSession: "moomux-a"}}}, &config.Config{}, nil)
	_, r := openConversation(t, c, "s")
	var ack response
	readLine(t, r, &ack)
	type page struct {
		Before string
		More   bool
		Items  []chat.Item
		Recap  struct{ Request, Latest string }
	}
	var first page
	readLine(t, r, &first)
	if first.Before == "" || !first.More || len(first.Items) != 300 || first.Items[0].ID != "m299:0" {
		t.Fatalf("opening page has %d items, more=%v before=%q", len(first.Items), first.More, first.Before)
	}
	if first.Recap.Request != "Fix the retry count." || first.Recap.Latest != "message 598" {
		t.Fatalf("recap = %+v", first.Recap)
	}
	load := func(id, before string) (page, string) {
		t.Helper()
		conn, err := c.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := json.NewEncoder(conn).Encode(map[string]any{"method": "ConversationHistory", "args": map[string]string{"id": id, "before": before}}); err != nil {
			t.Fatal(err)
		}
		var reply responseOf[page]
		readLine(t, bufio.NewReader(conn), &reply)
		return reply.Result, reply.Err
	}
	// A live append must not shift either boundary.
	log.WriteString(`{"type":"assistant","uuid":"new","message":{"content":"New reply"}}` + "\n")
	if err := os.WriteFile(path, []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	mid, msg := load("s", first.Before)
	if msg != "" || !mid.More || mid.Before == "" || len(mid.Items) != 300 || mid.Items[0].ID != "a:2" || mid.Items[299].ID != "m298:0" {
		t.Fatalf("middle page: %d items, more=%v, err=%q", len(mid.Items), mid.More, msg)
	}
	old, msg := load("s", mid.Before)
	if msg != "" || old.More || old.Before != "" || len(old.Items) != 2 || old.Items[0].ID != "ask:0" || old.Items[1].ID != "a:0" {
		t.Fatalf("oldest page: %+v err=%q", old, msg)
	}
	var appended page
	readLine(t, r, &appended)
	if len(appended.Items) != 1 || appended.Items[0].ID != "new:0" || appended.Recap.Latest != "New reply" || appended.Before != "" {
		t.Fatalf("live append: %+v", appended)
	}
	for _, arg := range [][2]string{{"missing", first.Before}, {"s", ""}, {"s", "invalid"}} {
		if page, msg := load(arg[0], arg[1]); msg == "" || len(page.Items) > 0 {
			t.Errorf("accepted invalid history request %v", arg)
		}
	}
	// A fork may share all its initial item IDs with the old transcript.
	if err := os.WriteFile(filepath.Join(dir, "c2.jsonl"), []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions", "42.json")
	if err := os.WriteFile(record, []byte(`{"pid":42,"sessionId":"c2","cwd":"`+wt+`","updatedAt":2,"tmux":"moomux-a:@1.%1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if page, msg := load("s", first.Before); msg == "" || len(page.Items) > 0 {
		t.Fatal("cursor crossed into the new conversation")
	}
}

// conversationRefused asserts the request is answered with one error line
// and the connection then closes.
func conversationRefused(t *testing.T, sessions []session.Session, want string) {
	t.Helper()
	c, _ := start(t, &fakeBackend{sessions: sessions}, &config.Config{}, nil)
	_, r := openConversation(t, c, "moomux:a")
	var res response
	readLine(t, r, &res)
	if res.Err != want || res.Result.OK {
		t.Fatalf("answer = %+v, want err %q", res, want)
	}
	if _, err := r.ReadByte(); err != io.EOF {
		t.Fatalf("after the error: %v, want the connection closed", err)
	}
}

func TestConversationUnknownSession(t *testing.T) {
	conversationRefused(t, nil, "unknown session")
}

// Alan's report: a session started with OpenCode, then claude run in its
// pane. The chat follows the Claude that is there now, not the agent the
// session was started with.
func TestConversationClaudeStartedInAnotherAgentsSession(t *testing.T) {
	wt := claudeWorktree(t) // Claude recorded "moomux-a:@1.%1"
	b := &fakeBackend{
		sessions: []session.Session{{ID: "moomux:a", Agent: "opencode", WorktreePath: wt, TmuxSession: "moomux-a"}},
		running:  func(string) string { return "claude" },
	}
	c, _ := start(t, b, &config.Config{}, nil)
	_, r := openConversation(t, c, "moomux:a")
	var ok response
	readLine(t, r, &ok)
	if !ok.Result.OK || ok.Err != "" {
		t.Fatalf("first line = %+v, want ok", ok)
	}
	var f chat.Frame
	readLine(t, r, &f)
	if !f.Reset || len(f.Items) != 1 || f.Items[0].Text != "hi" {
		t.Fatalf("frame = %+v, want the Claude conversation", f)
	}
}

// The reverse: Claude quit and another agent runs in its pane. Even a
// record it left behind (a crash leaves one) must not be shown as this
// session's chat.
func TestConversationAnotherAgentReplacedClaude(t *testing.T) {
	wt := claudeWorktree(t)
	for _, agent := range []string{"opencode", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c, _ := start(t, &fakeBackend{
				sessions: []session.Session{{ID: "moomux:a", Agent: "claude", WorktreePath: wt, TmuxSession: "moomux-a"}},
				running:  func(string) string { return agent },
			}, &config.Config{}, nil)
			_, r := openConversation(t, c, "moomux:a")
			var res response
			readLine(t, r, &res)
			if want := agent + " is running in this session; chat works with claude sessions only, for now"; res.Err != want {
				t.Fatalf("answer = %+v, want err %q", res, want)
			}
		})
	}
}

// A renamed session's Claude still records the old tmux name; its pane,
// which tmux keeps across the rename, is what ties it to the session.
func TestConversationRenamedSession(t *testing.T) {
	wt := claudeWorktree(t) // Claude recorded "moomux-a:@1.%1"
	b := &fakeBackend{
		sessions: []session.Session{{ID: "moomux:a", Agent: "claude", WorktreePath: wt, TmuxSession: "moomux-b"}},
		panes: func(name string) ([]string, error) {
			if name != "moomux-b" {
				return nil, errors.New("can't find session")
			}
			return []string{"%1"}, nil
		},
	}
	c, _ := start(t, b, &config.Config{}, nil)
	_, r := openConversation(t, c, "moomux:a")
	var ok response
	readLine(t, r, &ok)
	if !ok.Result.OK || ok.Err != "" {
		t.Fatalf("first line = %+v, want ok", ok)
	}
	var f chat.Frame
	readLine(t, r, &f)
	if !f.Reset || len(f.Items) != 1 || f.Items[0].Text != "hi" {
		t.Fatalf("frame = %+v, want a reset with the one item", f)
	}
}

// A fresh Claude has a record but writes its transcript only with the first
// prompt: the chat opens empty, with no error, and fills in after.
func TestConversationBeforeFirstPrompt(t *testing.T) {
	wt := claudeWorktree(t)
	transcript := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", prompt.EncodeCwd(wt), "c1.jsonl")
	body, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	c, _ := start(t, &fakeBackend{sessions: []session.Session{{ID: "moomux:a", Agent: "claude", WorktreePath: wt, TmuxSession: "moomux-a"}}}, &config.Config{}, nil)
	_, r := openConversation(t, c, "moomux:a")
	var ok response
	readLine(t, r, &ok)
	if !ok.Result.OK || ok.Err != "" {
		t.Fatalf("first line = %+v, want ok", ok)
	}
	var f chat.Frame
	readLine(t, r, &f)
	if !f.Reset || f.Items == nil || len(f.Items) != 0 {
		t.Fatalf("frame = %+v, want an empty reset", f)
	}
	if err := os.WriteFile(transcript, body, 0o600); err != nil {
		t.Fatal(err)
	}
	readLine(t, r, &f)
	if f.Reset || len(f.Items) != 1 || f.Items[0].Text != "hi" {
		t.Fatalf("frame = %+v, want the first message appended", f)
	}
}

// A parked session, or one whose Claude quit, has no record and no
// transcript to show: the client gets a plain reason, not a hang.
func TestConversationNoTranscript(t *testing.T) {
	claudeWorktree(t)
	conversationRefused(t, []session.Session{{ID: "moomux:a", Agent: "claude", WorktreePath: "/work/elsewhere"}},
		"no claude conversation found for this session")
}

func TestConversationEndsOnHangup(t *testing.T) {
	wt := claudeWorktree(t)
	srv, cli := net.Pipe()
	s := &Server{Backend: &fakeBackend{sessions: []session.Session{{ID: "moomux:a", WorktreePath: wt, TmuxSession: "moomux-a"}}}}
	done := make(chan struct{})
	go func() { s.handle(srv); close(done) }()
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(cli).Encode(request{Method: "Conversation", Args: Args{ID: "moomux:a"}}); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(cli)
	var ok response
	readLine(t, r, &ok)
	var f chat.Frame
	readLine(t, r, &f)
	cli.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler still streaming after the client hung up")
	}
}
