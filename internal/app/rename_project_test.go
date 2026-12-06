package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/session"
)

// A rename moves the project's config, sessions, order slot and scripts,
// and leaves every session's ID, worktree, branch and tmux name alone, so
// a live session keeps running and nothing is orphaned.
func TestRenameProjectMovesEverythingThatNamesIt(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Repo: "/repo", Emoji: "🌱"}, "other": {Repo: "/other"},
	})
	a.Cfg.Order = []string{"other", "demo"}
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	live := session.Session{ID: "demo:a", Project: "demo", Name: "a", Branch: "a",
		WorktreePath: "/wt/demo/a", TmuxSession: "moomux-a-1234", Archived: true}
	_ = a.Store.Put(live)
	_ = a.Store.Put(session.Session{ID: "other:b", Project: "other", Name: "b"})
	home, _ := os.UserHomeDir()
	scripts := filepath.Join(home, ".config", "moomux", "userscripts")
	if err := a.WriteUserscript("demo", "worktree-create", "seed.sh", []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}

	if err := a.RenameProject("demo", "renamed"); err != nil {
		t.Fatal(err)
	}
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Cfg.Projects["demo"]; ok || a.Cfg.Projects["renamed"].Emoji != "🌱" {
		t.Fatalf("projects = %+v", a.Cfg.Projects)
	}
	if !slices.Equal(a.Cfg.Order, []string{"other", "renamed"}) {
		t.Fatalf("order = %v", a.Cfg.Order)
	}
	got, ok := a.Store.Get("demo:a")
	want := live
	want.Project = "renamed"
	if !ok || got != want {
		t.Fatalf("session = %+v, want %+v", got, want)
	}
	if other, _ := a.Store.Get("other:b"); other.Project != "other" {
		t.Fatalf("other project's session changed: %+v", other)
	}
	if _, err := os.Stat(filepath.Join(scripts, "renamed", "worktree-create", "seed.sh")); err != nil {
		t.Fatalf("scripts did not move: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scripts, "demo")); !os.IsNotExist(err) {
		t.Fatalf("old scripts dir still there: %v", err)
	}
}

func TestRenameProjectRefusals(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{"demo": {Repo: "/repo"}, "taken": {Repo: "/t"}})
	for _, tc := range []struct{ from, to, want string }{
		{"demo", "taken", "already exists"},
		{"nope", "fresh", "unknown project"},
		{"demo", "../escape", "must start with"},
		{"demo", "has space", "must start with"},
		{"demo", "worktree-create", "reserved"},
	} {
		if err := a.RenameProject(tc.from, tc.to); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("RenameProject(%q, %q) = %v, want %q", tc.from, tc.to, err, tc.want)
		}
	}
	if !a.reserveSessionID("demo:busy") {
		t.Fatal("reserve")
	}
	if err := a.RenameProject("demo", "fresh"); err == nil || !strings.Contains(err.Error(), "being created") {
		t.Fatalf("rename during a create = %v", err)
	}
	a.releaseSessionID("demo:busy")
	if _, ok := a.Cfg.Projects["demo"]; !ok {
		t.Fatal("a refused rename changed the config")
	}
}

// A scripts folder already under the new name must not be merged into or
// overwritten; the rename stops before touching config or sessions.
func TestRenameProjectRefusesExistingScriptsForNewName(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{"demo": {Repo: "/repo"}})
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})
	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(filepath.Join(home, ".config", "moomux", "userscripts", "fresh", "worktree-create"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameProject("demo", "fresh"); err == nil {
		t.Fatal("expected a refusal")
	}
	if s, _ := a.Store.Get("demo:a"); s.Project != "demo" {
		t.Fatalf("session moved: %+v", s)
	}
	if _, ok := a.Cfg.Projects["demo"]; !ok {
		t.Fatal("config changed")
	}
}

func TestUserscriptsNeedAConfiguredProject(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{"demo": {Repo: "/repo"}})
	if err := a.WriteUserscript("ghost", "worktree-create", "x.sh", nil); err == nil {
		t.Fatal("wrote a script for an unknown project")
	}
	if err := a.WriteUserscript("", "worktree-create", "x.sh", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := a.WriteUserscript("demo", "worktree-delete", "y.sh", []byte("y")); err != nil {
		t.Fatal(err)
	}
	list, err := a.Userscripts("demo")
	if err != nil || len(list) != 2 || list[0].Project != "" || list[1].Project != "demo" {
		t.Fatalf("list = %+v, %v", list, err)
	}
}
