package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/session"
)

// reviveFixture is a parked session whose tmux is gone. kind "plain" runs
// every session in one shared folder; "git" gives each its own worktree.
func reviveFixture(t *testing.T, kind, agent string) (*App, *fakeTmuxRunner, session.Session) {
	t.Helper()
	a, _, tm := newTestApp(t, map[string]config.Project{"demo": {Kind: kind, Repo: "/repo", BaseBranch: "main"}})
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "XDG_DATA_HOME", "OPENCODE_DB"} {
		t.Setenv(k, "")
	}
	s := session.Session{ID: "demo:feat", Project: "demo", Name: "feat", WorktreePath: t.TempDir(), Agent: agent}
	s.TmuxSession = TmuxSessionName(s.ID, s.Name)
	tm.failOn["has-session -t ="+s.TmuxSession] = true
	tm.out["list-panes -t ="+s.TmuxSession+":^ -F #{pane_id}"] = "%0\n"
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	return a, tm, s
}

// launchedCmd is the agent command EnsureTmux typed into the new pane.
func launchedCmd(t *testing.T, a *App, tm *fakeTmuxRunner, id string) string {
	t.Helper()
	tm.calls = nil
	if _, err := a.EnsureTmux(id); err != nil {
		t.Fatal(err)
	}
	for _, c := range tm.calls {
		if len(c) == 5 && c[0] == "send-keys" && c[4] == "Enter" {
			return c[3]
		}
	}
	t.Fatalf("no agent launched; calls = %v", tm.calls)
	return ""
}

func writeClaudeTranscripts(t *testing.T, cwd string, ids ...string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".claude", "projects", prompt.EncodeCwd(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func writeClaudeRecord(t *testing.T, pid int, id, cwd, tmuxPane string, updated int64) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, fmt.Sprintf("%d.json", pid))
	body := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"tmux":%q,"updatedAt":%d}`, pid, id, cwd, tmuxPane, updated)
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// The Ghostty-killed case: two sessions share one folder, each Claude's
// record is seen while it runs, then every Claude dies with its record.
// Reviving must bring each session back in its own conversation.
func TestReviveResumesEachClaudesOwnConversationInASharedFolder(t *testing.T) {
	a, tm, s := reviveFixture(t, "plain", "claude")
	n := s
	n.ID, n.Name = "demo:other", "other"
	n.TmuxSession = TmuxSessionName(n.ID, n.Name)
	if err := a.Store.Put(n); err != nil {
		t.Fatal(err)
	}
	tm.out["list-panes -a -F #{session_name}\t#{pane_pipe_pid}\t#{?pane_pipe,#{@moomux_codex_state},}\t#{pane_current_command}"] =
		s.TmuxSession + "\t\t\tclaude\n" + n.TmuxSession + "\t\t\tclaude\n"
	writeClaudeTranscripts(t, s.WorktreePath, "mine", "theirs")
	records := []string{
		writeClaudeRecord(t, 1, "mine", s.WorktreePath, s.TmuxSession+":@1.%1", 1),
		writeClaudeRecord(t, 2, "theirs", s.WorktreePath, n.TmuxSession+":@2.%2", 2),
		// Some other Claude in this tmux session, in another folder: not the agent.
		writeClaudeRecord(t, 3, "elsewhere", t.TempDir(), s.TmuxSession+":@1.%3", 3),
	}

	a.TmuxStates()
	for _, f := range records {
		_ = os.Remove(f) // Claude deletes its record on exit.
	}
	a.TmuxStates()

	for id, want := range map[string]string{s.ID: "claude --resume mine", n.ID: "claude --resume theirs"} {
		if got := launchedCmd(t, a, tm, id); got != want {
			t.Errorf("%s revived with %q, want %q", id, got, want)
		}
	}
}

func TestReviveClaudeFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name, kind, stored string
		transcripts        []string
		want               string
	}{
		{"own worktree without a stored id continues", "git", "", []string{"old"}, "claude --continue"},
		{"shared folder without a stored id starts fresh", "plain", "", []string{"neighbour"}, "claude"},
		{"nothing to resume starts fresh", "git", "", nil, "claude"},
		{"stored id never saved is not resumed", "plain", "cleared", nil, "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tm, s := reviveFixture(t, tc.kind, "claude")
			s.ClaudeSessionID = tc.stored
			if err := a.Store.Put(s); err != nil {
				t.Fatal(err)
			}
			writeClaudeTranscripts(t, s.WorktreePath, tc.transcripts...)
			if got := launchedCmd(t, a, tm, s.ID); got != tc.want {
				t.Fatalf("revived with %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReviveCodexAndOpenCode(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	sql := func(t *testing.T, db, statement string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sqlite3", db, statement).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	t.Run("codex", func(t *testing.T) {
		a, tm, s := reviveFixture(t, "git", "codex")
		if got := launchedCmd(t, a, tm, s.ID); got != "codex" {
			t.Fatalf("no history: revived with %q", got)
		}
		home := t.TempDir()
		t.Setenv("CODEX_HOME", home)
		// An empty state file can sit alongside the active Codex database.
		if err := os.WriteFile(filepath.Join(home, "state_0.sqlite"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		sql(t, filepath.Join(home, "state_5.sqlite"),
			fmt.Sprintf("CREATE TABLE threads (id TEXT, cwd TEXT); INSERT INTO threads VALUES ('t1', '%s');", s.WorktreePath))
		if got := launchedCmd(t, a, tm, s.ID); got != "codex resume --last" {
			t.Fatalf("revived with %q", got)
		}
	})
	t.Run("opencode", func(t *testing.T) {
		a, tm, s := reviveFixture(t, "git", "opencode")
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)
		sql(t, filepath.Join(data, "opencode", "opencode.db"), fmt.Sprintf(`
CREATE TABLE session (id TEXT, parent_id TEXT, directory TEXT, time_updated INTEGER);
INSERT INTO session VALUES ('ses_old', NULL, '%[1]s', 1), ('ses_new', NULL, '%[1]s', 2),
  ('ses_child', 'ses_new', '%[1]s', 3), ('ses_elsewhere', NULL, '/elsewhere', 4);`, s.WorktreePath))
		if got := launchedCmd(t, a, tm, s.ID); got != "opencode --session ses_new" {
			t.Fatalf("revived with %q", got)
		}
	})
}
