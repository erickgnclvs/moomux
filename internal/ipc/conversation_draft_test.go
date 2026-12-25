package ipc

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/session"
)

// Literal JSON on both sides of the socket, so a renamed field fails here.
func TestConversationDraftWire(t *testing.T) {
	wt := claudeWorktree(t)
	home, root := t.TempDir(), os.Getenv("CLAUDE_CONFIG_DIR")
	t.Setenv("HOME", home)
	record := func(version string) {
		t.Helper()
		body := fmt.Sprintf(`{"pid":%d,"version":%q,"status":"busy","sessionId":"c1","cwd":%q,"updatedAt":1,"tmux":"moomux-a:@1.%%1"}`, os.Getpid(), version, wt)
		if err := os.WriteFile(filepath.Join(root, "sessions", "42.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := &fakeBackend{sessions: []session.Session{{ID: "moomux:a", Agent: "claude", WorktreePath: wt, TmuxSession: "moomux-a"}}}
	c, _ := start(t, b, &config.Config{}, nil)
	open := func(args string) *bufio.Reader {
		t.Helper()
		conn, err := c.dial()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(conn, `{"method":"Conversation","args":%s}`+"\n", args); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(conn)
		var ok map[string]any
		readLine(t, r, &ok)
		if ok["err"] != nil {
			t.Fatal(ok)
		}
		return r
	}
	settings := filepath.Join(root, "settings.json")
	live := filepath.Join(home, ".local", "share", "moomux", "live")
	untouched := func(why string) {
		t.Helper()
		for _, p := range []string{settings, live} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("%s must not create %s", why, filepath.Base(p))
			}
		}
	}

	record("2.1.358")
	old := open(`{"id":"moomux:a"}`)
	var frame map[string]json.RawMessage
	readLine(t, old, &frame)
	untouched("an app that did not ask for drafts")
	record("2.1.151")
	readLine(t, open(`{"id":"moomux:a","draft":true}`), &frame)
	untouched("a Claude without the hook event")

	record("2.1.358")
	r := open(`{"id":"moomux:a","draft":true}`)
	readLine(t, r, &frame)
	if data, err := os.ReadFile(settings); err != nil || !strings.Contains(string(data), "MessageDisplay") {
		t.Fatalf("hook not installed: %s, %v", data, err)
	}
	files, _ := filepath.Glob(filepath.Join(live, "c1.*"))
	if len(files) != 1 {
		t.Fatalf("spool files %v", files)
	}
	add := func(path, line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	add(files[0], `{"session_id":"c1","message_id":"m1","index":0,"final":false,"delta":"a < b\n"}`)
	line, err := r.ReadString('\n')
	if want := `{"reset":false,"more":false,"items":[],"draft":{"id":"m1","text":"a < b\n"}}` + "\n"; err != nil || line != want {
		t.Fatalf("draft frame %s %v\nwant %s", line, err, want)
	}
	add(filepath.Join(root, "projects", prompt.EncodeCwd(wt), "c1.jsonl"),
		`{"type":"assistant","uuid":"u2","timestamp":"t","message":{"content":[{"type":"text","text":"a < b\nend"}]}}`)
	line, err = r.ReadString('\n')
	if want := `{"reset":false,"more":false,"items":[{"id":"u2:0","ts":"t","role":"assistant","kind":"text","text":"a < b\nend"}],"draft":null}` + "\n"; err != nil || line != want {
		t.Fatalf("finished frame %s %v\nwant %s", line, err, want)
	}
	// The app that did not ask saw the message and nothing else.
	line, err = old.ReadString('\n')
	if err != nil || strings.Contains(line, "draft") || !strings.Contains(line, `"u2:0"`) {
		t.Fatalf("plain stream got %s %v", line, err)
	}
}
