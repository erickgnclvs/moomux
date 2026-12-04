package ipc

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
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

func TestConversationNotClaude(t *testing.T) {
	claudeWorktree(t)
	conversationRefused(t, []session.Session{{ID: "moomux:a", Agent: "codex", WorktreePath: "/work/moomux-a"}},
		"chat works with claude sessions only, for now")
}

// A parked session, or one whose Claude quit before writing anything, has
// no transcript to show: the client gets a plain reason, not a hang.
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
