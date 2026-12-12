// Package config loads and writes moomux's TOML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
)

// AgentOption describes one agent CLI moomux can launch: its name, and the
// model/thinking-level choices worth offering a user for it. Sourced from
// internal/app, which is the package that actually builds each agent's
// launch command — see App.AgentOptions. Lives here, not in internal/app or
// internal/tui, so both the TUI and internal/ipc (which serves it to a
// second front end, e.g. a native app) can reference the type without a
// package cycle.
type AgentOption struct {
	Name string `json:"name"`
	// Models lists global choices. OpenCodeOptions supplies project-specific IDs.
	Models []string `json:"models,omitempty"`
	// ModelNames maps a model ID in Models to the name a picker shows
	// ("Opus 5.5"). An ID with no entry shows as itself.
	ModelNames map[string]string `json:"model_names,omitempty"`
	// Thinking is the thinking/reasoning-level choices for this agent;
	// "default" always means "pass nothing".
	Thinking []string `json:"thinking,omitempty"`
	// ModelThinking, when set, gives the thinking choices per model in
	// Models, and Thinking then applies to model "default" only. A model
	// with no reasoning-effort setting maps to just "default".
	ModelThinking map[string][]string `json:"model_thinking,omitempty"`
}

type Project struct {
	Kind         string `toml:"kind,omitempty" json:"kind,omitempty"` // "git" (default) or "plain"
	Repo         string `toml:"repo" json:"repo"`
	BranchPrefix string `toml:"branch_prefix,omitempty" json:"branch_prefix,omitempty"`
	BaseBranch   string `toml:"base_branch,omitempty" json:"base_branch,omitempty"`
	// DEPRECATED: the agent is global now (Config.LastAgent). Like Folders,
	// this survives only as a migration source: Load folds it into an empty
	// LastAgent and clears it on every project, so Save never writes it
	// again. json:"-" keeps it off the wire.
	Agent string `toml:"agent,omitempty" json:"-"`
	// Dangerous, when true, runs new sessions' agent with its
	// permission-skipping flag (claude/antigravity:
	// --dangerously-skip-permissions, codex: --yolo); no-op for opencode.
	Dangerous bool `toml:"dangerous,omitempty" json:"dangerous,omitempty"`
	// CodexNoDaemon runs this project's ordinary Codex starts and revives
	// with an embedded app server. Nil uses Codex's default and lets an older
	// client omit this field when editing the rest of the project.
	CodexNoDaemon *bool `toml:"codex_no_daemon,omitempty" json:"codex_no_daemon"`
	// NoWorktree, when true on a "git" project, keeps every session in Repo
	// itself instead of giving each one its own worktree/branch — the same
	// single-folder behavior as a "plain" project, but for a real git repo.
	NoWorktree bool `toml:"no_worktree,omitempty" json:"no_worktree,omitempty"`
	// Emoji is a short, user-set glyph shown in place of the project name in
	// compact views (e.g. the all-projects session list). Empty means no
	// glyph has been chosen — callers fall back to a deterministic pick.
	Emoji string `toml:"emoji,omitempty" json:"emoji,omitempty"`
	// DEPRECATED: folders are a global namespace now (Config.Folders), not a
	// per-project one. This field survives only as the migration source: the
	// toml tag has to stay so Load can still read a pre-global config.toml,
	// and Load nils it out on every project — after Load it is nil
	// everywhere, nothing else reads or writes it, and Save never emits it
	// again. json:"-" keeps it off the wire entirely, so no client can
	// mistake an empty map here for "this project has no folders".
	Folders map[string]FolderMeta `toml:"folders,omitempty" json:"-"`
	// Collapsed hides this project's sessions in a client that lists
	// several projects as collapsible groups — the same idea as
	// FolderMeta.Collapsed, one level up. Display state, stored here
	// because it is the user's choice and should survive a restart and be
	// the same in every client, not per-window scratch state.
	//
	// The TUI has no use for it: it shows one project at a time, and
	// multi-view already drops a project to a panel rather than a group. It
	// is served for the front ends that do render projects as a tree.
	Collapsed bool `toml:"collapsed,omitempty" json:"collapsed,omitempty"`
}

// FolderMeta is one folder's display state, keyed by name in
// Config.Folders.
type FolderMeta struct {
	// Collapsed hides the folder's member sessions from the list, showing
	// only its header line.
	Collapsed bool `toml:"collapsed,omitempty" json:"collapsed,omitempty"`
	// Order is the folder's position in the FOLDER-FIRST view's top level,
	// and nowhere else. 0 means "never positioned" and sorts last, after
	// every numbered folder; ties (including all the zeroes) break by name,
	// so a snapshot is byte-stable across two builds with no state change
	// instead of riding Go's randomized map iteration.
	//
	// The project-first view does not read it: there a folder still sits
	// wherever its first member sits (sessionview.BuildRows), which is the
	// only anchor that makes sense once members span projects. Two number
	// spaces, and this is why they cannot recreate the drift that deleted
	// the previous stored folder order: that one shared Session.Order's
	// units and had to interleave with it inside a single project's rows, so
	// Store.Reorder renumbering a subset of sessions silently moved folders.
	// This one indexes a different level of the tree, never interleaves with
	// Session.Order, and is only ever written as a complete 1..N list by
	// App.ReorderFolders rather than guessed from a delta.
	Order int64 `toml:"order,omitempty" json:"order,omitempty"`
}

// FolderNameMax caps a folder name at something that still renders as a
// list row on a narrow terminal. Names are also the map key in
// Config.Folders and the value of session.Session.Folder, so this is the
// one place the limit belongs.
const FolderNameMax = 64

// CleanFolderName trims a folder name and rejects one that can't be
// rendered as a single list row: empty/whitespace-only (indistinguishable
// from "no folder", and unselectable once created), anything carrying a
// control character (a newline turns one row into two, which is a layout
// bug in every client, not just this one), or an over-long one.
//
// It lives here rather than in the TUI because the TUI is one of several
// front ends — internal/ipc reaches the same mutators over the socket, so
// trimming in a form handler protects nothing.
func CleanFolderName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("folder name required")
	}
	if len([]rune(name)) > FolderNameMax {
		return "", fmt.Errorf("folder name too long (max %d characters)", FolderNameMax)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", errors.New("folder name can't contain control characters")
		}
	}
	return name, nil
}

func (p Project) IsPlain() bool { return p.Kind == "plain" }

// ProjectEmojiPalette is the fallback set for projects that haven't chosen
// their own emoji (Project.Emoji) — picked deterministically per project
// name so the same project always gets the same glyph.
var ProjectEmojiPalette = []string{"🐙", "🦊", "🚀", "🔥", "🌊", "🍀", "⚡", "🎯", "🐝", "🦉", "🐄"}

// AgentExcluded reports whether agent is on ExcludedAgents.
func (c *Config) AgentExcluded(agent string) bool {
	return slices.Contains(c.ExcludedAgents, agent)
}

// SetAgentExcluded replaces the list so callers can roll back a failed save.
func (c *Config) SetAgentExcluded(agent string, excluded bool) {
	next := slices.DeleteFunc(slices.Clone(c.ExcludedAgents), func(name string) bool { return name == agent })
	if excluded {
		next = append(next, agent)
	}
	c.ExcludedAgents = next
}

// ModelExcluded reports whether agent's model id is on ExcludedModels.
func (c *Config) ModelExcluded(agent, id string) bool {
	return slices.Contains(c.ExcludedModels[agent], id)
}

// SetModelExcluded adds agent's model id to ExcludedModels or removes it.
// It builds a new map rather than editing the old one, so a caller that kept
// the previous value can restore it, and a copy of this Config that shares
// the map is left alone.
func (c *Config) SetModelExcluded(agent, id string, excluded bool) {
	next := map[string][]string{}
	for a, ids := range c.ExcludedModels {
		if a != agent {
			next[a] = ids
		}
	}
	ids := slices.DeleteFunc(slices.Clone(c.ExcludedModels[agent]), func(s string) bool { return s == id })
	if excluded {
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		next[agent] = ids
	}
	c.ExcludedModels = next
}

// ProjectEmoji returns project's configured emoji, falling back to a
// deterministic pick from ProjectEmojiPalette if none is set.
func (c *Config) ProjectEmoji(project string) string {
	if e := c.Projects[project].Emoji; e != "" {
		return e
	}
	if strings.EqualFold(project, "moomux") {
		return "🐄"
	}
	var h int
	for _, r := range project {
		h = h*31 + int(r)
	}
	if h < 0 {
		h = -h
	}
	return ProjectEmojiPalette[h%len(ProjectEmojiPalette)]
}

// UsesWorktree reports whether sessions for this project should each get
// their own git worktree. False for plain projects and for git projects
// that opted out via NoWorktree — both cases run every session directly in
// p.Repo.
func (p Project) UsesWorktree() bool { return !p.IsPlain() && !p.NoWorktree }

// OrderedProjectNames returns configured project names in the user's manual
// order (c.Order), followed by any names not yet in that order (new
// projects, or configs from before manual ordering existed) sorted
// alphabetically.
func (c *Config) OrderedProjectNames() []string {
	seen := make(map[string]bool, len(c.Projects))
	out := make([]string, 0, len(c.Projects))
	for _, name := range c.Order {
		if _, ok := c.Projects[name]; ok && !seen[name] {
			out = append(out, name)
			seen[name] = true
		}
	}
	rest := make([]string, 0, len(c.Projects)-len(out))
	for name := range c.Projects {
		if !seen[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// AgentName returns the effective agent name for a stored value, defaulting
// to "claude" and resolving the "agy" alias.
func AgentName(agent string) string {
	switch agent {
	case "":
		return "claude"
	case "agy":
		return "antigravity"
	}
	return agent
}

type Config struct {
	Projects map[string]Project `toml:"projects" json:"projects"`
	// Folders is the global, flat folder namespace: display state keyed by
	// folder name, which is also the folder's id (a rename replaces the key
	// and updates every member's session.Session.Folder to match).
	// Membership itself lives on each Session, not here, so a folder that was
	// created and never filled sits here inertly until renamed or deleted (one
	// whose last member leaves is pruned by the App), and
	// one folder's members can span several projects — which is the whole
	// point, and what lets a client group by folder first and project
	// second. One flat level only: a folder cannot contain another folder.
	//
	// Migrated once out of the per-project Project.Folders maps by Load.
	Folders map[string]FolderMeta `toml:"folders,omitempty" json:"folders,omitempty"`
	// Order is the user's manual project ordering (front-to-back). Names not
	// listed here (new projects, or configs written before this existed)
	// sort alphabetically after the ordered ones.
	Order []string `toml:"order,omitempty" json:"order,omitempty"`
	// TmuxSetupAsked marks that the user has already been asked whether to
	// add moomux's recommended ~/.tmux.conf settings, so the prompt only
	// ever runs once regardless of their answer.
	TmuxSetupAsked bool `toml:"tmux_setup_asked,omitempty" json:"tmux_setup_asked,omitempty"`
	// AutoTmux, when true, relaunches moomux inside a dedicated tmux
	// session ("moomux") on startup if it isn't already running inside one.
	AutoTmux bool `toml:"auto_tmux,omitempty" json:"auto_tmux,omitempty"`
	// AutoTmuxAsked marks that the user has already been asked whether to
	// enable AutoTmux, so the prompt only ever runs once.
	AutoTmuxAsked bool `toml:"auto_tmux_asked,omitempty" json:"auto_tmux_asked,omitempty"`
	// Theme selects the color palette ("default", "terminal", "gruvbox",
	// "catppuccin"); empty (or unrecognized) means "default".
	Theme string `toml:"theme,omitempty" json:"theme,omitempty"`
	// Appearance forces which half of every theme's light/dark color pairs
	// renders ("light" or "dark"); empty means auto-detect from the terminal.
	Appearance string `toml:"appearance,omitempty" json:"appearance,omitempty"`
	// AutoSubmitDefault is the initial state of the new-session form's
	// auto-submit toggle, remembered from whatever the user last set it to.
	// On until set: Load seeds it true before decoding, so it has no
	// omitempty — an explicit false has to reach the file and the wire.
	AutoSubmitDefault bool `toml:"auto_submit_default" json:"auto_submit_default"`
	// LastAgent is the agent the most recent session was created with, and
	// the default for the next one. Global rather than per project: the
	// agent follows the user, not the repo. Empty means "claude"; read it
	// through AgentName.
	LastAgent string `toml:"last_agent,omitempty" json:"last_agent,omitempty"`
	// SortRecentFirst, when true, lists sessions most-recently-opened first
	// instead of the manual Order set by shift+↑↓. The two don't compose —
	// manual reordering is disabled while this is on, since every open would
	// otherwise undo it.
	SortRecentFirst bool `toml:"sort_recent_first,omitempty" json:"sort_recent_first,omitempty"`
	// CompactDetail, when true, trims the detail panel to the fields most
	// useful at a glance — dropping project/agent/ticket/worktree/created,
	// shrinking the cowsay art down to a one-line quip and face (or omitting
	// it entirely on narrow layouts, where the header already shows one),
	// and shortening the PR link to just its number (e.g. "#5478") — so the
	// panel stays short even when a session has both a ticket and a PR
	// attached. pr status (merged/CI state) is left alone either way.
	CompactDetail bool `toml:"compact_detail,omitempty" json:"compact_detail,omitempty"`
	// NoTerminalPane, when true, opens new tmux sessions as a single agent
	// pane instead of the default agent + shell split. Stored negated so
	// the zero value keeps the split everyone had before it existed. A
	// worktree's .moomux-panes.toml still wins.
	NoTerminalPane bool `toml:"no_terminal_pane,omitempty" json:"no_terminal_pane,omitempty"`
	// ExcludedAgents lists the agent names left out of pickers.
	ExcludedAgents []string `toml:"excluded_agents,omitempty" json:"excluded_agents,omitempty"`
	// ExcludedModels lists, per agent, the model IDs model pickers leave
	// out. A model named elsewhere (`moomux spawn -model`) still runs.
	ExcludedModels map[string][]string `toml:"excluded_models,omitempty" json:"excluded_models,omitempty"`
	// TailnetListen, when true, makes `moomux serve` bind a second listener
	// on this machine's Tailscale address (ipc.TailnetPort) alongside the
	// unix socket, so a phone on the same tailnet reaches the same core.
	// Off by default, and never settable from the tailnet: turning it on
	// exposes CreateSession — which runs userscripts and can launch an
	// agent with its permission-skipping flag — to the tailnet, so it is a
	// decision made at the machine, in config.toml or by Pair, which is
	// served on the unix socket only (`moomux pair`, the Mac app).
	// It also widens *local* access: a connection from this machine to its
	// own tailnet address whois's as the node owner, so any local account
	// gets what the socket's 0600 mode gates. Fine for a single-user Mac.
	TailnetListen bool `toml:"tailnet_listen,omitempty" json:"tailnet_listen,omitempty"`
	// preFolders is the raw config.toml as it was on disk when Load's
	// per-project folder migration fired, and is empty otherwise. Save
	// writes it once to <path>.pre-folders (see Save for why the backup
	// can't be taken in Load). Unexported deliberately: both BurntSushi/toml
	// and encoding/json skip unexported fields, so it never reaches the file
	// or the wire, while still riding the value copy in Clone and surviving
	// Reload's *cfg = *fresh.
	preFolders []byte
}

// Clone copies c deeply enough that the copy shares no mutable state with
// the original — ConfigSnapshot hands the result to other goroutines, so a
// map left aliased here is a data race there. That is every map and slice
// field: Projects, Order, and Folders (cloning only the Config would leave
// every copy sharing one folder map with App.Cfg's).
//
// Load clears the legacy per-project Folders map. Copy each project's
// optional Codex setting so a snapshot can edit it independently.
func (c Config) Clone() Config {
	c.Projects = maps.Clone(c.Projects)
	for name, project := range c.Projects {
		if project.CodexNoDaemon != nil {
			project.CodexNoDaemon = new(*project.CodexNoDaemon)
			c.Projects[name] = project
		}
	}
	c.Order = slices.Clone(c.Order)
	c.Folders = maps.Clone(c.Folders)
	c.ExcludedAgents = slices.Clone(c.ExcludedAgents)
	return c
}

func Load(path string) (*Config, error) {
	cfg := &Config{Projects: map[string]Project{}, AutoSubmitDefault: true}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cfg, nil
		}
		return nil, err
	}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	if cfg.Projects == nil {
		cfg.Projects = map[string]Project{}
	}
	migrated := migrateFolders(cfg)
	migrateLastAgent(cfg)
	for k, p := range cfg.Projects {
		p.Repo = ExpandHome(p.Repo)
		// Project.Folders is a migration source, never a live field: leave
		// it populated and Save would keep rewriting a second, stale copy of
		// the folder table for some future reader to disagree with.
		p.Folders = nil
		p.Agent = ""
		cfg.Projects[k] = p
	}
	if migrated {
		// Only stashed, not written: Load is a pure read. Save spends this.
		cfg.preFolders = data
	}
	return cfg, nil
}

// migrateFolders folds the pre-global, per-project folder maps up into the
// one global cfg.Folders namespace, and reports whether it did anything.
// Identical names across projects merge into a single folder: members keep
// their own project, so a folder-first view renders "auth › repoA / repoB",
// which is the view this whole namespace change is for.
//
// It is pure — no I/O, no wall clock, no map-iteration order — because Load
// is pure and because the Order it assigns has to come out the same on every
// machine that reads the same config.toml.
func migrateFolders(cfg *Config) bool {
	// cfg.Folders == nil is the whole trigger: once the top-level table
	// exists it is authoritative, and an empty one is a real answer ("the
	// user deleted their last folder"), not an unmigrated config.
	if cfg.Folders != nil {
		return false
	}
	projects := make([]string, 0, len(cfg.Projects))
	for name, p := range cfg.Projects {
		if len(p.Folders) > 0 {
			projects = append(projects, name)
		}
	}
	if len(projects) == 0 {
		return false
	}
	sort.Strings(projects)

	folders := make(map[string]FolderMeta)
	var order int64
	for _, pname := range projects {
		src := cfg.Projects[pname].Folders
		for _, fname := range slices.Sorted(maps.Keys(src)) {
			if cur, ok := folders[fname]; ok {
				// Collapsed merges as AND — collapsed only if every
				// contributing project had it collapsed, since OR would hide
				// sessions the user never chose to hide. It deliberately
				// isn't membership-weighted ("collapsed if most of its
				// sessions were"): config has no access to the session
				// store, so the member counts simply aren't reachable here.
				cur.Collapsed = cur.Collapsed && src[fname].Collapsed
				folders[fname] = cur
				continue
			}
			// Walking projects and names in sorted order makes Order a
			// function of the file alone, so two processes migrating the
			// same config.toml agree on the folder order.
			order++
			folders[fname] = FolderMeta{Collapsed: src[fname].Collapsed, Order: order}
		}
	}
	cfg.Folders = folders
	return true
}

// migrateLastAgent seeds an unset LastAgent from the per-project agents of
// a config written before the agent went global: the one most projects
// used, ties broken by name so every process reading the same file agrees.
// The other projects' choices are dropped — one global default can't keep
// them. Pure, like migrateFolders.
func migrateLastAgent(cfg *Config) {
	if cfg.LastAgent != "" {
		return
	}
	counts := map[string]int{}
	for _, p := range cfg.Projects {
		if p.Agent != "" {
			counts[AgentName(p.Agent)]++
		}
	}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		if counts[name] > counts[cfg.LastAgent] {
			cfg.LastAgent = name
		}
	}
}

// Reload re-reads path and overwrites cfg's fields in place — same
// *Config pointer, refreshed contents. Every App method that mutates the
// config calls this first so its write lands on top of whatever another
// moomux process (e.g. a second TUI, or `moomux spawn`) has saved since
// cfg was last loaded, instead of clobbering it with a stale in-memory
// snapshot (the same fix session.Store.reloadLocked applies to sessions).
// The pointer must stay the same because the TUI holds this exact *Config
// and reads its fields directly, not through App's accessors.
func Reload(path string, cfg *Config) error {
	fresh, err := Load(path)
	if err != nil {
		return err
	}
	*cfg = *fresh
	return nil
}

func Save(path string, cfg *Config) error {
	// Encode into a buffer, then write atomically: encoding straight into
	// the live file truncates it first, so a crash or full disk mid-encode
	// destroys every project definition.
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return err
	}
	if err := keepUnknownKeys(path, &buf); err != nil {
		return err
	}
	// The first save after Load's folder migration is the write that makes
	// the merge irreversible — projects.*.folders stops being emitted at
	// all — so keep the pre-migration file beside it. The backup belongs
	// here and not in Load because Load runs at every process start and
	// before every mutation: a backup taken there is spent by a process that
	// merely starts and never writes, after which a week of old-binary use
	// can pass and the genuinely destructive write finds it already taken.
	if len(cfg.preFolders) > 0 {
		bak := path + ".pre-folders"
		_, statErr := os.Stat(bak)
		switch {
		case statErr != nil && !errors.Is(statErr, fs.ErrNotExist):
			// Anything other than "not there" — EACCES, an I/O error, a
			// dangling symlink — means we cannot tell whether a backup
			// exists, and falling through to the destructive write without
			// saying so is the silent case this whole block exists to avoid.
			slog.Warn("pre-migration folder backup skipped", "path", bak, "err", statErr)
		case errors.Is(statErr, fs.ErrNotExist):
			// atomicfile, never os.WriteFile: this is the user's only copy
			// of their pre-migration state, and a truncate-in-place write
			// that dies mid-way leaves it zero-length. Two processes racing
			// the Stat both write identical bytes atomically, which is
			// harmless. Best-effort — a failed backup must not block the
			// save — but loud, because a silent one is indistinguishable
			// from a backup that was never needed.
			if err := atomicfile.Write(bak, cfg.preFolders, 0o600); err != nil {
				slog.Warn("pre-migration folder backup failed", "path", bak, "err", err)
			}
		}
	}
	// 0600: config.toml holds repo paths and tailnet settings.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, buf.Bytes(), 0o600)
}

// tomlKeys is every key the toml tags of v's struct type name.
func tomlKeys[T any]() map[string]bool {
	keys := map[string]bool{}
	t := reflect.TypeFor[T]()
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("toml"), ",")
		if name == "" {
			name = t.Field(i).Name
		}
		keys[name] = true
	}
	return keys
}

var (
	configKeys  = tomlKeys[Config]()
	projectKeys = tomlKeys[Project]()
)

// retiredProjectKeys were project settings an old build wrote and this one
// deliberately drops on Save (see TestLoadMigratesLegacyProjectAgent), so
// they must not be carried over as "unknown".
var retiredProjectKeys = map[string]bool{"model": true, "prompt_agent": true}

// keepUnknownKeys merges into buf the keys the file at path has and this
// build has no field for, at the top level and inside each [projects.x]
// table. Without it, an older binary that saves (a long-running `serve`,
// say) erased every setting a newer build had added. A key this build knows
// but left out (omitempty, cleared) is not unknown and stays gone. Comments
// and key order are not kept, so buf is only re-encoded when something was
// merged back. An unreadable or unparsable file changes nothing: Load has
// already refused to run on one, and Save must not make it worse.
func keepUnknownKeys(path string, buf *bytes.Buffer) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var oldM, newM map[string]any
	if _, err := toml.Decode(string(old), &oldM); err != nil {
		return nil
	}
	if _, err := toml.Decode(buf.String(), &newM); err != nil {
		return err
	}
	merged := false
	for k, v := range oldM {
		if !configKeys[k] {
			newM[k] = v
			merged = true
		}
	}
	oldProjects, _ := oldM["projects"].(map[string]any)
	newProjects, _ := newM["projects"].(map[string]any)
	for name, op := range oldProjects {
		oldP, _ := op.(map[string]any)
		newP, ok := newProjects[name].(map[string]any)
		if !ok {
			continue
		}
		for k, v := range oldP {
			if !projectKeys[k] && !retiredProjectKeys[k] {
				newP[k] = v
				merged = true
			}
		}
	}
	if !merged {
		return nil
	}
	buf.Reset()
	return toml.NewEncoder(buf).Encode(newM)
}

func DefaultPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "moomux", "config.toml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "moomux", "config.toml")
}

// ExpandHome expands a leading "~" to the user's home directory. Only a bare
// "~" or "~/..." is home-relative; "~foo" (another user's home in shell
// syntax) is left untouched rather than wrongly resolved against the
// current user's home. Load already applies this to every stored Repo;
// callers validating freshly typed input before it's ever saved (e.g.
// app.validateProject) need it too.
func ExpandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~"))
}

// OpenCodeModelCatalog lists discovered model IDs across the core's projects.
type OpenCodeModelCatalog struct {
	Models []string              `json:"models"`
	Status OpenCodeCatalogStatus `json:"status"`
}

type OpenCodeCatalogStatus string

const (
	OpenCodeCatalogComplete    OpenCodeCatalogStatus = "complete"
	OpenCodeCatalogPartial     OpenCodeCatalogStatus = "partial"
	OpenCodeCatalogUnavailable OpenCodeCatalogStatus = "unavailable"
)

// OpenCodeOptions contains only display and launch values for a single project.
type OpenCodeOptions struct {
	Models       []string            `json:"models,omitempty"`
	DefaultModel string              `json:"default_model,omitempty"`
	Variants     map[string][]string `json:"variants,omitempty"`
	Agents       []OpenCodeAgent     `json:"agents,omitempty"` // The first selectable agent is OpenCode's default.
}

type OpenCodeAgent struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model,omitempty"`
}
