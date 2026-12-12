package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	if got := procCodexRollout(dir); got != path {
		t.Fatalf("open rollout = %q", got)
	}
	unreadable := filepath.Join(fd, "5")
	if err := os.WriteFile(unreadable, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := procCodexRollout(dir); got != "" {
		t.Fatal("trusted an incomplete list of files")
	}
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "rollout-second.jsonl"), filepath.Join(fd, "4")); err != nil {
		t.Fatal(err)
	}
	if got := procCodexRollout(dir); got != "" {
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
			if got := singleCodexRollout(tc.cmd, tc.paths); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
	if got := parseCodexFiles("p123\x00ccodex\x00\nf9\x00n" + a + "\x00\n"); got != a {
		t.Errorf("lsof rollout = %q", got)
	}
	if got := parseCodexFiles("p123\x00ccodex\x00\nf9\x00n" + a + "\x00\nf10\x00n" + b + "\x00\n"); got != "" {
		t.Errorf("ambiguous lsof = %q", got)
	}
}

func TestCodexUsesMarkedPane(t *testing.T) {
	f := &fakeRunner{out: map[string]string{
		"list-panes -s -t =work -F #{pane_id} #{@moomux_agent_pane}": "%1 \n%2 1",
		"display-message -p -t %2 #{pane_pid}":                       "312\n",
	}}
	c := &Client{Runner: f}
	var seen string
	got := c.codexRollout("work", func(pid string) string { seen = pid; return "/tmp/rollout-a.jsonl" })
	if seen != "312" || got == "" {
		t.Fatal(seen, got)
	}
	f.out["display-message -p -t %2 #{pane_pid}"] = "-1"
	if c.codexRollout("work", func(pid string) string { t.Fatal("invalid pid", pid); return "" }) != "" {
		t.Fatal("negative pid accepted")
	}
	for _, call := range f.calls {
		if !strings.HasPrefix(call[0], "list-") && call[0] != "display-message" {
			t.Fatal("unexpected terminal action", call)
		}
	}
}
