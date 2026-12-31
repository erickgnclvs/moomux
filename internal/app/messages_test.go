package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/erickgnclvs/moomux/internal/codexserver"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/mail"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

func putSession(t *testing.T, a *App, name, agent, dir string) session.Session {
	t.Helper()
	s := session.Session{ID: "demo:" + name, Project: "demo", Name: name, Agent: agent,
		TmuxSession: "moomux-" + name, WorktreePath: dir, CreatedAt: time.Now()}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// ownLine hides what runs the tests, which may be an agent's shared server.
func ownLine(t *testing.T) {
	was := callerLine
	callerLine = func() []int { return []int{os.Getpid(), os.Getppid()} }
	t.Cleanup(func() { callerLine = was })
}

// inPane makes pane %1, whose shell is pid, belong to session.
func inPane(t *testing.T, tm *fakeTmuxRunner, session string, pid int) {
	t.Helper()
	t.Setenv("TMUX", "/tmp/sample,1,0")
	t.Setenv("TMUX_PANE", "%1")
	tm.out["display-message -p -t %1 #{pane_id} #{session_name}"] = "%1 " + session + "\n"
	tm.out["display-message -p -t %1 #{pane_pid}"] = strconv.Itoa(pid) + "\n"
	ownLine(t)
}

func codexThreadFile(t *testing.T, id, cwd string) (rollout string) {
	t.Helper()
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = t.TempDir()
		t.Setenv("CODEX_HOME", home)
	}
	dir := filepath.Join(home, "sessions", "2026", "01", "02")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"` + cwd + `"}}` + "\n"
	rollout = filepath.Join(dir, "rollout-2026-01-02T03-04-05-"+id+".jsonl")
	if err := os.WriteFile(rollout, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return rollout
}

// codexServer is a shared Codex server with two or more idle or busy threads.
// It returns what each thread has been handed.
func codexServer(t *testing.T, threads map[string]codexserver.Target) func(thread string) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("CODEX_HOME"), "app-server-control")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	got := map[string]string{}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var req struct {
				ID     int
				Method string
				Params struct {
					ThreadID   string
					ToolOutput struct{ Output string }
				}
			}
			if wsjson.Read(r.Context(), conn, &req) != nil {
				return
			}
			var result any
			switch target := threads[req.Params.ThreadID]; req.Method {
			case "initialize":
				result = map[string]string{"userAgent": "codex_cli_rs/0.180.0"}
			case "thread/read":
				result = map[string]any{"thread": map[string]any{"id": target.Thread, "path": target.Rollout, "cwd": target.CWD,
					"originator": "codex-tui", "status": map[string]any{"type": "active", "activeFlags": []string{}}}}
			case "turn/start":
				mu.Lock()
				got[req.Params.ThreadID] += req.Params.ToolOutput.Output
				mu.Unlock()
				result = map[string]any{"turn": map[string]string{"id": "turn"}}
			default:
				continue
			}
			if wsjson.Write(r.Context(), conn, map[string]any{"id": req.ID, "result": result}) != nil {
				return
			}
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	return func(thread string) string { mu.Lock(); defer mu.Unlock(); return got[thread] }
}

// Both threads run on one server that itself runs in alice's pane, so every
// command of either descends from that pane and inherits its environment.
// This process stands in for the server: it owns the control socket.
func TestTwoCodexThreadsOnOneServer(t *testing.T) {
	const threadA, threadB = "11111111-2222-4333-8444-555555555555", "11111111-2222-4333-8444-666666666666"
	home, err := os.MkdirTemp("/tmp", "mx") // a socket path must stay short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("CODEX_HOME", home)
	t.Setenv("OPENCODE_SESSION_ID", "")
	defer func(was time.Duration) { paneRetry = was }(paneRetry)
	paneRetry = time.Millisecond
	for _, sharedFolder := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared folder %t", sharedFolder), func(t *testing.T) {
			a, _, tm := newTestApp(t, gitProject("/repo"))
			dirA, dirB := t.TempDir(), t.TempDir()
			if sharedFolder {
				dirB = dirA
			}
			alice, bob := putSession(t, a, "alice", "codex", dirA), putSession(t, a, "bob", "codex", dirB)
			inPane(t, tm, alice.TmuxSession, os.Getppid())
			if name, err := a.Tmux.CallerSession(); err != nil || name != alice.TmuxSession {
				t.Fatalf("the test needs a pane that everything descends from: %q, %v", name, err)
			}
			threads := map[string]codexserver.Target{
				threadA: {PID: os.Getpid(), Thread: threadA, CWD: dirA, Rollout: codexThreadFile(t, threadA, dirA)},
				threadB: {PID: os.Getpid(), Thread: threadB, CWD: dirB, Rollout: codexThreadFile(t, threadB, dirB)},
			}
			got := codexServer(t, threads)
			open := map[string]string{alice.ID: threadA, bob.ID: threadB}
			unreadable := map[string]bool{}
			shown := func(s session.Session, id string) (codexserver.Target, bool) {
				if unreadable[s.ID] {
					return codexserver.Target{}, false
				}
				return threads[open[s.ID]], true
			}
			call := func(id, key string) (string, error) {
				t.Setenv("CODEX_THREAD_ID", id)
				s, err := a.mailCaller(key, shown)
				return s.ID, err
			}
			refused := func(what, id, key string) {
				t.Helper()
				if got, err := call(id, key); got != "" || err == nil {
					t.Errorf("%s: taken for %q, %v", what, got, err)
				}
			}
			key := func(s session.Session, id string) string {
				k, err := a.Mail().Key(MailParty(s), id)
				if err != nil {
					t.Fatal(err)
				}
				return k
			}
			keyA, keyB := key(alice, threadA), key(bob, threadB)

			refused("a command that names no thread", "", "")
			if s, ok := a.MailHookSession("codex", os.Getpid()); ok {
				t.Errorf("a hook on the server was taken for %s", s.ID)
			}
			// B's own command is not alice's, though it runs under her pane.
			refused("B without a key", threadB, "")
			if !strings.Contains(got(threadB), keyB) || strings.Contains(got(threadB), keyA) || got(threadA) != "" {
				t.Fatalf("the key went astray: A got %q, B got %q", got(threadA), got(threadB))
			}
			// B names A's thread. A is sent the key; B is told nothing of it.
			before := got(threadB)
			id, err := call(threadA, "")
			if id != "" || err == nil || strings.Contains(err.Error(), keyA) {
				t.Fatalf("a known thread ID was enough, or the caller saw the key: %q, %v", id, err)
			}
			if !strings.Contains(got(threadA), keyA) || got(threadB) != before {
				t.Fatalf("the key went astray: A got %q, B got %q", got(threadA), got(threadB))
			}
			for thread, k := range map[string]string{threadA: keyA, threadB: keyB} {
				if id, err := call(thread, k); err != nil || open[id] != thread {
					t.Errorf("%s with its own key: %q, %v", thread, id, err)
				}
			}
			refused("B naming A, with B's key", threadA, keyB)
			refused("A's key under B's ID, as in a fork", threadB, keyA)
			refused("a made-up key", threadA, strings.Repeat("0", 24))

			// Any other pane that can't be read might show A too.
			unreadable[bob.ID] = true
			before = got(threadA)
			refused("A's key while another pane can't be read", threadA, keyA)
			refused("A without a key while another pane can't be read", threadA, "")
			if _, err := call(threadA, keyA); err == nil || !strings.Contains(err.Error(), bob.ID) {
				t.Errorf("the refusal doesn't say which session is in the way: %v", err)
			}
			if got(threadA) != before {
				t.Error("sent a key while the thread's session was in doubt")
			}
			unreadable[bob.ID], unreadable[alice.ID] = false, true
			refused("A's key while its own pane can't be read", threadA, keyA)
			unreadable[alice.ID] = false
			if id, err := call(threadA, keyA); id != alice.ID {
				t.Errorf("A once every pane can be read: %q, %v", id, err)
			}

			// Alice's pane moves on to another thread: A's key is worth nothing.
			open[alice.ID] = threadB
			open[bob.ID] = ""
			before = got(threadA)
			refused("replay after A was closed", threadA, keyA)
			refused("A without a key after it was closed", threadA, "")
			if got(threadA) != before {
				t.Error("sent a key to a thread that isn't open")
			}
			{ // A thread can be resumed in any session, whatever its folder.
				refused("alice's old key under her new thread's ID", threadB, keyA)
				if id, err := call(threadB, key(alice, threadB)); id != alice.ID {
					t.Errorf("alice's new thread: %q, %v", id, err)
				}
				// Bob takes A over. It speaks as him, and only with a new key.
				open[bob.ID] = threadA
				refused("alice's key after bob took the thread", threadA, keyA)
				if id, err := call(threadA, key(bob, threadA)); id != bob.ID {
					t.Errorf("bob's key: %q, %v", id, err)
				}
				open[alice.ID] = threadA
				refused("a thread open in two panes", threadA, keyA)
				if _, err := call(threadA, keyA); err == nil || !strings.Contains(err.Error(), "several sessions") {
					t.Errorf("a thread open in two panes: %v", err)
				}
			}
			// A copied key is no use to a process outside the server.
			open[alice.ID], open[bob.ID] = threadA, ""
			outside := threads[threadA]
			outside.PID = 1 << 30
			threads[threadA] = outside
			refused("a key from outside the server", threadA, keyA)
		})
	}
}

// openCode installs a fake OpenCode v2: a database of (id, title, folder)
// conversations, and a command that reports one running shell and logs calls.
func openCode(t *testing.T, shell string, rows ...[3]string) (log string) {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "opencode.db")
	t.Setenv("OPENCODE_DB", db)
	sql := "CREATE TABLE session_v2 (id TEXT, title TEXT, directory TEXT, parent_id TEXT, time_updated INTEGER);"
	for i, r := range rows {
		sql += fmt.Sprintf("INSERT INTO session_v2 VALUES ('%s','%s','%s',NULL,%d);", r[0], r[1], r[2], i)
	}
	if out, err := exec.Command("sqlite3", db, sql).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	log = filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\ncase \"$*\" in\n--version) echo 2.6.7;;\n*/api/shell*) echo '" + shell + "';;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestMailCaller(t *testing.T) {
	const thread = "11111111-2222-4333-8444-555555555555"
	const notOurs = 1 << 30 // no such process, so never an ancestor
	running := func(session string, pid int) string {
		return fmt.Sprintf(`{"data":[{"pid":%d,"metadata":{"sessionID":"%s"}}]}`, pid, session)
	}
	pin := func(t *testing.T, a *App, name, agent, id string) {
		if _, err := a.Store.Update("demo:"+name, func(s *session.Session) {
			s.Conversation = &conversation.Reference{Agent: agent, ID: id}
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *App, *fakeTmuxRunner, string, string)
		want  string
	}{
		{"its own pane, even from another worktree", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			inPane(t, tm, "moomux-alice", os.Getppid())
			t.Chdir(bob)
		}, "demo:alice"},
		{"a pane it only inherited", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			inPane(t, tm, "moomux-alice", notOurs)
			t.Chdir(alice)
		}, ""},
		{"only a working directory", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) { t.Chdir(alice) }, ""},
		{"a real Codex thread ID without its key", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			t.Setenv("CODEX_THREAD_ID", thread)
			codexThreadFile(t, thread, bob)
		}, ""},
		{"a session's own Codex thread ID without its key", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			t.Setenv("CODEX_THREAD_ID", thread)
			codexThreadFile(t, thread, bob)
			pin(t, a, "bob", "codex", thread)
		}, ""},
		{"a real OpenCode conversation that isn't running this", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			t.Setenv("OPENCODE_SESSION_ID", "ses_b")
			openCode(t, running("ses_b", notOurs), [3]string{"ses_b", "B", bob})
			pin(t, a, "bob", "opencode", "ses_b")
		}, ""},
		{"a command of another OpenCode conversation", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			t.Setenv("OPENCODE_SESSION_ID", "ses_b")
			openCode(t, running("ses_a", os.Getppid()), [3]string{"ses_b", "B", bob})
		}, ""},
		{"OpenCode's server vouches, whatever pane was inherited", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			inPane(t, tm, "moomux-alice", notOurs)
			t.Chdir(alice)
			t.Setenv("OPENCODE_SESSION_ID", "ses_b")
			openCode(t, running("ses_b", os.Getppid()), [3]string{"ses_b", "B", bob})
		}, "demo:bob"},
		{"vouched for, but two sessions share the folder", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			t.Setenv("OPENCODE_SESSION_ID", "ses_b")
			openCode(t, running("ses_b", os.Getppid()), [3]string{"ses_b", "B", bob})
			putSession(t, a, "carol", "opencode", bob)
		}, ""},
		{"a shared folder, but the conversation is known", func(t *testing.T, a *App, tm *fakeTmuxRunner, alice, bob string) {
			t.Setenv("OPENCODE_SESSION_ID", "ses_b")
			openCode(t, running("ses_b", os.Getppid()), [3]string{"ses_b", "B", bob})
			putSession(t, a, "carol", "opencode", bob)
			pin(t, a, "carol", "opencode", "ses_b")
		}, "demo:carol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ownLine(t)
			for _, env := range []string{"TMUX", "TMUX_PANE", "CODEX_THREAD_ID", "OPENCODE_SESSION_ID"} {
				t.Setenv(env, "")
			}
			a, _, tm := newTestApp(t, gitProject("/repo"))
			alice, bob := t.TempDir(), t.TempDir()
			putSession(t, a, "alice", "claude", alice)
			putSession(t, a, "bob", "codex", bob)
			tc.setup(t, a, tm, alice, bob)
			s, err := a.MailCaller("")
			if s.ID != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("MailCaller = %q, %v; want %q", s.ID, err, tc.want)
			}
		})
	}
}

func TestDeliverMailPicksTheOpenCodeConversationOnScreen(t *testing.T) {
	for _, tc := range []struct{ name, title, want string }{
		{"the older one is open", "OC | First plan", "ses_1"},
		{"a title cut short", "OC | First pl...", "ses_1"},
		{"two with that title", "OC | Same", ""},
		{"no conversation open", "OpenCode", ""},
		{"a conversation from elsewhere", "OC | Elsewhere", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, tm := newTestApp(t, gitProject("/repo"))
			dir := t.TempDir()
			alice, bob := putSession(t, a, "alice", "claude", t.TempDir()), putSession(t, a, "bob", "opencode", dir)
			log := openCode(t, "", [3]string{"ses_1", "First plan", dir}, [3]string{"ses_2", "Same", dir}, [3]string{"ses_3", "Same", dir},
				[3]string{"ses_4", "Elsewhere", t.TempDir()}, [3]string{"ses_5", "Newest", dir})
			tm.out["display-message -p -t =moomux-bob:^ #{pane_current_command}"] = "opencode\n"
			tm.out["display-message -p -t =moomux-bob:^ #{pane_title}"] = tc.title + "\n"
			m, err := a.Mail().Send(MailParty(alice), MailParty(bob), "hi", "")
			if err != nil {
				t.Fatal(err)
			}
			err = a.DeliverMail(bob)
			calls, _ := os.ReadFile(log)
			m, _ = a.Mail().Get(m.ID)
			if tc.want == "" {
				if err == nil || strings.Contains(string(calls), "synthetic") || !m.Notified.IsZero() {
					t.Fatalf("not held: %v, %+v\n%s", err, m, calls)
				}
			} else if err != nil || !strings.Contains(string(calls), "sessionID="+tc.want+" ") || m.Notified.IsZero() {
				t.Fatalf("%v, %+v\n%s", err, m, calls)
			}
		})
	}
}

func TestAnUncertainCodexDeliveryIsNotADelivery(t *testing.T) {
	if err := codexOutcome(codexserver.ErrUncertain); !errors.Is(err, mail.ErrUnconfirmed) {
		t.Fatal(err)
	}
	if err := codexOutcome(codexserver.ErrRejected); err == nil || errors.Is(err, mail.ErrUnconfirmed) {
		t.Fatal(err)
	}
	if err := codexOutcome(nil); err != nil {
		t.Fatal(err)
	}
}

// A hook of an agent the visible one started (`claude -p`, say) has the same
// environment, but must not collect the session's messages.
func TestMailHookSessionIgnoresNestedAgents(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	putSession(t, a, "alice", "claude", t.TempDir())
	inPane(t, tm, "moomux-alice", os.Getppid())
	tm.out["list-panes -s -t =moomux-alice -F #{pane_id} #{@moomux_agent_pane}"] = "%1 1\n"
	if s, ok := a.MailHookSession("claude", 1<<30); ok {
		t.Fatalf("a process that isn't in the foreground got %s", s.ID)
	}
}

func TestDeliverMailHoldsForAParkedSession(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	alice := putSession(t, a, "alice", "claude", t.TempDir())
	bob := putSession(t, a, "bob", "opencode", t.TempDir())
	tm.failOn["has-session -t =moomux-bob"] = true
	m, err := a.Mail().Send(MailParty(alice), MailParty(bob), "hi", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DeliverMail(bob); err == nil {
		t.Fatal("delivered to a parked session")
	}
	m, _ = a.Mail().Get(m.ID)
	if got := a.MailStatus(m, nil); !strings.Contains(got, "parked") || !m.Notified.IsZero() {
		t.Fatalf("status = %q, message = %+v", got, m)
	}
	if err := a.Store.Delete(bob.ID); err != nil {
		t.Fatal(err)
	}
	if got := a.MailStatus(m, nil); !strings.Contains(got, "deleted") {
		t.Fatalf("status after delete = %q", got)
	}
}

func TestCarryMailStops(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.CarryMail(ctx)
}

// The thread's folder says nothing about the pane it is open in.
func TestCodexPaneShows(t *testing.T) {
	const ours, other = "11111111-2222-4333-8444-555555555555", "11111111-2222-4333-8444-666666666666"
	t.Setenv("CODEX_HOME", t.TempDir())
	thread := func(id, dir, prompt string) string {
		file := codexThreadFile(t, id, dir)
		lines := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"` + dir + `","originator":"codex-tui","source":"cli","thread_source":"user","timestamp":"2026-01-02T03:04:05Z"}}` + "\n" +
			`{"type":"event_msg","timestamp":"2026-01-02T03:04:06Z","payload":{"type":"user_message","message":"` + prompt + `"}}` + "\n"
		if err := os.WriteFile(file, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	const askOurs, askOther = "Describe the sample harbor at dawn.", "Describe the sample forest at night."
	oursFile, otherFile := thread(ours, gone, askOurs), thread(other, t.TempDir(), askOther)
	const rule = "────────────────────────"
	pane := func(prompt string, files ...string) tmux.CodexPane {
		return tmux.CodexPane{DaemonPID: 2, Daemon: files, Columns: 80, CursorY: 3,
			Screen: "› " + prompt + "\n\n" + rule + "\n›\n" + rule + "\n"}
	}
	s := session.Session{ID: "demo:bob", WorktreePath: t.TempDir()} // neither thread's folder
	check := func(name string, p tmux.CodexPane, want string, wantOK bool) {
		t.Helper()
		if got, ok := codexPaneShows(s, p, ours); got.Thread != want || ok != wantOK {
			t.Errorf("%s: %q, %t; want %q, %t", name, got.Thread, ok, want, wantOK)
		}
	}
	check("resumed from another folder", pane(askOurs, oursFile, otherFile), ours, true)
	check("another thread", pane(askOther, oursFile, otherFile), other, true)
	check("no prompt yet", pane("Something else that no thread has.", oursFile, otherFile), "", false)
	check("a server without the thread", pane("Something else that no thread has.", otherFile), "", true)
	check("nothing could be read", tmux.CodexPane{}, "", false)
	check("embedded, another thread", tmux.CodexPane{Rollout: otherFile}, "", true)
	check("embedded, the same thread", tmux.CodexPane{Rollout: oursFile}, "", false)
	check("unknown embedded filename", tmux.CodexPane{Rollout: "rollout-unknown.jsonl"}, "", false)
	// A later segment shares its thread ID and writer lock with the original.
	const segment = "11111111-2222-4333-8444-777777777777"
	check("embedded, same thread in a later segment", tmux.CodexPane{Rollout: strings.TrimSuffix(oursFile, ".jsonl") + "_" + segment + ".jsonl"}, "", false)
	live := strings.TrimSuffix(otherFile, ".jsonl") + "_" + segment + ".jsonl"
	data, err := os.ReadFile(otherFile)
	if err != nil {
		t.Fatal(err)
	}
	const fresh = "Which files changed in this new turn?"
	if err := os.WriteFile(live, []byte(strings.Replace(string(data), askOther, fresh, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	check("active segment", pane(fresh, oursFile, live), other, true)
	check("stale original history", pane(askOther, oursFile, live), "", false)
	check("two writers for one thread", pane(fresh, oursFile, otherFile, live), "", false)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	check("a match while ours can't be compared", pane(askOther, oursFile, otherFile), "", false)
}

func TestCodexShowsFailsClosed(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	s := putSession(t, a, "alice", "codex", t.TempDir())
	has := "has-session -t " + tmux.Exact(s.TmuxSession)
	tm.failOn = map[string]bool{has: true}
	if got, ok := a.codexShows(s, "x"); !ok || got.Thread != "" {
		t.Errorf("a parked session: %+v, %t", got, ok)
	}
	tm.failOn, tm.failWithOutput = nil, map[string]string{has: "permission denied"}
	if _, ok := a.codexShows(s, "x"); ok {
		t.Error("a tmux error counted as parked")
	}
	tm.failWithOutput = nil
	if _, ok := a.codexShows(s, "x"); ok {
		t.Error("a live pane whose process can't be read counted as showing no thread")
	}
}

func TestMailCodexWelcome(t *testing.T) {
	const screen = "\n  >_ OpenAI Codex (v0.180.0)\n     ~/sample\n  permissions: default\n\n\n  Local  ⌃x b cycle\n\n────────────\n›\n\n────────────\n  status\n"
	for _, tc := range []struct {
		name, text string
		cursor     int
		want       bool
	}{
		{"new conversation", screen, 10, true},
		{"hidden cursor", screen, -1, false},
		{"draft", strings.Replace(screen, "›", "› draft", 1), 10, false},
		{"history", strings.Replace(screen, "\n\n\n", "\n› old conversation\n\n", 1), 10, false},
		{"missing heading", strings.Replace(screen, "OpenAI Codex", "other", 1), 10, false},
		{"missing mode", strings.Replace(screen, "Local  ⌃x b cycle", "", 1), 10, false},
		{"partial screen", "›\n", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pane := tmux.CodexPane{ClientPID: "9", DaemonPID: 2, Screen: tc.text, CursorY: tc.cursor}
			got, ok := codexPaneShows(session.Session{}, pane, "thread")
			if ok != tc.want || got.Thread != "" {
				t.Errorf("thread %q, ruled out %t, want %t", got.Thread, ok, tc.want)
			}
		})
	}
}
