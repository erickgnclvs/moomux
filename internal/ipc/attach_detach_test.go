package ipc

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/session"
)

func TestAttachDetachesQuietClient(t *testing.T) {
	program, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not available")
	}
	s := session.Session{ID: "demo:quiet", TmuxSession: "quiet"}
	c, ln := start(t, &fakeBackend{sessions: []session.Session{s}}, &config.Config{}, nil)
	dir := filepath.Dir(ln.Addr().String())
	socket := filepath.Join(dir, "tmux")
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("SHELL", "/bin/sh")
	// AttachCmd reads this private socket from TMUX, then strips TMUX
	// from its child so tmux can attach on the PTY.
	t.Setenv("TMUX", socket+",0,0")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(program, append([]string{"-S", socket, "-f", "/dev/null"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	target := "=" + s.TmuxSession
	run("new-session", "-d", "-s", s.TmuxSession, "exec /bin/cat")
	t.Cleanup(func() {
		// Let the fixture pane exit on EOF so the private server shuts
		// down normally. This must happen after the detach assertions.
		run("send-keys", "-t", target+":", "C-d")
	})
	run("set-option", "-g", "status", "off")

	attach := func() *Attachment {
		t.Helper()
		a, err := c.Attach(s.ID, 42, 26)
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		t.Cleanup(func() { _ = a.Close() })
		if a.Token == "" {
			t.Fatal("Attach returned no resize token")
		}
		return a
	}
	clients := func() []string {
		return strings.Fields(run("list-clients", "-t", target, "-F", "#{client_pid}"))
	}
	waitForClients := func(count int) []string {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); ; time.Sleep(25 * time.Millisecond) {
			got := clients()
			if len(got) == count {
				return got
			}
			if time.Now().After(end) {
				t.Fatalf("tmux clients = %v, want %d", got, count)
			}
		}
	}

	peer := attach()
	go io.Copy(io.Discard, peer)
	want := waitForClients(1)
	departing := attach()
	before := waitForClients(2)
	if departing.Token == peer.Token {
		t.Fatal("attachments shared a resize token")
	}

	// Without terminal replies, tmux can still draw after its five-second
	// capability probe. Closing before that output can hide the bug. Drain
	// past startup and require a period with no output before closing.
	startup := time.Now().Add(6 * time.Second)
	var buf [4096]byte
	drawn := 0
	for {
		if time.Now().After(startup.Add(3 * time.Second)) {
			t.Fatal("attach never became quiet")
		}
		quiet := time.Now().Add(250 * time.Millisecond)
		if quiet.Before(startup) {
			quiet = startup
		}
		if err := departing.conn.SetReadDeadline(quiet); err != nil {
			t.Fatal(err)
		}
		n, err := departing.Read(buf[:])
		drawn += n
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatalf("drain terminal output: %v", err)
		}
	}
	if drawn == 0 {
		t.Fatal("attach produced no output before it became quiet")
	}
	if err := departing.Close(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		got := clients()
		// Do not resize a still-attached client: a redraw can free the
		// stuck reader and make the old daemon look as if it detached.
		if slices.Equal(got, want) {
			if err := c.ResizeAttach(departing.Token, 42, 26); err != nil && err.Error() == "unknown attach" {
				break
			}
		}
		if time.Now().After(end) {
			t.Fatalf("quiet detach left clients %v (before %v, want only %v) or retained the departing token", got, before, want)
		}
	}
	run("has-session", "-t", target)
}
