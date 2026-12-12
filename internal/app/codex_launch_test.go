package app

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/session"
)

func TestProjectCodexNoDaemonCreatesAndRevives(t *testing.T) {
	for _, tc := range []struct {
		name, help string
		optIn      bool
		wantFlag   bool
	}{
		{name: "opted in", help: "      --no-daemon", optIn: true, wantFlag: true},
		{name: "default", help: "      --no-daemon"},
		{name: "older CLI", help: "      --help", optIn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			a, _, tm := newTestApp(t, map[string]config.Project{"demo": {Kind: "plain", Repo: cwd}})
			writeCodexTestHelp(t, tc.help)
			if tc.optIn {
				setTestProjectCodexNoDaemon(t, a)
			}
			// Existing project editors never send this core-only option.
			if err := a.UpdateProject("demo", config.Project{Repo: cwd, Emoji: "X"}); err != nil {
				t.Fatal(err)
			}
			tmuxName := TmuxSessionName("demo:feat", "feat")
			tm.out["list-panes -t ="+tmuxName+":^ -F #{pane_id}"] = "%0\n"
			s, hint, err := a.CreateSession(session.CreateRequest{
				Project: "demo", Name: "feat", Agent: "codex", OpenTerminal: true, Dangerous: boolPtr(true), Model: "example", Thinking: "high",
			})
			if err != nil {
				t.Fatal(err)
			}
			prefix := "codex"
			if tc.wantFlag {
				prefix += " --no-daemon"
			}
			want := prefix + ` --yolo --model example -c 'model_reasoning_effort="high"'`
			if !slices.ContainsFunc(tm.calls, func(args []string) bool { return slices.Contains(args, want) }) {
				t.Fatalf("create did not launch %q; calls = %v", want, tm.calls)
			}
			if got := strings.Contains(hint, "--no-daemon"); got != (tc.optIn && !tc.wantFlag) {
				t.Fatalf("unsupported CLI hint = %q", hint)
			}
			if s.Conversation != nil {
				t.Fatalf("ordinary create stored a fresh reference: %+v", s.Conversation)
			}
			tm.failOn["has-session -t ="+tmuxName] = true
			if got := launchedCmd(t, a, tm, s.ID); got != prefix+" --yolo" {
				t.Fatalf("revive command = %q", got)
			}
		})
	}
}

func TestProjectCodexNoDaemonKeepsNativeWorktreeResume(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	a, tm, s := reviveFixture(t, "git", "codex")
	writeCodexTestHelp(t, "      --no-daemon")
	setTestProjectCodexNoDaemon(t, a)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	statement := fmt.Sprintf("CREATE TABLE threads (id TEXT, cwd TEXT); INSERT INTO threads VALUES ('t1', '%s');", strings.ReplaceAll(s.WorktreePath, "'", "''"))
	if out, err := exec.Command("sqlite3", filepath.Join(home, "state_5.sqlite"), statement).CombinedOutput(); err != nil {
		t.Fatalf("write history: %v: %s", err, out)
	}
	if got := launchedCmd(t, a, tm, s.ID); got != "codex --no-daemon resume --last" {
		t.Fatalf("revive command = %q", got)
	}
}

func TestUpdateProjectCodexNoDaemonAcrossClientVersions(t *testing.T) {
	cwd := t.TempDir()
	a, _, _ := newTestApp(t, map[string]config.Project{"demo": {Kind: "plain", Repo: cwd}})
	for _, tc := range []struct {
		name, option string
		want         bool
	}{
		{name: "enable", option: `, "codex_no_daemon": true`, want: true},
		{name: "older client omits key", want: true},
		{name: "null preserves preference", option: `, "codex_no_daemon": null`, want: true},
		{name: "disable", option: `, "codex_no_daemon": false`},
		{name: "older client preserves explicit false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var update config.Project
			body := fmt.Sprintf(`{"repo": %q, "emoji": "X"%s}`, cwd, tc.option)
			if err := json.Unmarshal([]byte(body), &update); err != nil {
				t.Fatal(err)
			}
			if err := a.UpdateProject("demo", update); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(a.CfgPath)
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Projects["demo"]
			if got.CodexNoDaemon == nil || *got.CodexNoDaemon != tc.want || got.Emoji != "X" {
				t.Fatalf("project update = %+v, want Codex preference %t and emoji X", got, tc.want)
			}
		})
	}
}

func writeCodexTestHelp(t *testing.T, help string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = --help ] || exit 1\nprintf '%s\\n' " + shellQuote(help) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func setTestProjectCodexNoDaemon(t *testing.T, a *App) {
	t.Helper()
	file, err := os.ReadFile(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	const project = "[projects.demo]\n"
	if !strings.Contains(string(file), project) {
		t.Fatalf("expected project in configuration: %s", file)
	}
	updated := strings.Replace(string(file), project, project+"codex_no_daemon = true\n", 1)
	if err := os.WriteFile(a.CfgPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
}
