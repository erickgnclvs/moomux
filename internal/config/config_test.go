package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestExpandHome(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got := ExpandHome("~/repo"); got != filepath.Join(home, "repo") {
		t.Fatalf("got %q", got)
	}
	if got := ExpandHome("/abs/path"); got != "/abs/path" {
		t.Fatalf("got %q", got)
	}
	if got := ExpandHome("~"); got != home {
		t.Fatalf("got %q", got)
	}
	// "~foo" names another user's home in shell syntax; it must not be
	// resolved against the current user's home.
	if got := ExpandHome("~foo/repo"); got != "~foo/repo" {
		t.Fatalf("got %q", got)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadValidConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, `
[projects.storefront]
repo          = "~/Development/storefront"
branch_prefix = "erickgoncalves"
base_branch   = "main"

[projects.other]
repo        = "~/Development/other"
base_branch = "main"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Projects) != 2 {
		t.Fatalf("want 2 projects, got %d", len(cfg.Projects))
	}
	p := cfg.Projects["storefront"]
	if p.BranchPrefix != "erickgoncalves" {
		t.Fatalf("BranchPrefix = %q", p.BranchPrefix)
	}
	if p.BaseBranch != "main" {
		t.Fatalf("BaseBranch = %q", p.BaseBranch)
	}
}

func TestLoadExpandsHome(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, `
[projects.x]
repo        = "~/foo"
base_branch = "main"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Projects["x"].Repo; got == "~/foo" {
		t.Fatalf("expected ~ expanded, got %q", got)
	}
}

func TestLoadMissingFileReturnsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.toml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if cfg == nil || cfg.Projects == nil {
		t.Fatalf("expected non-nil config with empty projects")
	}
	if len(cfg.Projects) != 0 {
		t.Fatalf("expected empty projects, got %d", len(cfg.Projects))
	}
}

// TestAutoSubmitDefaultsOnAndKeepsExplicitOff guards both halves of the
// default: an unset key loads as on, and a saved off survives a reload
// rather than being dropped and read back as on.
func TestAutoSubmitDefaultsOnAndKeepsExplicitOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoSubmitDefault {
		t.Fatal("AutoSubmitDefault should start on")
	}
	cfg.AutoSubmitDefault = false
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.AutoSubmitDefault {
		t.Fatal("explicit off was lost on reload")
	}
}

func TestSaveRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.toml")
	cfg := &Config{Projects: map[string]Project{
		"a": {Repo: "/tmp/a", BaseBranch: "main"},
	}}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Projects["a"].Repo != "/tmp/a" {
		t.Fatalf("repo = %q", got.Projects["a"].Repo)
	}
}

func TestSaveFailureKeepsExistingConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.toml")
	cfg := &Config{Projects: map[string]Project{
		"a": {Repo: "/tmp/a", BaseBranch: "main"},
	}}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}

	// A write that can't complete (read-only dir) must leave the previous
	// config intact rather than truncating it.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	cfg.Projects["b"] = Project{Repo: "/tmp/b"}
	if err := Save(path, cfg); err == nil {
		t.Fatal("expected save to fail in read-only dir")
	}

	_ = os.Chmod(dir, 0o755)
	got, err := Load(path)
	if err != nil {
		t.Fatalf("previous config was corrupted: %v", err)
	}
	if got.Projects["a"].Repo != "/tmp/a" {
		t.Fatalf("previous config lost: %+v", got.Projects)
	}
}

// TestConcurrentSavesDoNotRaceOnTempFile mirrors the session store's test:
// multiple moomux processes can Save the same config.toml around the same
// time. A shared fixed ".tmp" name lets one process's rename steal or
// delete another's in-flight temp file; a per-invocation temp file must not.
func TestConcurrentSavesDoNotRaceOnTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	const writers = 8
	const rounds = 20
	var wg sync.WaitGroup
	errCh := make(chan error, writers*rounds)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				name := fmt.Sprintf("p-w%d-r%d", w, r)
				cfg := &Config{Projects: map[string]Project{name: {Repo: "/tmp/" + name}}}
				if err := Save(path, cfg); err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent Save failed: %v", err)
	}
}

func TestReloadRefreshesInPlace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	cfg := &Config{Projects: map[string]Project{"a": {Repo: "/tmp/a", BaseBranch: "main"}}}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}

	// A second writer (another moomux process sharing this config.toml)
	// adds a project after cfg was loaded.
	other, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	other.Projects["b"] = Project{Repo: "/tmp/b", BaseBranch: "main"}
	if err := Save(path, other); err != nil {
		t.Fatal(err)
	}

	before := cfg // same pointer must be reused, not swapped
	if err := Reload(path, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg != before {
		t.Fatal("Reload must refresh the same *Config, not return a different one")
	}
	if _, ok := cfg.Projects["a"]; !ok {
		t.Fatal("original project a lost after reload")
	}
	if _, ok := cfg.Projects["b"]; !ok {
		t.Fatal("concurrently-added project b not picked up by reload")
	}
}

func TestAgentName(t *testing.T) {
	for in, want := range map[string]string{"": "claude", "agy": "antigravity", "codex": "codex", "opencode": "opencode"} {
		if got := AgentName(in); got != want {
			t.Fatalf("AgentName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOrderedProjectNamesUsesOrderThenAlphabetical(t *testing.T) {
	cfg := &Config{
		Projects: map[string]Project{
			"a": {}, "b": {}, "c": {},
		},
		Order: []string{"c", "a"},
	}
	got := cfg.OrderedProjectNames()
	want := []string{"c", "a", "b"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestOrderedProjectNamesDropsStaleEntries(t *testing.T) {
	cfg := &Config{
		Projects: map[string]Project{"a": {}},
		Order:    []string{"removed", "a"},
	}
	got := cfg.OrderedProjectNames()
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("got %v, want [a]", got)
	}
}

func TestLastAgentRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.toml")
	if err := Save(path, &Config{LastAgent: "codex"}); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastAgent != "codex" {
		t.Fatalf("LastAgent = %q", got.LastAgent)
	}
}

// A config.toml written before the agent moved off projects seeds LastAgent
// from the agent most projects used, and the next Save drops the old
// per-project keys.
func TestLoadMigratesLegacyProjectAgent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	legacy := "[projects.p]\nrepo = \"/tmp/p\"\nagent = \"codex\"\nmodel = \"o3\"\nprompt_agent = true\n" +
		"[projects.q]\nrepo = \"/tmp/q\"\nagent = \"codex\"\n" +
		"[projects.r]\nrepo = \"/tmp/r\"\nagent = \"agy\"\n"
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Projects["p"].Repo != "/tmp/p" {
		t.Fatalf("project not loaded: %+v", cfg.Projects)
	}
	if cfg.LastAgent != "codex" {
		t.Fatalf("LastAgent = %q, want codex (2 of 3 projects)", cfg.LastAgent)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	out, _ := os.ReadFile(path)
	if strings.Contains(string(out), "\nagent") || strings.Contains(string(out), "model") || !strings.Contains(string(out), `last_agent = "codex"`) {
		t.Fatalf("legacy keys survived Save:\n%s", out)
	}
}

// An explicit last_agent wins over the legacy per-project keys, and a tie
// between them breaks by name.
func TestMigrateLastAgent(t *testing.T) {
	cfg := &Config{LastAgent: "opencode", Projects: map[string]Project{"p": {Agent: "codex"}}}
	migrateLastAgent(cfg)
	if cfg.LastAgent != "opencode" {
		t.Fatalf("LastAgent = %q, want opencode kept", cfg.LastAgent)
	}
	cfg = &Config{Projects: map[string]Project{"p": {Agent: "codex"}, "q": {Agent: "claude"}, "r": {}}}
	migrateLastAgent(cfg)
	if cfg.LastAgent != "claude" {
		t.Fatalf("LastAgent = %q, want claude (tie broken by name)", cfg.LastAgent)
	}
}

func TestCloneCopiesFolders(t *testing.T) {
	cfg := Config{
		Projects: map[string]Project{"demo": {Repo: "/repo"}},
		Folders:  map[string]FolderMeta{"auth": {Order: 1}},
	}

	clone := cfg.Clone()
	clone.Folders["auth"] = FolderMeta{Collapsed: true, Order: 1}
	clone.Folders["new"] = FolderMeta{Order: 2}

	// A shallow Clone leaves every copy sharing one folder map, so App's
	// live config and each front end's snapshot would write over each other
	// (and race, since the TUI reads its own copy unlocked).
	if cfg.Folders["auth"].Collapsed {
		t.Fatal("writing to the clone's folder map mutated the original — Folders is aliased, not cloned")
	}
	if _, ok := cfg.Folders["new"]; ok {
		t.Fatal("adding to the clone's folder map added to the original")
	}
}

func TestProjectCodexNoDaemonPersistence(t *testing.T) {
	for _, tc := range []struct {
		name string
		want *bool
	}{
		{name: "default"},
		{name: "enabled", want: new(true)},
		{name: "disabled", want: new(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Projects: map[string]Project{"demo": {Repo: "/repo", CodexNoDaemon: tc.want}}}
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := Save(path, &cfg); err != nil {
				t.Fatal(err)
			}
			loaded, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			project := loaded.Projects["demo"]
			if (project.CodexNoDaemon == nil) != (tc.want == nil) || (tc.want != nil && *project.CodexNoDaemon != *tc.want) {
				t.Fatalf("TOML round trip for %s changed the setting", tc.name)
			}
			data, err := json.Marshal(project)
			if err != nil {
				t.Fatal(err)
			}
			var wire map[string]json.RawMessage
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			want, _ := json.Marshal(tc.want)
			if got := wire["codex_no_daemon"]; string(got) != string(want) {
				t.Fatalf("wire value = %q, want %s", got, want)
			}
			if project.CodexNoDaemon != nil {
				clone := loaded.Clone()
				*clone.Projects["demo"].CodexNoDaemon = !*tc.want
				if *project.CodexNoDaemon != *tc.want {
					t.Fatal("editing the snapshot changed the original Codex setting")
				}
			}
		})
	}
}

// oldFoldersTOML is a config written by a pre-global-folders binary: the
// folder tables hang off each project, "auth" exists in both (collapsed in
// one only), and there is no top-level [folders].
const oldFoldersTOML = `
[projects.alpha]
repo = "/tmp/alpha"

[projects.alpha.folders.auth]
collapsed = true

[projects.alpha.folders.ui]

[projects.beta]
repo = "/tmp/beta"

[projects.beta.folders.auth]
collapsed = false

[projects.beta.folders.infra]
collapsed = true
`

func TestLoadMigratesPerProjectFolders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, oldFoldersTOML)

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	// Projects walk in sorted name order, each project's folders likewise,
	// numbering 1..N on first sight: alpha/auth, alpha/ui, then beta/infra
	// (beta/auth is the merge, and keeps the position it already has).
	want := map[string]FolderMeta{
		"auth":  {Collapsed: false, Order: 1},
		"ui":    {Collapsed: false, Order: 2},
		"infra": {Collapsed: true, Order: 3},
	}
	if len(cfg.Folders) != len(want) {
		t.Fatalf("folders = %+v, want %+v", cfg.Folders, want)
	}
	for name, w := range want {
		if got := cfg.Folders[name]; got != w {
			t.Errorf("folder %q = %+v, want %+v", name, got, w)
		}
	}
	// Collapsed merges as AND: alpha collapsed "auth", beta did not, so the
	// merged folder is open — hiding sessions the user never hid is the
	// failure this avoids.
	if cfg.Folders["auth"].Collapsed {
		t.Error("auth collapsed: AND-merge should leave it open when one contributing project had it open")
	}
	for name, p := range cfg.Projects {
		if p.Folders != nil {
			t.Errorf("project %q still carries folders after Load: %+v", name, p.Folders)
		}
	}
}

func TestMigrationOrderIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, oldFoldersTOML)

	// Go randomizes map iteration, so a migration that walked cfg.Projects
	// directly would hand different folders different positions on every
	// run — and two moomux processes reading one config.toml would disagree
	// about the folder order.
	first, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		again, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range first.Folders {
			if got := again.Folders[name]; got != want {
				t.Fatalf("run %d: folder %q = %+v, want %+v", i, name, got, want)
			}
		}
	}
}

func TestLoadLeavesMigratedConfigAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, `
[projects.alpha]
repo = "/tmp/alpha"

[folders.auth]
collapsed = true
order = 7

# A stale per-project table, e.g. written by an old binary run after the
# migration. The top-level table is authoritative once it exists, so this
# must neither merge in nor renumber anything.
[projects.alpha.folders.ghost]
collapsed = true
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Folders) != 1 {
		t.Fatalf("folders = %+v, want just auth", cfg.Folders)
	}
	if got := cfg.Folders["auth"]; got != (FolderMeta{Collapsed: true, Order: 7}) {
		t.Fatalf("auth = %+v, want {true 7}", got)
	}
	if cfg.Projects["alpha"].Folders != nil {
		t.Fatal("per-project folders must be cleared on read even when no migration ran")
	}

	// No migration means no backup to spend: Save must not write one.
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".pre-folders"); !os.IsNotExist(err) {
		t.Fatal("backup written for a config that was already migrated")
	}
}

func TestLoadWritesNoFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, oldFoldersTOML)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	// Load is a pure read — it runs at every process start and before every
	// mutation, so anything it wrote (a backup, a rewritten config) would
	// fire for processes that never change a thing.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.toml" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("Load touched the directory: %v", names)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("Load rewrote config.toml")
	}
}

func TestSaveWritesPreFoldersBackupOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, oldFoldersTOML)
	bak := path + ".pre-folders"

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(bak)
	if err != nil {
		t.Fatalf("no backup beside the first post-migration save: %v", err)
	}
	if string(got) != oldFoldersTOML {
		t.Fatalf("backup is not the pre-migration file:\n%s", got)
	}
	// The merge is irreversible from here: the saved config no longer
	// carries the per-project tables.
	if reread, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(reread), "[projects.alpha.folders") {
		t.Fatal("saved config still carries per-project folder tables")
	}

	// cfg still holds the stashed bytes, so every later Save would rewrite
	// the backup — by which time the pre-migration state it was protecting
	// is long gone and the backup would be a copy of the migrated config.
	writeFile(t, bak, "sentinel: do not overwrite\n")
	cfg.Folders["extra"] = FolderMeta{Order: 9}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(bak); err != nil {
		t.Fatal(err)
	} else if string(got) != "sentinel: do not overwrite\n" {
		t.Fatalf("second Save overwrote the backup: %q", got)
	}
}

// SetModelExcluded must not edit the map it replaces: App restores the old
// value when a save fails, and a Config copy may share that map.
func TestSetModelExcludedLeavesOldMap(t *testing.T) {
	c := &Config{ExcludedModels: map[string][]string{"claude": {"a"}, "codex": {"x"}}}
	prev := c.ExcludedModels
	c.SetModelExcluded("claude", "b", true)
	if !c.ModelExcluded("claude", "a") || !c.ModelExcluded("claude", "b") || !c.ModelExcluded("codex", "x") {
		t.Fatalf("after hide: %v", c.ExcludedModels)
	}
	if len(prev["claude"]) != 1 {
		t.Fatalf("old map changed: %v", prev)
	}
	c.SetModelExcluded("claude", "a", false)
	c.SetModelExcluded("claude", "b", false)
	if _, ok := c.ExcludedModels["claude"]; ok {
		t.Fatalf("empty agent entry kept: %v", c.ExcludedModels)
	}
}

// An older binary saving must not erase settings a newer one added: unknown
// top-level keys and unknown keys inside a [projects.x] table both survive.
func TestSaveKeepsUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	src := `future_setting = "keep me"
theme = "old"

[future_table]
a = 1

[projects.demo]
repo = "/repo"
future_project_key = true
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Theme = "new"
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if _, err := toml.DecodeFile(path, &got); err != nil {
		t.Fatal(err)
	}
	if got["future_setting"] != "keep me" || got["theme"] != "new" {
		t.Fatalf("top level = %v", got)
	}
	if tbl, _ := got["future_table"].(map[string]any); tbl["a"] != int64(1) {
		t.Fatalf("future_table = %v", got["future_table"])
	}
	proj := got["projects"].(map[string]any)["demo"].(map[string]any)
	if proj["future_project_key"] != true || proj["repo"] != "/repo" {
		t.Fatalf("project = %v", proj)
	}
}

// A key this build knows but cleared (omitempty) is not "unknown": it must
// stay gone instead of being resurrected from the old file.
func TestSaveDoesNotResurrectClearedKnownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("tailnet_listen = true\n\n[projects.demo]\nrepo = \"/r\"\nemoji = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.TailnetListen = false
	p := cfg.Projects["demo"]
	p.Emoji = ""
	cfg.Projects["demo"] = p
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "tailnet_listen") || strings.Contains(string(data), "emoji") {
		t.Fatalf("cleared keys came back:\n%s", data)
	}
}

func TestSaveFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "moomux", "config.toml")
	if err := Save(path, &Config{Projects: map[string]Project{}}); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml mode = %v, want 0600", fi.Mode().Perm())
	}
}
