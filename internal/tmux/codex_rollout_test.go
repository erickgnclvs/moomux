package tmux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func onlyRollout(p codexProcess) string {
	return p.pane(context.Background()).Rollout
}

func TestProcCodexRollout(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte("codex\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fd := filepath.Join(dir, "fd")
	if err := os.Mkdir(fd, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-session.jsonl")
	if err := os.Symlink(path, filepath.Join(fd, "3")); err != nil {
		t.Fatal(err)
	}
	if got := onlyRollout(procCodexFiles(dir)); got != path {
		t.Fatalf("open rollout = %q", got)
	}
	unreadable := filepath.Join(fd, "5")
	if err := os.WriteFile(unreadable, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := onlyRollout(procCodexFiles(dir)); got != "" {
		t.Fatal("trusted an incomplete list of files")
	}
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "rollout-second.jsonl"), filepath.Join(fd, "4")); err != nil {
		t.Fatal(err)
	}
	if got := onlyRollout(procCodexFiles(dir)); got != "" {
		t.Fatal("picked a thread out of two")
	}
}

func TestForegroundCodexRollout(t *testing.T) {
	const a = "/tmp/chat one/sessions/2026/01/01/rollout-a.jsonl"
	const b = "/tmp/chat one/sessions/2026/01/01/rollout-b.jsonl"
	for _, tc := range []struct {
		name, cmd string
		paths     []string
		want      string
	}{
		{"one", "codex", []string{"/tmp/other.jsonl", a}, a},
		{"duplicates", "codex", []string{a, a}, a},
		{"two threads", "codex", []string{a, b}, ""},
		{"different program", "cat", []string{a}, ""},
		{"only terminal log", "codex", []string{"/tmp/other.jsonl"}, ""},
		{"relative path", "codex", []string{"rollout-a.jsonl"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := onlyRollout(codexFiles(tc.cmd, tc.paths)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
	if got := onlyRollout(parseCodexFiles("p123\x00ccodex\x00\nf9\x00n" + a + "\x00\n")); got != a {
		t.Errorf("lsof rollout = %q", got)
	}
	if got := onlyRollout(parseCodexFiles("p123\x00ccodex\x00\nf9\x00n" + a + "\x00\nf10\x00n" + b + "\x00\n")); got != "" {
		t.Errorf("ambiguous lsof = %q", got)
	}
}

func TestCodexUsesMarkedPane(t *testing.T) {
	f := &fakeRunner{out: map[string]string{
		"list-panes -s -t =work -F #{pane_id} #{@moomux_agent_pane}": "%1 \n%2 1",
		"display-message -p -t %2 #{pane_pid}":                       "312\n",
	}}
	c := &Client{Runner: f}
	foreground := func(shell string) string {
		if shell != "312" {
			t.Fatalf("unexpected shell %q", shell)
		}
		return "600"
	}
	got := c.codexPane("work", foreground, func(pid string) CodexPane {
		if pid != "600" {
			t.Fatalf("unexpected foreground job %q", pid)
		}
		return CodexPane{Rollout: "/tmp/rollout-a.jsonl"}
	})
	if got.Rollout == "" {
		t.Fatal("missing transcript")
	}
	f.out["display-message -p -t %2 #{pane_pid}"] = "-1"
	if c.codexPane("work", foreground, func(pid string) CodexPane { t.Fatal("invalid pid", pid); return CodexPane{} }).Rollout != "" {
		t.Fatal("negative pid accepted")
	}
	for _, call := range f.calls {
		if !strings.HasPrefix(call[0], "list-") && call[0] != "display-message" {
			t.Fatal("unexpected terminal action", call)
		}
	}
}

// The daemon PID file is a locator, never proof that this pane uses it.
func TestCodexConnectedServer(t *testing.T) {
	const root = "/home/test/.codex"
	const thread = "019a1234-0000-7000-8000-000000000111"
	const rollout = root + "/sessions/2025/11/01/rollout-example-" + thread + ".jsonl"
	const lock = root + "/thread-writer-locks/" + thread + ".lock"
	const caller = "p11\x00ccodex\x00\nf9\x00tunix\x00d0x1234\x00n->0xabcd\x00\n"
	const daemon = "p22\x00ccodex\x00\nf2\x00tunix\x00d0xabcd\x00n/tmp/daemon\x00\n" +
		"f3\x00n" + rollout + "\x00\nf4\x00n" + lock + "\x00\n"
	for _, tc := range []struct {
		name, client, server string
		ok                   bool
	}{
		{"connected", caller, daemon, true},
		{"stale PID", caller, strings.ReplaceAll(daemon, "0xabcd", "0x9876"), false},
		{"not a UNIX peer", caller, strings.ReplaceAll(daemon, "tunix", "tREG"), false},
		{"different agent", strings.ReplaceAll(caller, "codex", "cat"), daemon, false},
		{"different server", caller, strings.ReplaceAll(daemon, "codex", "cat"), false},
		{"reader only", caller, strings.ReplaceAll(daemon, lock, "/tmp/other.lock"), false},
		{"ambiguous foreground", caller + "f3\x00n" + rollout + "\x00\nf4\x00n" + rollout + "2.jsonl\x00\n", daemon, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := parseCodexFiles(tc.client), parseCodexFiles(tc.server)
			paths := client.daemonWriters(server, root)
			if tc.ok {
				if len(paths) != 1 || paths[0] != rollout {
					t.Errorf("got %v", paths)
				}
			} else if len(paths) > 0 {
				t.Errorf("unexpected %v", paths)
			}
		})
	}
}

func TestCodexLinuxSocketPeer(t *testing.T) {
	client := codexFiles("codex", []string{"socket:[111]"})
	server := codexFiles("codex", []string{"socket:[222]"})
	for _, tc := range []struct {
		line string
		ok   bool
	}{
		{"u_str ESTAB 0 0 * 111 * 222", true},
		{"u_str ESTAB 0 0 /tmp/example 222 * 111", true},
		{"u_str ESTAB 0 0 * 111 * 2222", false},
		{"u_str LISTEN 0 0 * 111 * 222", false},
		{"u_dgr ESTAB 0 0 * 111 * 222", false},
		{"u_str ESTAB 0 0 * 111 * 333\nu_str ESTAB 0 0 * 222 * 444", false},
	} {
		peers := linuxPeers(tc.line, client.sockets)
		if got := hasCommonSocket(peers, server.sockets); got != tc.ok {
			t.Errorf("socket pair in %q: got %t", tc.line, got)
		}
	}
}

func TestCodexCapturesSameJob(t *testing.T) {
	const capture = "display-message -p -t %2 #{?cursor_flag,#{cursor_y},-1} #{pane_width} ; capture-pane -p -t %2"
	f := &fakeRunner{out: map[string]string{
		"list-panes -s -t =work -F #{pane_id} #{@moomux_agent_pane}": "%1 \n%2 1",
		"display-message -p -t %2 #{pane_pid}":                       "312",
		capture:                                                      "4 48\nmarked",
	}}
	c := &Client{Runner: f}
	empty := c.codexPane("work", func(string) string { return "600" }, func(string) CodexPane { return CodexPane{DaemonPID: 42} })
	if empty.Screen != "marked" || empty.ClientPID != "600" {
		t.Fatal("missing capture before first rollout")
	}
	for _, changed := range []bool{false, true} {
		f.calls = nil
		foreground := func(string) string {
			for _, call := range f.calls {
				if changed && strings.Join(call, " ") == capture {
					return "700"
				}
			}
			return "600"
		}
		got := c.codexPane("work", foreground, func(string) CodexPane { return CodexPane{Daemon: []string{"writer"}} })
		if changed && (len(got.Daemon) > 0 || got.Screen != "") {
			t.Fatal("trusted a capture after the foreground job changed")
		}
		if !changed && (got.Screen != "marked" || got.CursorY != 4 || got.Columns != 48 || got.ClientPID != "600") {
			t.Fatal("missed the marked pane")
		}
	}
}

func TestCodexSegmentWriterLock(t *testing.T) {
	const thread = "019a1234-0000-7000-8000-000000000111"
	const segment = "019a1234-0000-7000-8000-000000000222"
	const path = "/sessions/rollout-example-" + thread + "_" + segment + ".jsonl"
	client := codexProcess{peers: []string{"peer"}}
	for _, id := range []string{thread, segment} {
		server := codexFiles("codex", []string{path, "/thread-writer-locks/" + id + ".lock"})
		server.sockets = []string{"peer"}
		got := client.daemonWriters(server, "/")
		if (len(got) == 1) != (id == thread) {
			t.Errorf("lock %s matched %v", id, got)
		}
	}
}
