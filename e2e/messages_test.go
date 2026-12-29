//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/app"
	"github.com/erickgnclvs/moomux/internal/session"
)

// Two real sessions write to each other with the real binary, each from its
// own pane. The agents are a plain shell: what matters here is that the name
// on a message is the pane's, that a hook under that shell stays quiet unless
// its parent is in the foreground, and that nothing is typed into the pane.
func TestSessionsMessageEachOther(t *testing.T) {
	// Before newTestApp moves HOME, and Go's module cache with it.
	bin := filepath.Join(t.TempDir(), "moomux")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	a := newTestApp(t)
	dir := filepath.Dir(a.CfgPath)
	// The binary finds its store through XDG_CONFIG_HOME.
	config := filepath.Join(dir, "config")
	a.Store = &session.Store{Path: filepath.Join(config, "moomux", "sessions.json")}
	run := func(s session.Session, command string) string {
		t.Helper()
		out := filepath.Join(dir, "out")
		_ = os.Remove(out)
		_ = os.Remove(out + ".done")
		line := "XDG_CONFIG_HOME='" + config + "' " + command + " > '" + out + "' 2>&1; touch '" + out + ".done'"
		if _, err := a.Tmux.Runner.Run("send-keys", "-t", "="+s.TmuxSession+":", line, "Enter"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, command, func() bool { _, err := os.Stat(out + ".done"); return err == nil })
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	open := func(name string) session.Session {
		t.Helper()
		s := session.Session{ID: "demo:" + name, Project: "demo", Name: name, Agent: "claude", TmuxSession: "moomux-e2e-msg-" + name, WorktreePath: t.TempDir()}
		if err := a.Store.Put(s); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Tmux.Runner.Run("new-session", "-d", "-s", s.TmuxSession, "-c", s.WorktreePath, "/bin/sh"); err != nil {
			t.Fatal(err)
		}
		return s
	}
	alice, bob := open("alice"), open("bob")

	// From bob's directory it is still alice who writes.
	sent := run(alice, "sh -c \"cd '"+bob.WorktreePath+"' && '"+bin+"' msg send bob 'ping one'\"")
	id, _, _ := strings.Cut(sent, " ")
	if got := a.Mail().Unread(app.MailParty(bob)); len(got) != 1 || got[0].ID != id || got[0].From.ID != alice.ID {
		t.Fatalf("unread = %+v after %q", got, sent)
	}
	if pane, _ := a.Tmux.Runner.Run("capture-pane", "-p", "-t", "="+bob.TmuxSession+":"); strings.Contains(pane, "ping") || strings.Contains(pane, "Moomux") {
		t.Fatalf("something was typed into bob's pane:\n%s", pane)
	}
	// Codex's shared server can run in the pane that first needed it. Commands
	// of every thread then descend from that pane and inherit its TMUX_PANE.
	server := filepath.Join(dir, "server", "codex")
	if err := os.MkdirAll(filepath.Dir(server), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", server); err != nil {
		t.Fatal(err)
	}
	send := filepath.Join(dir, "send.sh")
	if err := os.WriteFile(send, []byte("CODEX_THREAD_ID=11111111-2222-4333-8444-555555555555 '"+bin+"' msg send bob spoof\ntrue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run(alice, "'"+server+"' '"+send+"' app-server"); !strings.Contains(out, "can't tell which session this is") {
		t.Fatalf("a shared server's command was taken for its pane's: %s", out)
	}
	own := run(alice, "'"+server+"' '"+send+"'")
	if !strings.Contains(own, "to demo:bob") {
		t.Fatalf("a Codex that runs in the pane itself was refused: %s", own)
	}
	ownID, _, _ := strings.Cut(own, " ")
	if out := run(bob, "'"+bin+"' msg read "+ownID); !strings.Contains(out, "from session demo:alice") || !strings.Contains(out, "\n> spoof\n") {
		t.Fatalf("bob read %q", out)
	}
	if got := a.Mail().To(app.MailParty(bob)); len(got) != 2 {
		t.Fatalf("a refused command stored a message: %+v", got)
	}
	// What a pane's program is must be certain before another session's thread
	// is trusted: a Codex under a launcher counts, a pane that is gone doesn't.
	showsCodex := func(name string, want, wantOK bool, command ...string) {
		t.Helper()
		args := append([]string{"new-session", "-d", "-s", "moomux-e2e-shows", "-c", dir}, command...)
		if _, err := a.Tmux.Runner.Run(args...); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Tmux.KillSession("moomux-e2e-shows") }()
		var got, ok bool
		for range 40 {
			if got, ok = a.Tmux.ShowsCodex("moomux-e2e-shows"); got == want && ok == wantOK {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: ShowsCodex = %t, %t", name, got, ok)
	}
	pause := filepath.Join(dir, "pause.sh")
	if err := os.WriteFile(pause, []byte("sleep 30\ntrue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	showsCodex("a shell", false, true, "/bin/sh")
	showsCodex("codex", true, true, server, pause)
	showsCodex("codex under a launcher", true, true, "/bin/sh", "-c", "'"+server+"' '"+pause+"'; true")
	if _, ok := a.Tmux.ShowsCodex("moomux-e2e-shows"); ok {
		t.Fatal("a pane that is gone was read")
	}
	// Shells under an agent's name stand in for the agents.
	fake := func(agent string) string {
		link := filepath.Join(dir, agent)
		if err := os.Symlink("/bin/sh", link); err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(dir, agent+".sh")
		if err := os.WriteFile(script, []byte("echo '{\"hook_event_name\":\"Stop\"}' | '"+bin+"' hook codex mail\ntrue\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return "'" + link + "' '" + script + "'"
	}
	codex := fake("codex")
	for name, command := range map[string]string{
		"another agent":              fake("claude"),
		"a program that is no agent": fake("sample"),
		"an agent in the background": codex + " & wait; true",
		"an agent's shared server":   codex + " app-server",
	} {
		if out := run(bob, command); strings.Contains(out, "decision") {
			t.Fatalf("%s took the message: %s", name, out)
		}
	}
	if out := run(bob, codex); !strings.Contains(out, `"decision":"block"`) || strings.Contains(out, "ping one") {
		t.Fatalf("hook printed %q", out)
	}
	if out := run(bob, "'"+bin+"' msg read"); !strings.Contains(out, "from session demo:alice (claude)") || !strings.Contains(out, "\n> ping one\n") {
		t.Fatalf("read printed %q", out)
	}
	run(bob, "'"+bin+"' msg reply "+id+" 'pong'")
	if out := run(alice, "'"+bin+"' msg read"); !strings.Contains(out, "answering "+id) || !strings.Contains(out, "\n> pong\n") {
		t.Fatalf("reply printed %q", out)
	}
}
