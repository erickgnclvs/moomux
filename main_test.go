package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/app"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/ipc"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
	"github.com/erickgnclvs/moomux/internal/tui"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

// explicitFlagOverride must tell an unset -dangerous apart from an
// explicitly passed one — a plain flag.Bool default can't, and runSpawn used
// to force every spawned session non-dangerous regardless of the project's
// configured default before this distinction existed.
func TestExplicitFlagOverride(t *testing.T) {
	newFlagSet := func(args []string) (*flag.FlagSet, *bool) {
		fs := flag.NewFlagSet("spawn", flag.ContinueOnError)
		dangerous := fs.Bool("dangerous", false, "")
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse: %v", err)
		}
		return fs, dangerous
	}

	fs, dangerous := newFlagSet(nil)
	if got := explicitFlagOverride(fs, "dangerous", *dangerous); got != nil {
		t.Fatalf("unset flag: got override %v, want nil", *got)
	}

	fs, dangerous = newFlagSet([]string{"-dangerous=true"})
	if got := explicitFlagOverride(fs, "dangerous", *dangerous); got == nil || !*got {
		t.Fatalf("-dangerous=true: got %v, want pointer to true", got)
	}

	fs, dangerous = newFlagSet([]string{"-dangerous=false"})
	if got := explicitFlagOverride(fs, "dangerous", *dangerous); got == nil || *got {
		t.Fatalf("-dangerous=false: got %v, want pointer to false", got)
	}
}

// saveConfig must log a Save failure rather than silently discard it —
// otherwise cfg.TmuxSetupAsked/AutoTmuxAsked being lost would reopen the
// first-run prompts on every subsequent launch with no indication why.
func TestSaveConfigLogsFailure(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	saveConfig(filepath.Join(blocker, "config.toml"), &config.Config{})

	if !bytes.Contains(buf.Bytes(), []byte("config save failed")) {
		t.Fatalf("expected a logged failure, got: %s", buf.String())
	}
}

type stubTmuxRunner map[string]string

func (r stubTmuxRunner) Run(args ...string) (string, error) {
	return r[strings.Join(args, " ")], nil
}

// twoSessions is an app with sessions demo:a and demo:b, whose worktrees are
// root/a and root/b, and a tmux server on which pane %1 belongs to a.
func twoSessions(t *testing.T) (a *app.App, root string) {
	t.Helper()
	root = t.TempDir()
	store := &session.Store{Path: filepath.Join(root, "sessions.json")}
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(root, n, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		s := session.Session{ID: "demo:" + n, Project: "demo", Name: n, WorktreePath: filepath.Join(root, n), TmuxSession: "moomux-" + n + "-1111"}
		if err := store.Put(s); err != nil {
			t.Fatal(err)
		}
	}

	// An untargeted query sees session a, even when the tool shell runs in b.
	a = &app.App{Store: store, Tmux: &tmux.Client{Runner: stubTmuxRunner{
		"display-message -p #S":                               "moomux-a-1111\n",
		"display-message -p -t %1 #{pane_id} #{session_name}": "%1 moomux-a-1111\n",
		"display-message -p -t %2 #{pane_id} #{session_name}": "%2 unmanaged\n",
		"display-message -p -t %9 #{pane_id} #{session_name}": "%1 moomux-a-1111\n",
	}}}
	t.Setenv("TMUX", "/tmp/tmux-501/default,1,0")
	return a, root
}

func TestCurrentSession(t *testing.T) {
	a, root := twoSessions(t)
	subdir := filepath.Join(root, "b", "src")
	for _, tc := range []struct {
		name, pane, cwd, want string
	}{
		{"valid pane after cd", "%1", subdir, "demo:a"},
		{"absent pane", "", subdir, "demo:b"},
		{"stale pane", "%8", subdir, "demo:b"},
		{"different pane returned", "%9", subdir, "demo:b"},
		{"unmanaged pane", "%2", subdir, "demo:b"},
		{"outside a worktree with stale pane", "%8", root, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX_PANE", tc.pane)
			t.Chdir(tc.cwd)
			s, err := currentSession(a)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "no moomux session") {
					t.Fatalf("got session %q, error %v; want a missing-session error", s.ID, err)
				}
			} else if err != nil || s.ID != tc.want {
				t.Fatalf("got session %q, error %v; want %q", s.ID, err, tc.want)
			}
		})
	}
}

// TestParseMoveArgs: an empty -folder means the top level, so a missing one
// (or one after the names, which flag doesn't parse) has to be an error.
func TestParseMoveArgs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantFolder string
		wantNames  []string
		wantErr    string
	}{
		{"help", []string{"-h"}, "", nil, flag.ErrHelp.Error()},
		{"nothing", nil, "", nil, "-folder is required"},
		{"no folder", []string{"a"}, "", nil, "-folder is required"},
		{"folder after a name", []string{"a", "-folder", "x"}, "", nil, "-folder is required"},
		{"current session", []string{"-folder", "x"}, "x", nil, ""},
		{"top level", []string{"-folder", "", "a"}, "", []string{"a"}, ""},
		{"several", []string{"-folder", "x", "a", "demo:b"}, "x", []string{"a", "demo:b"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder, names, err := parseMoveArgs(tc.args, io.Discard)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err %v; want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || folder != tc.wantFolder || !slices.Equal(names, tc.wantNames) {
				t.Fatalf("got %q %q err %v; want %q %q", folder, names, err, tc.wantFolder, tc.wantNames)
			}
		})
	}
}

// TestMoveTargets: one bad name resolves to no targets at all, and no names
// means the caller's own session.
func TestMoveTargets(t *testing.T) {
	a, root := twoSessions(t)
	t.Setenv("TMUX_PANE", "%1")
	t.Chdir(root)
	for _, tc := range []struct {
		names, want []string
		wantErr     string
	}{
		{nil, []string{"demo:a"}, ""},
		{[]string{"b", "demo:a"}, []string{"demo:b", "demo:a"}, ""},
		{[]string{"b", "zzz"}, nil, `no moomux session named "zzz"`},
	} {
		targets, err := moveTargets(a, tc.names)
		var ids []string
		for _, s := range targets {
			ids = append(ids, s.ID)
		}
		if !slices.Equal(ids, tc.want) || (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%q: got %q, err %v; want %q, %q", tc.names, ids, err, tc.want, tc.wantErr)
		}
	}
}

// TestParseParkArgs: agents have run `moomux park --help` to read its options
// and parked themselves, because park ignored its arguments. Only a session
// name or --self may get as far as parking anything.
func TestParseParkArgs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantName string
		wantSelf bool
		wantErr  string
	}{
		{"long help", []string{"--help"}, "", false, flag.ErrHelp.Error()},
		{"short help", []string{"-h"}, "", false, flag.ErrHelp.Error()},
		{"unknown flag", []string{"--bogus"}, "", false, "not defined"},
		{"no target", nil, "", false, "--self"},
		{"two names", []string{"a", "b"}, "", false, "one session"},
		{"name and self", []string{"-self", "a"}, "", false, "not both"},
		{"self after a name", []string{"a", "--self"}, "", false, "one session"},
		{"name", []string{"a"}, "a", false, ""},
		{"self", []string{"--self"}, "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			name, self, err := parseParkArgs(tc.args, &out)
			if tc.wantErr == "" {
				if err != nil || name != tc.wantName || self != tc.wantSelf {
					t.Fatalf("got name %q self %v err %v; want %q %v", name, self, err, tc.wantName, tc.wantSelf)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got name %q self %v err %v; want an error containing %q", name, self, err, tc.wantErr)
			}
			if errors.Is(err, flag.ErrHelp) && !strings.Contains(out.String(), "moomux park <session>") {
				t.Fatalf("help printed %q, want the usage", out.String())
			}
		})
	}
}

// TestParkTarget: a name picks exactly that session, wherever the caller's
// shell has cd'd, and never the caller's own session: that takes --self,
// which resolves as currentSession does.
func TestParkTarget(t *testing.T) {
	a, root := twoSessions(t)
	if err := os.MkdirAll(filepath.Join(root, "other-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Put(session.Session{ID: "other:a", Project: "other", Name: "a", WorktreePath: filepath.Join(root, "other-a"), TmuxSession: "moomux-oa-3333"}); err != nil {
		t.Fatal(err)
	}
	inA, inB := filepath.Join(root, "a", "src"), filepath.Join(root, "b", "src")
	for _, tc := range []struct {
		name, target string
		self         bool
		pane, cwd    string
		want         string // a session ID, or else a substring of the error
	}{
		{"by name", "b", false, "%1", inA, "demo:b"},
		{"by id", "demo:b", false, "%1", inA, "demo:b"},
		{"by tmux name", "moomux-b-1111", false, "%1", inA, "demo:b"},
		{"other project's session by id", "other:a", false, "%1", inA, "other:a"},
		{"ambiguous name", "a", false, "%1", inA, "several sessions"},
		{"unknown name", "zzz", false, "%1", inA, "no moomux session named"},
		{"own session by pane, cwd elsewhere", "demo:a", false, "%1", inB, "--self"},
		{"pane wins over a cwd inside the target", "b", false, "%1", inB, "demo:b"},
		{"own session by cwd, no pane", "b", false, "", inB, "--self"},
		{"self by pane, cwd elsewhere", "", true, "%1", inB, "demo:a"},
		{"self by cwd, no pane", "", true, "", inB, "demo:b"},
		{"self outside any session", "", true, "", root, "no moomux session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX_PANE", tc.pane)
			t.Chdir(tc.cwd)
			s, err := parkTarget(a, tc.target, tc.self)
			if strings.Contains(tc.want, ":") {
				if err != nil || s.ID != tc.want {
					t.Fatalf("got session %q, err %v; want %q", s.ID, err, tc.want)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got session %q, err %v; want an error containing %q", s.ID, err, tc.want)
			}
		})
	}
}

// TestParseReopenArgs: reading reopen's options must reopen nothing, and it
// takes exactly one session name.
func TestParseReopenArgs(t *testing.T) {
	for _, tc := range []struct {
		name               string
		args               []string
		wantName, wantText string
		wantErr            string
	}{
		{"long help", []string{"--help"}, "", "", flag.ErrHelp.Error()},
		{"short help", []string{"-h"}, "", "", flag.ErrHelp.Error()},
		{"unknown flag", []string{"--bogus"}, "", "", "not defined"},
		{"no name", nil, "", "", "one session name"},
		{"two names", []string{"a", "b"}, "", "", "one session name"},
		{"prompt after the name", []string{"a", "-prompt", "hi"}, "", "", "one session name"},
		{"name", []string{"a"}, "a", "", ""},
		{"prompt", []string{"-prompt", "keep going", "demo:a"}, "demo:a", "keep going", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			name, prompt, err := parseReopenArgs(tc.args, &out)
			if tc.wantErr == "" {
				if err != nil || name != tc.wantName || prompt != tc.wantText {
					t.Fatalf("got name %q prompt %q err %v; want %q %q", name, prompt, err, tc.wantName, tc.wantText)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got name %q err %v; want an error containing %q", name, err, tc.wantErr)
			}
			if errors.Is(err, flag.ErrHelp) && !strings.Contains(out.String(), "moomux reopen [-prompt <text>] <session>") {
				t.Fatalf("help printed %q, want the usage", out.String())
			}
		})
	}
}

// TestReopenTarget: reopen goes by name alone. The caller's pane and cwd
// play no part (park used to resolve $TMUX first and hit its caller), a live
// session is refused, and every failure lists the parked sessions.
func TestReopenTarget(t *testing.T) {
	a, root := twoSessions(t)
	if err := a.Store.Put(session.Session{ID: "demo:c", Project: "demo", Name: "c", WorktreePath: filepath.Join(root, "c"), TmuxSession: "moomux-c-1111", Archived: true}); err != nil {
		t.Fatal(err)
	}
	a.Tmux.Runner.(stubTmuxRunner)["list-sessions -F #{session_name}"] = "moomux-a-1111\n"
	inA, inB := filepath.Join(root, "a", "src"), filepath.Join(root, "b", "src")
	for _, tc := range []struct {
		name, target, pane, cwd string
		want                    string // a session ID, or else a substring of the error
	}{
		{"by name, caller in another session", "b", "%1", inA, "demo:b"},
		{"by name, cwd inside the target", "b", "", inB, "demo:b"},
		{"by id", "demo:b", "%1", inB, "demo:b"},
		{"by tmux name", "moomux-b-1111", "%1", inA, "demo:b"},
		{"archived but parked", "c", "%1", inA, "demo:c"},
		{"live session", "a", "", inB, "demo:a is not parked"},
		{"unknown name", "zzz", "%1", inA, "no moomux session named"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX_PANE", tc.pane)
			t.Chdir(tc.cwd)
			s, err := reopenTarget(a, tc.target)
			if strings.Contains(tc.want, ":") && !strings.Contains(tc.want, " ") {
				if err != nil || s.ID != tc.want {
					t.Fatalf("got session %q, err %v; want %q", s.ID, err, tc.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got session %q, err %v; want an error containing %q", s.ID, err, tc.want)
			}
			// The listing names the parked session, not the live or archived ones.
			if msg := err.Error(); !strings.Contains(msg, "parked sessions:\n  demo:b") || strings.Contains(msg, "  demo:a") || strings.Contains(msg, "demo:c") {
				t.Fatalf("error %q should list exactly the parked, unarchived session demo:b", msg)
			}
		})
	}
}

// TestParkHelperCommandIsDetached reproduces the Codex /kill failure where
// closing the iTerm tab killed `moomux park` before it reached tmux. The
// helper must have its own session so it survives closing the invoking tab.
func TestParkHelperCommandIsDetached(t *testing.T) {
	for _, subcommand := range []string{"__park-detached", "__park-worker"} {
		cmd := newParkHelperCommand("/tmp/moomux", subcommand, "demo:a")
		if cmd.Path != "/tmp/moomux" {
			t.Fatalf("helper path = %q, want /tmp/moomux", cmd.Path)
		}
		wantArgs := []string{"/tmp/moomux", subcommand, "demo:a"}
		if len(cmd.Args) != len(wantArgs) {
			t.Fatalf("helper args = %q, want %q", cmd.Args, wantArgs)
		}
		for i := range wantArgs {
			if cmd.Args[i] != wantArgs[i] {
				t.Fatalf("helper args = %q, want %q", cmd.Args, wantArgs)
			}
		}
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
			t.Fatal("park helper must start in a detached process session")
		}
		// Regression: a /kill invocation's stdout is a pipe the host CLI
		// reads to capture command output, not a stable tty. Wiring the
		// detached helper's stdio to it (as runPark used to, via
		// cmd.Stdout/Stderr = os.Stdout/os.Stderr after construction) ties
		// the helper's lifetime to that pipe staying open, so the read side
		// blocking on/timing out waiting for EOF can kill the helper before
		// it reaches CloseTab — closing tmux but leaving the tab open.
		if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
			t.Fatal("park helper must not inherit the caller's stdio — leave it unset so it goes to /dev/null")
		}
	}
}

// TestOrNone covers the formatting `moomux tag` (called with neither flag
// set) relies on to report an untagged field as "none" rather than a blank,
// easy-to-miss line.
func TestOrNone(t *testing.T) {
	if got := orNone(""); got != "none" {
		t.Fatalf("orNone(%q) = %q, want %q", "", got, "none")
	}
	if got := orNone("https://example.com/x"); got != "https://example.com/x" {
		t.Fatalf("orNone did not pass through a non-empty value: %q", got)
	}
}

// antigravityQuery pulls the real production query string out of
// buildWatcher, so this test can't drift from what ships.
func antigravityQuery(t *testing.T, home string) string {
	t.Helper()
	multi, ok := buildWatcher(home).(*watcher.MultiWatcher)
	if !ok {
		t.Fatalf("buildWatcher returned %T, want *watcher.MultiWatcher", buildWatcher(home))
	}
	for _, w := range multi.Watchers {
		sq, ok := w.(*watcher.SQLiteWatcher)
		if ok && strings.Contains(sq.DB, "conversation_summaries.db") {
			return sq.Query
		}
	}
	t.Fatal("no antigravity SQLiteWatcher in buildWatcher")
	return ""
}

// TestAntigravityQueryGroupsPerWorktree runs the shipped Antigravity query
// against a real SQLite database built from Antigravity's real schema.
//
// Two traps it pins, both of which produce a *plausible* result rather than
// an error. First, json_each exposes its own `path` column, so aliasing the
// worktree as "path" makes GROUP BY bind to json_each's constant "$" instead
// of the alias — every worktree collapses into one group and the watcher
// reports a single arbitrary path. Second, not_fully_idle is only ever
// cleared by agy itself, so a session parked mid-turn leaves the row stuck at
// 1; without a staleness bound that row reports "now" forever and the
// watcher's ActiveAge decay can never mark the worktree idle.
func TestAntigravityQueryGroupsPerWorktree(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not on PATH")
	}
	home := t.TempDir()
	db := filepath.Join(home, "conversation_summaries.db")

	const schema = `CREATE TABLE conversation_summaries (
	  conversation_id text, last_modified_time datetime NOT NULL,
	  workspace_uris text NOT NULL, not_fully_idle numeric NOT NULL DEFAULT false,
	  killed numeric NOT NULL DEFAULT false, PRIMARY KEY (conversation_id));
	INSERT INTO conversation_summaries VALUES
	  -- Two conversations in one worktree: they must fold into one row.
	  ('a', datetime('now','-3 hours'), '["file:///wt/one"]', 0, 0),
	  ('b', datetime('now','-2 hours'), '["file:///wt/one"]', 0, 0),
	  -- A second worktree, which must survive as its own row.
	  ('c', datetime('now','-90 minutes'), '["file:///wt/two"]', 0, 0),
	  -- Parked mid-turn hours ago: not_fully_idle stuck at 1, killed still 0.
	  ('d', datetime('now','-4 hours'), '["file:///wt/stuck"]', 1, 0),
	  -- Genuinely working right now.
	  ('e', datetime('now'), '["file:///wt/live"]', 1, 0),
	  -- Percent-escaped space in the URI, and a row with no workspace at all.
	  ('f', datetime('now','-1 hours'), '["file:///wt/a%20b"]', 0, 0),
	  ('g', datetime('now'), '', 0, 0);`
	cmd := exec.Command(sqlite3, db)
	cmd.Stdin = strings.NewReader(schema)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed db: %v\n%s", err, out)
	}

	out, err := exec.Command(sqlite3, "-separator", "\t", db, antigravityQuery(t, home)).Output()
	if err != nil {
		t.Fatalf("run query: %v", err)
	}
	got := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path, ms, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(ms, 10, 64)
		if err != nil {
			t.Fatalf("parse %q: %v", line, err)
		}
		got[path] = n
	}

	// The query returns workspace_uris verbatim; SQLiteWatcher.URIPaths does
	// the percent-decoding (see TestSQLiteWatcherDecodesURIPaths).
	wantPaths := []string{"file:///wt/one", "file:///wt/two", "file:///wt/stuck", "file:///wt/live", "file:///wt/a%20b"}
	if len(got) != len(wantPaths) {
		t.Fatalf("got %d worktrees %v, want %d %v", len(got), got, len(wantPaths), wantPaths)
	}
	for _, p := range wantPaths {
		if _, ok := got[p]; !ok {
			t.Fatalf("missing worktree %q in %v", p, got)
		}
	}

	nowMs := time.Now().UnixMilli()
	const activeAge = 10 * time.Second
	fresh := func(p string) bool {
		return time.Duration(nowMs-got[p])*time.Millisecond <= activeAge
	}
	// The stuck row must have decayed to its real last-modified time; only a
	// genuinely current conversation may read as active.
	if fresh("file:///wt/stuck") {
		t.Errorf("/wt/stuck reports active (%d vs now %d): stale not_fully_idle row never decays", got["file:///wt/stuck"], nowMs)
	}
	if !fresh("file:///wt/live") {
		t.Errorf("/wt/live reports idle (%d vs now %d): a working session must read as active", got["file:///wt/live"], nowMs)
	}
	// Folded worktree keeps the newer of its two conversations.
	if got["file:///wt/one"] <= got["file:///wt/stuck"] {
		t.Errorf("/wt/one = %d, want the newer of its two conversations", got["file:///wt/one"])
	}
}

// TestConnectPrefersARunningServe is the out-of-sync fix at the process
// level. Bare `moomux` used to build its own core unconditionally, so a user
// running the terminal TUI alongside the Mac app (which drives `moomux
// serve`) had two cores over one config.toml. Sessions stayed in step only
// because App.Sessions re-reads the store on every call; config has no such
// reload on its read path, so it drifted and stayed drifted.
//
// connect is what run() branches on: a live serve means attach to it, an
// error means be the core ourselves.
func TestConnectPrefersARunningServe(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfg := &config.Config{Projects: map[string]config.Project{"served": {Repo: filepath.Join(dir, "repo")}}}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	store := &session.Store{Path: filepath.Join(dir, "sessions.json")}
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	a := &app.App{Store: store, Cfg: cfg, CfgPath: cfgPath, Tmux: &tmux.Client{Runner: stubTmuxRunner{}}}

	// Short path deliberately: a unix socket path is capped around 104
	// bytes, and t.TempDir() under a long test name can spend most of that.
	sockDir, err := os.MkdirTemp("", "mx")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sock := filepath.Join(sockDir, "s")

	ln, err := ipc.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &ipc.Server{Backend: a, Config: a.ConfigSnapshot, AgentOptions: a.AgentOptions}
	go srv.Serve(ln)

	c, got, agentOptions, err := connect(sock)
	if err != nil {
		t.Fatalf("connect to a live serve: %v", err)
	}
	if c == nil {
		t.Fatal("connect returned no client")
	}
	if _, ok := got.Projects["served"]; !ok {
		t.Errorf("config came from somewhere other than the serving core: %+v", got.Projects)
	}
	if len(agentOptions) == 0 {
		t.Error("no agent options fetched from the serving core")
	}
}

// TestConnectFallsBackWhenNothingIsServing covers the other branch: no
// serve, and bare `moomux` has to keep working as its own core. A socket
// path left behind by a dead serve must also refuse rather than hang, which
// is why the probe is a real call and not a stat.
func TestConnectFallsBackWhenNothingIsServing(t *testing.T) {
	dir, err := os.MkdirTemp("", "mx")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	t.Run("no socket at all", func(t *testing.T) {
		if _, _, _, err := connect(filepath.Join(dir, "absent")); err == nil {
			t.Fatal("connect succeeded with nothing listening; run() would attach to a core that isn't there")
		}
	})

	t.Run("stale socket file from a dead serve", func(t *testing.T) {
		stale := filepath.Join(dir, "stale")
		if err := os.WriteFile(stale, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := connect(stale); err == nil {
			t.Fatal("connect succeeded against a leftover socket file")
		}
	})
}

// TestWaitForCoreOutlastsARestart: after `u` restarts the brew-services
// core, the relaunched TUI's connect probe used to race the new serve's
// startup, lose, and fall back to running a second core beside it.
func TestWaitForCoreOutlastsARestart(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfg := &config.Config{}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	store := &session.Store{Path: filepath.Join(dir, "sessions.json")}
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	a := &app.App{Store: store, Cfg: cfg, CfgPath: cfgPath, Tmux: &tmux.Client{Runner: stubTmuxRunner{}}}

	sockDir, err := os.MkdirTemp("", "mx")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sock := filepath.Join(sockDir, "s")

	// The restarted core comes up a moment after the relaunch begins.
	go func() {
		time.Sleep(500 * time.Millisecond)
		ln, err := ipc.Listen(sock)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { ln.Close() })
		srv := &ipc.Server{Backend: a, Config: a.ConfigSnapshot, AgentOptions: a.AgentOptions}
		go srv.Serve(ln)
	}()

	waitForCore(sock, 10*time.Second)
	if _, _, _, err := connect(sock); err != nil {
		t.Fatalf("relaunch would not attach to the restarted core: %v", err)
	}
}

func TestAgentUsageNeedsStart(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "usage.json")
	found := func(string) (string, error) { return "/bin/x", nil }
	notFound := func(bin string) func(string) (string, error) {
		return func(b string) (string, error) {
			if b == bin {
				return "", exec.ErrNotFound
			}
			return "/bin/" + b, nil
		}
	}
	present := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(present, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	noMarker := filepath.Join(t.TempDir(), "agent-usage-started")
	elsewhere := func(b string) (string, error) {
		if b == "agent-usage" {
			return "/usr/local/bin/agent-usage", nil
		}
		return "/bin/" + b, nil
	}
	for _, tc := range []struct {
		name, goos   string
		systemd      bool
		path, marker string
		lookPath     func(string) (string, error)
		want         bool
	}{
		{"mac, installed, never ran", "darwin", false, missing, noMarker, found, true},
		{"linux, installed, never ran", "linux", true, missing, noMarker, found, true},
		{"linux without systemd (WSL default)", "linux", false, missing, noMarker, found, false},
		{"agent-usage not from this Homebrew", "linux", true, missing, noMarker, elsewhere, false},
		{"windows", "windows", true, missing, noMarker, found, false},
		{"already writing", "darwin", false, present, noMarker, found, false},
		{"started once before (user may have stopped it)", "darwin", false, missing, present, found, false},
		{"agent-usage not installed", "darwin", false, missing, noMarker, notFound("agent-usage"), false},
		{"no brew", "darwin", false, missing, noMarker, notFound("brew"), false},
	} {
		if got := agentUsageNeedsStart(tc.goos, tc.systemd, tc.path, tc.marker, tc.lookPath); got != tc.want {
			t.Errorf("%s: agentUsageNeedsStart = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsSystemdService(t *testing.T) {
	for _, tc := range []struct {
		invocationID, parent string
		want                 bool
	}{
		{"abc", "systemd", true},
		// GNOME Terminal is a user unit, so its shells inherit INVOCATION_ID.
		{"abc", "bash", false},
		{"", "systemd", false},
	} {
		if got := isSystemdService(tc.invocationID, tc.parent); got != tc.want {
			t.Errorf("isSystemdService(%q, %q) = %v, want %v", tc.invocationID, tc.parent, got, tc.want)
		}
	}
}

// brew services runs the core from a launchd plist whose PATH holds only
// /opt/homebrew and the system dirs, so an agent in ~/.local/bin was "not
// found" until the core took the login shell's PATH there too.
func TestNeedsLoginShellPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		systemd bool
		goos    string
		ppid    int
		want    bool
	}{
		{"systemd unit", true, "linux", 1234, true},
		{"launchd service", false, "darwin", 1, true},
		{"terminal on macOS", false, "darwin", 4321, false},
		{"terminal on Linux", false, "linux", 4321, false},
		// Linux init adopts orphans too; only systemd's own check counts there.
		{"orphan on Linux", false, "linux", 1, false},
	} {
		if got := needsLoginShellPath(tc.systemd, tc.goos, tc.ppid); got != tc.want {
			t.Errorf("%s: needsLoginShellPath = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSpawnAndTagRejectPositionalArgs(t *testing.T) {
	for name, err := range map[string]error{
		"spawn": runSpawn([]string{"-project", "p", "stray", "-prompt", "x"}),
		"tag":   runTag([]string{"https://example.test/pr/1"}),
	} {
		if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
			t.Errorf("%s: err = %v, want unexpected argument", name, err)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	if err := unknownCommand(nil); err != nil {
		t.Errorf("no args: %v", err)
	}
	if err := unknownCommand([]string{"version"}); err == nil {
		t.Error("`moomux version` must not fall through to the TUI")
	}
}

func TestResolveVersionKeepsInjectedVersion(t *testing.T) {
	if got := resolveVersion("1.2.3"); got != "1.2.3" {
		t.Errorf("got %q", got)
	}
	// Under `go test` Main.Version is empty or "(devel)": stays "dev".
	if got := resolveVersion("dev"); got != "dev" {
		t.Errorf("got %q", got)
	}
}

func TestParseSpawnMapsFormFields(t *testing.T) {
	sa, err := parseSpawn([]string{"-project", "p", "-base", "release/x", "-pr", "https://example.test/pr/1", "-prompt", "go"})
	if err != nil {
		t.Fatal(err)
	}
	r := sa.req
	if r.BaseBranch != "release/x" || r.PR != "https://example.test/pr/1" || r.OpenTerminal || !r.AutoSubmit {
		t.Errorf("req = %+v", r)
	}
	if _, err := parseSpawn([]string{"-project", "p", "-background"}); err != nil {
		t.Errorf("-background must parse: %v", err)
	}
}

// An agent tends to put the ticket in -name; the badge and tab title already
// show it. Peers address each other by the exact name, so those are kept.
func TestParseSpawnDropsTicketFromName(t *testing.T) {
	link := "https://linear.app/acme/issue/ENG-9025"
	base := []string{"-project", "p", "-name", "eng-9025-curry-up"}
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"-ticket", link}, "curry-up"},
		{[]string{"-prompt", "Pick up " + link}, "curry-up"},
		{[]string{"-ticket", link, "-peers", "eng-9025-api", "-contract", "plan.md"}, "eng-9025-curry-up"},
		{nil, "eng-9025-curry-up"},
	}
	for _, c := range cases {
		sa, err := parseSpawn(append(slices.Clone(base), c.args...))
		if err != nil {
			t.Fatal(err)
		}
		if sa.req.Name != c.want {
			t.Errorf("parseSpawn(%q) name = %q, want %q", c.args, sa.req.Name, c.want)
		}
	}
}

func TestParkNoticeIsNotPastTense(t *testing.T) {
	if got := parkNotice("x"); strings.HasPrefix(got, "parked") {
		t.Errorf("parkNotice = %q: the worker has not finished", got)
	}
}

func TestOpenCodeActivityAcrossSchemas(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("OPENCODE_DB", "")
	dir := filepath.Join(xdg, "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "opencode.db")
	const schema = `CREATE TABLE session(directory TEXT, time_updated INTEGER);
 CREATE TABLE session_v2(directory TEXT, time_updated INTEGER);
 INSERT INTO session VALUES('/wt/old',1);
 INSERT INTO session_v2 VALUES('/wt/new',2),('/wt/new',3);`
	if out, err := exec.Command("sqlite3", db, schema).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var rows []string
	for _, w := range buildWatcher(home).(*watcher.MultiWatcher).Watchers {
		if sq, ok := w.(*watcher.SQLiteWatcher); ok && sq.DB == db {
			out, err := exec.Command("sqlite3", db, sq.Query).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			rows = append(rows, strings.Fields(string(out))...)
		}
	}
	if !slices.Contains(rows, "/wt/new|3") || !slices.Contains(rows, "/wt/old|1") {
		t.Fatalf("activity rows = %v", rows)
	}
}

func TestRecordAgentUsageStartCreatesConfigDir(t *testing.T) {
	// A fresh install: no ~/.config/moomux yet.
	marker := filepath.Join(t.TempDir(), "config", "moomux", "agent-usage-started")
	if err := recordAgentUsageStart(marker); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("marker not written: %v", err)
	}
}

func TestIsDebianInstall(t *testing.T) {
	dpkg := t.TempDir()
	empty := t.TempDir()
	multiArch := t.TempDir()
	for dir, name := range map[string]string{dpkg: "moomux.list", multiArch: "moomux:arm64.list"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, goos, exe, dpkg string
		want                  bool
	}{
		{"packaged", "linux", "/usr/bin/moomux", dpkg, true},
		{"Multi-Arch list name", "linux", "/usr/bin/moomux", multiArch, true},
		{"copied into /usr/bin by hand", "linux", "/usr/bin/moomux", empty, false},
		{"elsewhere on PATH", "linux", "/home/linuxbrew/.linuxbrew/bin/moomux", dpkg, false},
		{"macOS", "darwin", "/usr/bin/moomux", dpkg, false},
	} {
		if got := isDebianInstall(tc.goos, tc.exe, tc.dpkg); got != tc.want {
			t.Errorf("%s: isDebianInstall = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLoginShellPath(t *testing.T) {
	shell := filepath.Join(t.TempDir(), "fakeshell")
	// Stands in for `$SHELL -lic CMD`: startup files print a banner and
	// extend PATH before CMD runs.
	if err := os.WriteFile(shell, []byte(
		"#!/bin/sh\necho 'Welcome!'\nPATH=/from/rc:$PATH\neval \"$2\"\necho trailing\n",
	), 0o700); err != nil {
		t.Fatal(err)
	}
	got := loginShellPath(nil, shell)
	if !strings.HasPrefix(got, "/from/rc:") || strings.Contains(got, "\n") {
		t.Fatalf("loginShellPath = %q, want the shell's PATH", got)
	}
	// Under systemd the shell runs inside a scope command line.
	dir := t.TempDir()
	scope, log := filepath.Join(dir, "scope"), filepath.Join(dir, "log")
	if err := os.WriteFile(scope, []byte("#!/bin/sh\necho \"$*\" > \""+log+"\"\nshift\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := loginShellPath([]string{scope, "--user"}, shell); !strings.HasPrefix(got, "/from/rc:") {
		t.Fatalf("through the scope: %q", got)
	}
	if b, _ := os.ReadFile(log); !strings.HasPrefix(string(b), "--user "+shell+" -lic ") {
		t.Fatalf("scope ran %q, want the shell inside it", b)
	}
	if got := loginShellPath(nil, ""); got != "" {
		t.Fatalf("no shell: %q", got)
	}
	if got := loginShellPath(nil, filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Fatalf("missing shell: %q", got)
	}
}

// A hung user bus must not hold up the core forever.
func TestScopeWorksTimesOut(t *testing.T) {
	hang := filepath.Join(t.TempDir(), "hang")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if scopeWorks([]string{hang}, 200*time.Millisecond) {
		t.Fatal("a hung scope counted as working")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("probe took %v", d)
	}
	if !scopeWorks([]string{"env"}, 5*time.Second) {
		t.Fatal("a working scope was rejected")
	}
}

func TestUpdateStepsFor(t *testing.T) {
	dpkg := t.TempDir()
	if err := os.WriteFile(filepath.Join(dpkg, "moomux.list"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, goos, exe, want string
	}{
		{".deb", "linux", "/usr/bin/moomux", tui.DebUpdateSteps(runtime.GOARCH)},
		{"Homebrew on macOS", "darwin", "/opt/homebrew/Cellar/moomux/0.6.110/bin/moomux", ""},
		{"Homebrew on Linux", "linux", "/home/linuxbrew/.linuxbrew/Cellar/moomux/0.6.110/bin/moomux", ""},
		{"go install", "linux", "/home/u/go/bin/moomux", tui.SourceUpdateSteps},
		{"make install", "darwin", "/Users/u/.local/bin/moomux", tui.SourceUpdateSteps},
	} {
		if got := updateStepsFor(tc.goos, tc.exe, dpkg); got != tc.want {
			t.Errorf("%s: updateStepsFor = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// `moomux tag -ticket=` clears the ticket: a flag that was passed wins even
// when empty, and only one left out keeps the session's value.
func TestTagsFromFlags(t *testing.T) {
	cur := session.Session{Ticket: "T-1", PR: "https://example.test/pr/1"}
	for _, tc := range []struct {
		args       []string
		ticket, pr string
		ok         bool
	}{
		{nil, "T-1", "https://example.test/pr/1", false},
		{[]string{"-ticket", ""}, "", "https://example.test/pr/1", true},
		{[]string{"-pr", ""}, "T-1", "", true},
		{[]string{"-ticket", "T-2"}, "T-2", "https://example.test/pr/1", true},
		{[]string{"-ticket", "", "-pr", ""}, "", "", true},
	} {
		fs := flag.NewFlagSet("tag", flag.ContinueOnError)
		fs.String("ticket", "", "")
		fs.String("pr", "", "")
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		ticket, pr, ok := tagsFromFlags(fs, cur)
		if ticket != tc.ticket || pr != tc.pr || ok != tc.ok {
			t.Errorf("%q: got (%q, %q, %v), want (%q, %q, %v)", tc.args, ticket, pr, ok, tc.ticket, tc.pr, tc.ok)
		}
	}
}
