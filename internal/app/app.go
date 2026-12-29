// Package app glues config, session store, tmux and gitwt into a TUI
// Backend. Not terminals: opening and closing a terminal window belongs to
// whichever front end has one — see main.go's terminalBackend.
package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/erickgnclvs/moomux/internal/antigravity"
	"github.com/erickgnclvs/moomux/internal/atomicfile"
	"github.com/erickgnclvs/moomux/internal/claudehook"
	"github.com/erickgnclvs/moomux/internal/codexhook"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/layout"
	"github.com/erickgnclvs/moomux/internal/opencode"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/tmux"
	"github.com/erickgnclvs/moomux/internal/tmuxconf"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/userscript"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

type App struct {
	// Avoid interleaving a paste or a second confirmation with a prompt
	// recovery in this session. Other sessions stay independent.
	promptWrites sync.Map

	Cfg          *config.Config
	CfgPath      string
	Store        *session.Store
	Tmux         *tmux.Client
	Git          *gitwt.Client
	PR           *prstatus.Client
	WorktreeRoot string
	// ModelsPath is agent-usage's models.json, the source of claude's,
	// codex's and antigravity's models and thinking levels (see
	// AgentOptions). Empty means none.
	ModelsPath string
	// models caches ModelsPath between AgentOptions calls, one per snapshot.
	models usage.ModelsReader

	// fetchMu guards lastFetch, written concurrently by WorktreeStatus calls
	// for different sessions running on separate tea.Cmd goroutines.
	fetchMu   sync.Mutex
	lastFetch map[string]time.Time // by session id; see gitFetchStaleAfter

	// cfgMu guards Cfg. Mutators (AddProject and friends, the Set* settings)
	// take it for writing and hold it across their I/O, which also closes
	// the TOCTOU between validateProjectLocked's duplicate-name check and
	// saveProjectLocked. Readers copy what they need and let go — several
	// (CreateSession above all) run for seconds and must not block a write
	// that whole time.
	//
	// The local TUI already needed this: CreateSession and WorktreeStatus
	// read Cfg.Projects from tea.Cmd goroutines while AddProject writes it
	// from the Update loop. Serving App over a socket, one goroutine per
	// connection, made the same race routine rather than narrow.
	cfgMu sync.RWMutex

	// trashWG tracks moveToTrash's background removals, so a test can wait
	// for one to finish rather than racing its TempDir cleanup.
	trashWG sync.WaitGroup

	// nameMu guards session IDs reserved by in-flight creates.
	// CreateSession's existence check happens long before its Store.Put, so
	// two concurrent calls for the same name/project can both pass the
	// check before either has written its session.
	nameMu        sync.Mutex
	reservedNames map[string]bool

	// worktreeMu serializes createSession's fetch-and-add. Creates overlap,
	// and `git worktree add -b` writes the new branch's upstream into the
	// repo's .git/config: two at once and one fails on config.lock.
	// ponytail: one lock for every repo; key it by repo if creates in
	// different projects queue behind each other noticeably.
	worktreeMu sync.Mutex
}

// CheckTmux reads the recommended settings on the server this core uses.
func (a *App) CheckTmux() ([]string, error) {
	return tmuxconf.Check(a.Tmux.Runner)
}

// project returns a copy of the named project's config. config.Project is
// all value types, so the copy is safe to use after the lock is released —
// which matters for CreateSession, whose work outlives any lock it should
// hold.
func (a *App) project(name string) (config.Project, bool) {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	p, ok := a.Cfg.Projects[name]
	return p, ok
}

// ConfigSnapshot returns a copy of the live config, with the reference-typed
// fields cloned so the caller neither races a concurrent write nor holds a
// handle on App's own state. This is how everything outside App reads Cfg,
// local TUI included: tui.New clones its own copy of whatever config it's
// given at construction, and every later config-mutating call hands its
// result back through a Msg's Cfg field (via this method) for Update() to
// apply — see tui.Backend.ConfigSnapshot's doc comment.
func (a *App) ConfigSnapshot() config.Config {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Cfg.Clone()
}

// gitFetchStaleAfter bounds how long WorktreeStatus trusts a session's
// remote-tracking refs before running a `git fetch` to refresh them. Without
// this, moomux's ahead/unpushed counts only ever reflect the last fetch done
// at session-creation time — accurate right after a push made from within
// that same worktree (push updates its own local ref), but stale once
// anything else moves the remote (another worktree pushes the same branch,
// a PR merges, a force-push). Much longer than gitStatusStaleAfter since
// this hits the network and only needs to catch up occasionally, not on
// every status poll.
const gitFetchStaleAfter = 5 * time.Minute

// dueForFetch reports whether id hasn't been fetched within
// gitFetchStaleAfter, and marks it as fetched now if so — so concurrent or
// rapid-fire calls for the same id don't each trigger their own fetch.
func (a *App) dueForFetch(id string) bool {
	a.fetchMu.Lock()
	defer a.fetchMu.Unlock()
	if a.lastFetch == nil {
		a.lastFetch = map[string]time.Time{}
	}
	if time.Since(a.lastFetch[id]) < gitFetchStaleAfter {
		return false
	}
	a.lastFetch[id] = time.Now()
	return true
}

// forgetFetch drops id's fetch timestamp, so lastFetch tracks live sessions
// rather than every session the process has ever seen.
func (a *App) forgetFetch(id string) {
	a.fetchMu.Lock()
	defer a.fetchMu.Unlock()
	delete(a.lastFetch, id)
}

// agentOptionsTable is the single source of truth for which agents moomux
// can launch and what's worth offering in a model/thinking-level picker for
// each — both the TUI's new-session form and (over internal/ipc) a second
// front end read this same table via AgentOptions, instead of each keeping
// its own copy that silently drifts the next time an agent is added here.
//
// claude, codex and antigravity take their models and thinking levels from
// agent-usage at call time (see AgentOptions), so the table lists neither for
// them. OpenCodeOptions supplies primary agents, models and native reasoning
// variants by project.
var agentOptionsTable = []config.AgentOption{
	{Name: "claude"},
	{Name: "codex"},
	{
		Name:     "opencode",
		Models:   []string{"default"},
		Thinking: []string{"default"},
	},
	{Name: "antigravity"},
}

// AgentOptions returns agentOptionsTable with claude's, codex's and
// antigravity's models and thinking levels filled in from agent-usage's
// models.json at ModelsPath. There is no built-in fallback: without
// agent-usage data the only choice for any of them is "default", so the agent
// uses its own defaults.
//
// Thinking levels belong to a model, so each model gets its own list in
// ModelThinking. Model "default" could be any of them, so its list (Thinking)
// is every level any model offers.
func (a *App) AgentOptions() []config.AgentOption {
	opts := slices.Clone(agentOptionsTable)
	for i, o := range opts {
		if o.Name != "claude" && o.Name != "codex" && o.Name != "antigravity" {
			continue
		}
		models := a.models.Models(a.ModelsPath, o.Name)
		opts[i].Models = []string{"default"}
		opts[i].ModelNames = map[string]string{}
		opts[i].ModelThinking = map[string][]string{}
		var all []string
		for _, m := range models {
			opts[i].Models = append(opts[i].Models, m.ID)
			if m.Name != "" {
				opts[i].ModelNames[m.ID] = m.Name
			}
			opts[i].ModelThinking[m.ID] = append([]string{"default"}, m.ThinkingLevels...)
			all = mergeLevels(all, m.ThinkingLevels)
		}
		opts[i].Thinking = append([]string{"default"}, all...)
	}
	return opts
}

// OpenCodeOptions discovers the choices available to a new session in this project.
func (a *App) OpenCodeOptions(project string) (config.OpenCodeOptions, error) {
	p, ok := a.project(project)
	if !ok || p.Repo == "" {
		return config.OpenCodeOptions{}, fmt.Errorf("unknown project %q", project)
	}
	return opencode.Read(p.Repo)
}

// OpenCodeModelCatalog discovers model IDs for Settings, independently of the
// selection in New Session. Exclusions remain in Config.ExcludedModels.
func (a *App) OpenCodeModelCatalog() config.OpenCodeModelCatalog {
	a.cfgMu.RLock()
	dirs := make(map[string]struct{}, len(a.Cfg.Projects))
	for _, p := range a.Cfg.Projects {
		dirs[p.Repo] = struct{}{}
	}
	a.cfgMu.RUnlock()

	models := make(map[string]struct{})
	succeeded := 0
	for dir := range dirs {
		if dir == "" {
			continue
		}
		ids, err := opencode.Models(dir)
		if err != nil {
			continue
		}
		succeeded++
		for _, id := range ids {
			models[id] = struct{}{}
		}
	}
	var status config.OpenCodeCatalogStatus
	switch {
	case succeeded == len(dirs):
		status = config.OpenCodeCatalogComplete
	case succeeded == 0:
		status = config.OpenCodeCatalogUnavailable
	default:
		status = config.OpenCodeCatalogPartial
	}
	ids := slices.AppendSeq(make([]string, 0, len(models)), maps.Keys(models))
	slices.Sort(ids)
	return config.OpenCodeModelCatalog{Models: ids, Status: status}
}

// mergeLevels adds levels' entries missing from all, each placed right after
// the entry before it in levels, so lists that are each lowest-first merge
// into one that still is: [low high] and [low medium high] give
// [low medium high].
func mergeLevels(all, levels []string) []string {
	at := 0
	for _, l := range levels {
		if i := slices.Index(all, l); i >= 0 {
			at = i + 1
			continue
		}
		all = slices.Insert(all, at, l)
		at++
	}
	return all
}

// agentCmd returns the CLI binary name for the given agent.
func agentCmd(agent string) string {
	switch agent {
	case "codex":
		return "codex"
	case "opencode":
		return "opencode"
	case "antigravity":
		return "agy"
	default:
		return "claude"
	}
}

// dangerousFlag returns the CLI flag that skips permission prompts for the
// given agent, or "" when moomux leaves approvals to the agent (OpenCode).
func dangerousFlag(agent string) string {
	switch agent {
	case "codex":
		return "--yolo"
	case "claude", "antigravity":
		return "--dangerously-skip-permissions"
	default:
		return ""
	}
}

// modelFlag returns the --model flag, or "" if model is empty or
// "default".
func modelFlag(model string) string {
	if model == "" || model == "default" {
		return ""
	}
	return "--model " + shellQuote(model)
}

// shellQuote makes s safe to interpolate into the command string
// buildAgentCmd hands to a shell, leaving names that need no quoting
// (sonnet, gpt-5.6-sol) exactly as they were. Model and thinking values are
// user-supplied — `moomux spawn -model`, a project's `model =` in
// config.toml — so a name carrying a space, a quote, `$` or a backtick would
// otherwise be re-interpreted by the shell, or kill the pane outright on a
// syntax error. Go's %q is *Go* quoting, not shell quoting, and did neither
// job: it left `$HOME` live inside the double quotes it emitted, and skipped
// anything without a space entirely.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '-' || r == '_' || r == '.' || r == '/' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// reasoningEffortFlag returns codex's -c model_reasoning_effort="<value>"
// or claude's/antigravity's --effort <value> flag, or "" if thinking is
// empty/"default" or the agent has no separate effort flag. OpenCode v2
// selects its native variant as part of the model reference.
func reasoningEffortFlag(agent, thinking string) string {
	if thinking == "" || thinking == "default" {
		return ""
	}
	switch agent {
	case "codex":
		// %q is the *TOML* quoting codex's -c parser wants around the
		// value; shellQuote then keeps that whole token from being
		// re-read by the shell buildAgentCmd's output is typed into.
		return "-c " + shellQuote(fmt.Sprintf("model_reasoning_effort=%q", thinking))
	case "claude", "antigravity":
		return "--effort " + shellQuote(thinking)
	default:
		return ""
	}
}

// buildAgentCmd returns the shell command that launches agent in its tmux
// pane, appending its dangerous flag, --model flag, and (codex/claude/antigravity)
// reasoning-effort flag when requested and supported.
func buildAgentCmd(agent string, dangerous bool, model, thinking, openCodeAgent string) string {
	cmd := agentCmd(agent)
	if agent == "antigravity" {
		// agy probes for OSC 7501 support with ESC]7501;? and stays quiet when
		// the terminal doesn't answer (tmux never does). Setting this enables
		// OSC 7501 so tmux's pipe-pane observer gets live working/needs-input/done
		// state; older agy versions ignore it and fall back to SQLite.
		cmd = "env AGY_CLI_OSC7501=on " + cmd
	}
	if dangerous {
		if flag := dangerousFlag(agent); flag != "" {
			cmd += " " + flag
		}
	}
	if agent == "opencode" && ((model != "" && model != "default") || openCodeAgent != "") {
		exe, err := os.Executable()
		if err != nil {
			exe = "moomux"
		}
		if model == "" {
			model = "default"
		}
		cmd = shellQuote(exe) + " hook opencode launch-model " + shellQuote(model)
		if openCodeAgent != "" {
			cmd += " " + shellQuote(openCodeAgent)
		}
		return cmd
	}
	if flag := modelFlag(model); flag != "" {
		cmd += " " + flag
	}
	if flag := reasoningEffortFlag(agent, thinking); flag != "" {
		cmd += " " + flag
	}
	return cmd
}

// newTmuxSession creates tmuxName's tmux session at cwd, using the pane
// layout defined by cwd's optional .moomux-panes.toml if present and valid,
// falling back to the default two-pane split otherwise (or a lone agent
// pane when Cfg.NoTerminalPane is set) — a malformed layout file only logs
// a warning, it never blocks session creation.
func (a *App) newTmuxSession(tmuxName, cwd, agent, cmd, windowName string) error {
	spec, err := layout.Load(cwd)
	if err != nil {
		slog.Warn("pane layout invalid, using default layout", "path", cwd, "err", err)
		spec = nil
	}
	if spec == nil {
		a.cfgMu.RLock()
		agentOnly := a.Cfg.NoTerminalPane
		a.cfgMu.RUnlock()
		if agentOnly {
			spec = []layout.WindowSpec{{PaneSpec: layout.PaneSpec{Agent: true}}}
		}
	}
	if spec == nil {
		err = a.Tmux.NewSession(tmuxName, cwd, agent, cmd, windowName)
	} else {
		err = a.Tmux.NewSessionWithLayout(tmuxName, cwd, windowName, spec, agent, cmd)
	}
	if err != nil {
		return err
	}
	// The launch command is typed into a shell that has *just* forked
	// (see NewSession's send-keys) — if that shell hasn't finished its
	// own startup (rc files, prompt theme) by the time the command and
	// Enter land, the Enter keypress can be swallowed by the shell's
	// still-initializing line editor, leaving the command sitting typed
	// but never run. waitForPaneReady then observes the shell's own late
	// prompt render as "the pane changed and stabilized" and wrongly
	// declares the agent ready — so StartFirstPrompt pastes the user's
	// task into a bare shell prompt instead of the agent, with no error
	// anywhere. Confirming the command actually left the input line
	// here, and retrying Enter if it didn't, closes that race at its
	// source rather than papering over it in the readiness check.
	a.confirmLaunchCommandSubmitted(tmuxName, cmd)
	return nil
}

// confirmLaunchCommandSubmitted polls tmuxName's pane and, if it still shows
// cmd sitting unexecuted on the shell's input line after a shell-startup
// race swallowed the Enter NewSession sent with it, resends a bare Enter —
// mirroring pressEnterUntilSubmitted's identical retry for the first-prompt
// case. No-op if cmd is empty (no launch command was sent at all).
func (a *App) confirmLaunchCommandSubmitted(tmuxName, cmd string) {
	if cmd == "" {
		return
	}
	for attempt := 0; ; attempt++ {
		submitted := false
		for i := 0; i < enterConfirmPolls; i++ {
			time.Sleep(paneStablePoll)
			cur, err := a.Tmux.CapturePane(tmuxName)
			// Unsubmitted means cmd is still the input line, i.e. the end of
			// the pane. Not anywhere on it: an agent that prints without
			// clearing the screen, or a "command not found", leaves the
			// echoed command visible above, and that cost every launch the
			// full retry budget plus two stray Enters into the shell.
			if err == nil && !strings.HasSuffix(strings.TrimRight(cur, " \n"), cmd) {
				submitted = true
				break
			}
		}
		if submitted || attempt >= enterConfirmRetries {
			return
		}
		if err := a.Tmux.PressEnter(tmuxName); err != nil {
			return
		}
	}
}

// agentInstallers are the per-agent writers that wire moomux's integrations
// into the user's global agent config: the "needs input" hooks, and the
// /kill, /tag, /spawn, and /reseed custom commands (so any session can park,
// tag, or spawn a delegated session without leaving the agent), and the
// usage-limits skill. Each maps an agent name to its installer; an agent with
// no entry doesn't support that integration. changed reports whether the
// call actually wrote something new (see codexHooksHint).
//
// All of them are global rather than per-worktree/per-project: each agent's
// own trust model would otherwise force re-approving hooks — or
// re-discovering commands — on every new worktree (see codexhook.EnsureHooks
// for why). Claude's needs-input entry removes rather than installs: Claude
// Code reports that state itself now (see claudehook.RemoveHooks).
var agentInstallers = []struct {
	what string
	// hintOnChange marks the entry whose changed=true produces the user-facing
	// activation hint (see codexHooksHint); the custom commands need no
	// trust/review step, so they have nothing to say.
	hintOnChange bool
	byAgent      map[string]func(home string) (changed bool, err error)
}{
	{"needs-input hook", true, map[string]func(string) (bool, error){
		"claude": claudehook.RemoveHooks,
		"codex":  codexhook.EnsureHooks,
	}},
	{"message hook", true, map[string]func(string) (bool, error){
		"claude":      claudehook.EnsureMessageHook,
		"antigravity": antigravity.EnsureMessageHook, // Codex's is in EnsureHooks
	}},
	{"message skill", false, map[string]func(string) (bool, error){
		"claude":      claudehook.EnsureMessageSkill,
		"codex":       codexhook.EnsureMessageSkill,
		"opencode":    codexhook.EnsureMessageSkill,
		"antigravity": antigravity.EnsureMessageSkill,
	}},
	{"kill command", false, map[string]func(string) (bool, error){
		"claude":      claudehook.EnsureKillCommand,
		"codex":       codexhook.EnsureKillCommand,
		"antigravity": antigravity.EnsureKillCommand,
	}},
	{"tag command", false, map[string]func(string) (bool, error){
		"claude":      claudehook.EnsureTagCommand,
		"codex":       codexhook.EnsureTagCommand,
		"antigravity": antigravity.EnsureTagCommand,
	}},
	{"spawn command", false, map[string]func(string) (bool, error){
		"claude":      claudehook.EnsureSpawnCommand,
		"codex":       codexhook.EnsureSpawnCommand,
		"antigravity": antigravity.EnsureSpawnCommand,
	}},
	{"reseed command", false, map[string]func(string) (bool, error){
		"claude":      claudehook.EnsureReseedCommand,
		"codex":       codexhook.EnsureReseedCommand,
		"antigravity": antigravity.EnsureReseedCommand,
	}},
	{"usage-limits skill", false, map[string]func(string) (bool, error){
		"claude":   usage.SkillInstaller("claude"),
		"codex":    usage.SkillInstaller("codex"),
		"opencode": usage.SkillInstaller("opencode"),
	}},
}

// installAgentSupport runs every agentInstallers entry that applies to agent,
// returning a hint (see codexHooksHint) if that changed something worth
// telling the user about. Every installer is idempotent, so this runs on
// session create *and* every open — that's what backfills sessions made
// before a given integration (or a newer hook event) existed, and a failure
// only warns rather than blocking the session.
//
// Deliberately not gated on the project using worktrees: every installer
// ignores the worktree path and writes to a fixed global location, so a
// plain/no-worktree project deserves them just as much as a worktree one.
func installAgentSupport(agent string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("agent support install failed", "agent", agent, "err", err)
		return ""
	}
	hint := ""
	for _, entry := range agentInstallers {
		install, ok := entry.byAgent[agent]
		if !ok {
			continue
		}
		changed, err := install(home)
		if err != nil {
			slog.Warn(entry.what+" install failed", "agent", agent, "err", err)
			continue
		}
		if changed && entry.hintOnChange {
			hint = codexHooksHint(agent)
		}
	}
	return hint
}

// agentTrusters maps an agent to the writer that pre-approves a directory in
// its own config — the same per-agent table shape as agentInstallers.
var agentTrusters = map[string]func(home, dir string) error{
	"claude":      claudehook.TrustDirectory,
	"antigravity": antigravity.TrustWorkspace,
}

// trustWorktree pre-approves wt in the agent's own config, so a brand-new
// worktree doesn't land the pane on a "do you trust this folder?" prompt
// instead of the agent. Advisory: a failure only warns, since the user can
// still answer the prompt by hand.
func trustWorktree(agent, wt string) {
	trust, ok := agentTrusters[agent]
	if !ok {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("agent trust write failed", "agent", agent, "err", err)
		return
	}
	if err := trust(home, wt); err != nil {
		slog.Warn("agent trust write failed", "agent", agent, "path", wt, "err", err)
	}
}

// InstallKnownCommands backfills custom commands for every agent referenced
// last used to create a session, or referenced by an existing session. It intentionally skips hook
// installers: newly written hooks require an in-agent trust prompt, whose hint
// is only meaningful while creating or opening that agent's session.
//
// Running this at ordinary moomux startup makes command upgrades discoverable
// without requiring the user to reopen a particular session first.
func (a *App) InstallKnownCommands() {
	agents := make(map[string]bool)
	agents[a.lastAgent()] = true
	for _, s := range a.Store.All() {
		agents[s.AgentName()] = true
	}

	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("agent command install failed", "err", err)
		return
	}
	for _, agent := range []string{"claude", "codex", "opencode", "antigravity"} {
		if !agents[agent] {
			continue
		}
		for _, entry := range agentInstallers {
			if entry.hintOnChange {
				continue
			}
			install, ok := entry.byAgent[agent]
			if !ok {
				continue
			}
			if _, err := install(home); err != nil {
				slog.Warn(entry.what+" install failed", "agent", agent, "err", err)
			}
		}
	}
}

// ReseedWorktree re-runs the worktree-create userscripts for an existing
// session's worktree with MOOMUX_FORCE=1, so a template update (e.g. to
// wt-seed-env.sh's templates) can be re-applied without deleting and
// recreating the session — the CLI backend for `moomux reseed` / the
// /reseed slash command.
func (a *App) ReseedWorktree(s session.Session) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return []string{err.Error()}
	}
	proj, _ := a.project(s.Project)
	return userscript.RunWorktreeCreate(home, userscript.Env{
		Project:  s.Project,
		Worktree: s.WorktreePath,
		Repo:     proj.Repo,
		Branch:   s.Branch,
		Force:    true,
	})
}

func validateAgent(agent string) error {
	switch agent {
	case "claude", "codex", "opencode", "antigravity":
		return nil
	default:
		return fmt.Errorf("unknown agent %q", agent)
	}
}

// TmuxSessionName returns the tmux session name for a moomux session. The
// short ID hash keeps names unique across projects — "moomux-<name>" alone
// collides when two projects each have a session with the same name, and a
// name-only scheme is also ambiguous ("a" + "b-c" vs "a-b" + "c"). Nothing
// ever parses this back; only uniqueness and greppability matter.
func TmuxSessionName(id, name string) string {
	sum := sha256.Sum256([]byte(id))
	return "moomux-" + name + "-" + hex.EncodeToString(sum[:2])
}

func WorktreeRootDefault() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "moomux", "worktrees")
}

// reserveSessionID atomically checks that id isn't already taken — by the
// Store, or by a concurrent CreateSession call that reserved it but hasn't
// persisted yet — and reserves it if so.
func (a *App) reserveSessionID(id string) bool {
	a.nameMu.Lock()
	defer a.nameMu.Unlock()
	if a.reservedNames[id] {
		return false
	}
	if _, exists := a.Store.Get(id); exists {
		return false
	}
	if a.reservedNames == nil {
		a.reservedNames = map[string]bool{}
	}
	a.reservedNames[id] = true
	return true
}

// releaseSessionID frees a reservation made by reserveSessionID, whether
// CreateSession went on to persist the session or gave up first.
func (a *App) releaseSessionID(id string) {
	a.nameMu.Lock()
	defer a.nameMu.Unlock()
	delete(a.reservedNames, id)
}

func (a *App) Projects() []string {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Cfg.OrderedProjectNames()
}

// SetProjectCollapsed persists whether a project's own group is collapsed
// in a client that renders projects as collapsible groups. Nothing in the
// TUI reads it (see config.Project.Collapsed); it exists so that state
// lives with every other piece of display state instead of in one front
// end's private preferences.
func (a *App) SetProjectCollapsed(project string, collapsed bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	p, ok := a.Cfg.Projects[project]
	if !ok {
		return fmt.Errorf("unknown project %q", project)
	}
	prev := p.Collapsed
	p.Collapsed = collapsed
	a.Cfg.Projects[project] = p
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		p.Collapsed = prev
		a.Cfg.Projects[project] = p
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// MoveProject shifts the project with the given name by delta positions (-1
// left, +1 right) in the manual project order and persists it. It's a no-op
// if the move would go out of bounds.
func (a *App) MoveProject(name string, delta int) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	order := a.Cfg.OrderedProjectNames() // not a.Projects(): we already hold cfgMu
	idx := -1
	for i, n := range order {
		if n == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("unknown project %q", name)
	}
	j := idx + delta
	if j < 0 || j >= len(order) {
		return nil
	}
	order[idx], order[j] = order[j], order[idx]
	prev := a.Cfg.Order
	a.Cfg.Order = order
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.Order = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// Sessions returns every known session, reloading the store from disk first
// so sessions written by another moomux process (e.g. `moomux spawn`) show
// up on the TUI's next routine status tick instead of waiting for a
// mutating action (archive, delete, reorder) to trigger a reload as a side
// effect.
func (a *App) Sessions() []session.Session {
	_ = a.Store.Reload()
	all := a.Store.All()
	a.cfgMu.RLock()
	recentFirst := a.Cfg.SortRecentFirst
	a.cfgMu.RUnlock()
	if recentFirst {
		session.SortByRecent(all)
	}
	return all
}

// sanitizeName collapses anything that isn't a letter, digit, - or _ to "-",
// so the result is safe as a git branch name, filesystem path component, and
// tmux session name all at once. Letters and digits are Unicode ones: git,
// the filesystem and tmux all take UTF-8, and an ASCII-only rule turned a
// name typed in Chinese into nothing at all.
func sanitizeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "session"
	}
	return out
}

// deriveNameFromBranch turns a branch name like "feature/login-page" into a
// filesystem/tmux-safe session name like "login-page".
func deriveNameFromBranch(branch string) string {
	name := branch
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return sanitizeName(name)
}

// promptNameFillers are dropped when naming a session after its prompt:
// they're most of the words in a request and tell sessions apart least.
var promptNameFillers = map[string]bool{
	"a": true, "an": true, "the": true, "to": true, "of": true, "for": true,
	"please": true, "and": true, "or": true, "in": true, "on": true, "at": true,
	"with": true, "is": true, "it": true, "this": true, "that": true,
	"can": true, "could": true, "would": true, "you": true, "i": true,
	"we": true, "me": true, "my": true, "our": true, "some": true,
}

const (
	promptNameMaxWords = 4
	promptNameMaxRunes = 40
)

// linearIssueURL matches a Linear issue link: the issue key and its number,
// then the title slug Linear appends (optional, so a bare .../issue/ENG-1
// link works too).
var linearIssueURL = regexp.MustCompile(`https://linear\.app/[^/\s]+/issue/([A-Za-z0-9]+-(\d+))(?:/([A-Za-z0-9-]+))?`)

// deriveNameFromPrompt names a session after the first line of its prompt:
// "Add dark mode to the settings page" becomes "add-dark-mode-settings". It
// keeps the first few words that aren't filler, skipping any token with a
// "/" in it (usually the path of a dropped-in image), and cuts at a word
// boundary to stay under promptNameMaxRunes. Empty means nothing usable was
// left.
//
// A Linear issue link anywhere in the prompt wins instead: the ticket is
// what the session is about, so ".../issue/ENG-42/login-page-crashes-on-..."
// becomes "login-page-crashes-safari". The number stays out of the name —
// it is the session's ticket, and titleName puts it in the tab title, the
// one place that has room for nothing else.
func deriveNameFromPrompt(prompt string) string {
	if m := linearIssueURL.FindStringSubmatch(prompt); m != nil {
		if name := deriveNameFromPrompt(strings.ReplaceAll(m[3], "-", " ")); name != "" {
			return name
		}
		return strings.ToLower(m[1])
	}
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	var words []string
	runes := 0
	for _, tok := range strings.Fields(line) {
		if strings.Contains(tok, "/") {
			continue
		}
		// "don't" is one word, not "don" and "t".
		tok = strings.NewReplacer("'", "", "\u2019", "").Replace(strings.ToLower(tok))
		for _, w := range strings.FieldsFunc(tok, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			if promptNameFillers[w] {
				continue
			}
			n := utf8.RuneCountInString(w)
			if len(words) > 0 && runes+n > promptNameMaxRunes {
				return strings.Join(words, "-")
			}
			if n > promptNameMaxRunes {
				// One token longer than the cap has no boundary to cut at.
				w, n = string([]rune(w)[:promptNameMaxRunes]), promptNameMaxRunes
			}
			words = append(words, w)
			runes += n + 1
			if len(words) == promptNameMaxWords {
				return strings.Join(words, "-")
			}
		}
	}
	return strings.Join(words, "-")
}

// NameWithoutTicket drops a leading Linear key or number from a requested
// session name when it is the ticket's own: "eng-9025-curry-up" becomes
// "curry-up". The ticket already shows in the tab title (titleName) and in
// the apps' badge. ticket falls back to a link in prompt, as it does in
// CreateSessionReport. A name with nothing else in it is returned unchanged.
func NameWithoutTicket(name, ticket, prompt string) string {
	if ticket == "" {
		ticket = prompt
	}
	m := linearIssueURL.FindStringSubmatch(ticket)
	if m == nil {
		return name
	}
	clean := sanitizeName(name)
	for _, id := range m[1:3] {
		if n := len(id) + 1; len(clean) > n && strings.EqualFold(clean[:n], id+"-") {
			if rest := strings.Trim(clean[n:], "-_."); rest != "" {
				return rest
			}
		}
	}
	return name
}

// uniqueNameFromBranch derives a session name from branch and, if it already
// collides with an existing session in project, appends -2, -3, ... until free.
func (a *App) uniqueNameFromBranch(project, branch string) string {
	return a.uniqueName(project, deriveNameFromBranch(branch))
}

// uniqueName returns base, or base-2, base-3, ... — the first that no
// session in project already uses and whose worktree folder doesn't already
// exist. A folder no session record knows about (a crashed create, a
// hand-deleted session) makes git refuse the add, so a name the core picked
// would fail the create, and the user's prompt with it, over a collision
// they never chose.
func (a *App) uniqueName(project, base string) string {
	proj, known := a.project(project)
	taken := func(name string) bool {
		if _, ok := a.Store.Get(session.MakeID(project, name)); ok {
			return true
		}
		if !known || !proj.UsesWorktree() {
			return false
		}
		_, err := os.Stat(filepath.Join(a.WorktreeRoot, project, name))
		return err == nil
	}
	name := base
	for i := 2; taken(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// newBranchName is the branch a fresh session called name is created on.
func newBranchName(proj config.Project, name string) string {
	if prefix := strings.TrimSuffix(proj.BranchPrefix, "/"); prefix != "" {
		return prefix + "/" + name
	}
	return name
}

// tmuxSessionUsingWorktree returns the tmux session name of any tracked
// session whose worktree is path and whose tmux session is still alive, so
// callers can avoid force-removing a worktree out from under a live pane
// (see internal/tmux/tmux.go's PaneCwd doc comment for what that breaks).
// Empty result means no live session is using path.
func (a *App) tmuxSessionUsingWorktree(path string) (string, error) {
	for _, s := range a.Store.All() {
		if !samePath(s.WorktreePath, path) {
			continue
		}
		has, err := a.Tmux.HasSession(s.TmuxSession)
		if err != nil {
			return "", err
		}
		if has {
			return s.TmuxSession, nil
		}
	}
	return "", nil
}

// sessionOwningWorktree returns the id of any tracked session, live or not,
// whose worktree is path. Empty means none does.
func (a *App) sessionOwningWorktree(path string) string {
	for _, s := range a.Store.All() {
		if samePath(s.WorktreePath, path) {
			return s.ID
		}
	}
	return ""
}

// rollbackCreate undoes a failed create's worktree (and the branch, if this
// create made it) so a retry with the same name isn't wedged on "already
// exists".
func (a *App) rollbackCreate(repo, wt, branch string, newBranch bool) {
	if err := a.Git.RemoveWorktree(repo, wt); err != nil {
		slog.Warn("roll back worktree", "path", wt, "err", err)
	} else if newBranch {
		_ = a.Git.DeleteBranch(repo, branch)
	}
}

// newBranchBaseBranch returns the ref a freshly cut branch was actually
// based on, for session.Session.BaseBranch — empty when there was no base to
// record (a resumed branch, or a no-worktree project has no branch at all).
func newBranchBaseBranch(proj config.Project, newBranch bool, baseBranchRef string) string {
	if !proj.UsesWorktree() || !newBranch {
		return ""
	}
	return baseBranchRef
}

// CreateSession runs the whole "new session" transaction: bring up the
// worktree and tmux pane, attach the PR tag, compose and store the first
// prompt, and type it into the agent.
//
// Once the pane exists the session is real, so nothing after that point may
// turn a partial failure back into a failed create — a PR tag or first
// prompt that doesn't land is reported as a hint on an otherwise successful
// result, the same way a terminal that wouldn't open already is.
//
// This lives here rather than in a front end because it is the sequence a
// front end most easily gets subtly wrong: it used to be six backend calls
// made in order by internal/tui, and `moomux spawn` — the only other caller
// in this repo — had already drifted from it, composing the prompt
// differently and skipping the tag and prompt-storing steps entirely.
func (a *App) CreateSession(req session.CreateRequest) (session.Session, string, error) {
	s, report, err := a.CreateSessionReport(req)
	return s, report.Hint, err
}

// CreateReport is what a create degraded on, for callers that need more than
// something to display. The TUI shows Hint and moves on; `moomux spawn`
// exits non-zero when PromptErr is set, because an agent sitting in a fresh
// pane with no task is not a success a script should read as one.
type CreateReport struct {
	Hint      string
	PromptErr error
}

// CreateSessionReport is CreateSession with the degraded steps named rather
// than flattened into one string.
func (a *App) CreateSessionReport(req session.CreateRequest) (session.Session, CreateReport, error) {
	var report CreateReport
	if req.Ticket == "" {
		// A Linear link in the prompt is the ticket the session is for.
		req.Ticket = linearIssueURL.FindString(req.Prompt)
	}
	name := req.Name
	if name == "" && req.Branch == "" {
		// Named after the prompt here, in the core, rather than by each
		// client: only the core can see which names are taken.
		base := deriveNameFromPrompt(req.Prompt)
		if base == "" {
			// No prompt, or nothing usable in it (all filler, or only an
			// image path): an arbitrary name the user can rename later
			// beats refusing the create, and losing the prompt with it.
			base = fmt.Sprintf("session-%04x", rand.IntN(0x10000))
		}
		name = a.uniqueName(req.Project, base)
	}
	if req.Folder != "" {
		if _, err := config.CleanFolderName(req.Folder); err != nil {
			return session.Session{}, report, err
		}
	}
	s, hint, err := a.createNamedSession(req, name)
	if err != nil {
		return session.Session{}, report, err
	}
	// Best-effort: failing to remember the default must not fail a session
	// that already exists. A spawned session is some agent's choice, not the
	// user's, so it leaves the default alone.
	if !req.Spawned {
		if err := a.rememberAgent(s.AgentName()); err != nil {
			slog.Warn("remember last agent failed", "agent", s.AgentName(), "err", err)
		}
	}
	if req.Folder != "" {
		if updated, folderErr := a.SetSessionFolder(s.ID, req.Folder); folderErr != nil {
			hint = joinHint(hint, fmt.Sprintf("couldn't file into folder %q: %v", req.Folder, folderErr))
		} else {
			s = updated
		}
	}
	if req.PR != "" {
		if updated, tagErr := a.SetSessionTags(s.ID, req.Ticket, req.PR); tagErr != nil {
			hint = joinHint(hint, fmt.Sprintf("couldn't set PR tag: %v", tagErr))
		} else {
			s = updated
		}
	}
	// Compose off the agent that actually launched, not the one the request
	// named: an empty Agent means "the last agent used", which
	// createSession resolves — and whether the thinking level became a
	// launch flag or a prompt prefix depends on which agent that turned out
	// to be. Composing off the unresolved name applied it both ways for a
	// codex default asked for with no explicit -agent.
	resolved := req
	resolved.Agent = s.AgentName()
	if prompt := a.FirstPrompt(resolved); prompt != "" {
		// Storing it is best-effort: the prompt the agent is about to be
		// handed matters more than moomux's own record of it.
		if updated, promptErr := a.SetSessionPrompt(s.ID, prompt); promptErr == nil {
			s = updated
		}
		if err := a.StartFirstPrompt(s.TmuxSession, prompt, req.AutoSubmit); err != nil {
			report.PromptErr = err
			hint = joinHint(hint, fmt.Sprintf("couldn't send first prompt: %v", err))
		}
	}
	report.Hint = hint
	return s, report, nil
}

// FirstPrompt composes the text actually typed into a new session's agent:
// the requested prompt, prefixed with the thinking level for agents that
// have no launch-time flag for it, then whichever of the ticket and PR URLs
// were given.
//
// The thinking level is applied one way or the other, never both: an agent
// with a real reasoning-effort flag already had it applied to its launch
// command (see reasoningEffortFlag), so asking that agent for it again in
// English would be noise. Branching on reasoningEffortFlag rather than on
// the agent's name keeps one source for which agent is which.
func (a *App) FirstPrompt(req session.CreateRequest) string {
	if req.Prompt == "" {
		// ponytail: a thinking level with no prompt to carry it is simply
		// dropped for those agents. The form doesn't warn about the
		// combination; it just has no effect.
		return ""
	}
	prompt := req.Prompt
	if reasoningEffortFlag(req.Agent, req.Thinking) == "" && req.Thinking != "" && req.Thinking != "default" {
		prompt = req.Thinking + ": " + prompt
	}
	var extras []string
	if req.Ticket != "" {
		extras = append(extras, "Ticket: "+req.Ticket)
	}
	if req.PR != "" {
		extras = append(extras, "PR: "+req.PR)
	}
	if len(extras) > 0 {
		// The agent's first task carries the same context the session list
		// shows as clickable icons.
		prompt += "\n\n" + strings.Join(extras, "\n")
	}
	return prompt
}

// joinHint concatenates two degraded-but-succeeded notes, either of which
// may be empty.
func joinHint(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + " — " + b
	}
}

// CreateSession's hint, when non-empty, is a user-facing instruction
// (e.g. "run: tmux attach -t ...") to show alongside success — it is
// not an error. openTerminal says a terminal is being opened for the new
// session by the caller — the core never opens one itself; it only affects
// LastOpened and whether the manual-attach hint is worth returning. baseBranch, when set, is used
// instead of the project's configured base branch as the ref a fresh branch
// is cut from; it has no effect when existingBranch is set (resuming a
// branch has no base to cut from). model, when non-empty and not "default",
// selects the initial model. reasoningEffortFlag maps thinking to an agent
// flag where supported. For OpenCode, FirstPrompt prepends the phrase to
// the first prompt and an optional model variant sets native reasoning.
// dangerous is a pointer so a caller can leave it unset: nil means "use the
// project's own Dangerous setting", exactly like every other project-level
// default here. A caller that wants to force it on or off regardless of the
// project passes an explicit true/false.
func (a *App) createNamedSession(req session.CreateRequest, name string) (session.Session, string, error) {
	project, agent, existingBranch, ticket := req.Project, req.Agent, req.Branch, req.Ticket
	openTerminal, dangerous, baseBranch := req.OpenTerminal, req.Dangerous, req.BaseBranch
	proj, ok := a.project(project)
	if !ok {
		return session.Session{}, "", fmt.Errorf("unknown project %q", project)
	}
	dangerousVal := proj.Dangerous
	if dangerous != nil {
		dangerousVal = *dangerous
	}
	if name == "" {
		if existingBranch == "" {
			return session.Session{}, "", fmt.Errorf("session name required")
		}
		name = a.uniqueNameFromBranch(project, existingBranch)
	} else {
		name = sanitizeName(name)
	}
	if agent == "" {
		agent = a.lastAgent()
	}
	agent = config.AgentName(agent)
	if err := validateAgent(agent); err != nil {
		return session.Session{}, "", err
	}
	// A value starting with "-" would reach git as an option (e.g.
	// --upload-pack=...) in Fetch and worktree add below.
	for _, ref := range []string{existingBranch, baseBranch} {
		if strings.HasPrefix(ref, "-") {
			return session.Session{}, "", fmt.Errorf("invalid branch name %q: must not start with '-'", ref)
		}
	}
	id := session.MakeID(project, name)
	if !a.reserveSessionID(id) {
		// Same name means the same worktree path — creating it again would
		// hijack the existing session's checkout.
		return session.Session{}, "", fmt.Errorf("session %q already exists in project %q", name, project)
	}
	defer a.releaseSessionID(id)
	var wt string
	tmuxName := TmuxSessionName(id, name)
	branch := ""
	var userscriptHint string
	baseBranchRef := proj.BaseBranch
	if baseBranch != "" {
		baseBranchRef = baseBranch
	}

	if proj.UsesWorktree() {
		wt = filepath.Join(a.WorktreeRoot, project, name)
	} else {
		wt = proj.Repo
	}

	slog.Info("create session", "project", project, "name", name, "agent", agent, "worktree", wt, "branch", existingBranch)

	newBranch := existingBranch == ""
	if proj.UsesWorktree() {
		a.worktreeMu.Lock()
		// worktreeMu is per process; the file lock covers a second moomux
		// process (parallel `moomux spawn`) creating in the same repo.
		unlockRepo := a.lockRepo(proj.Repo)
		unlockWorktree := sync.OnceFunc(func() { unlockRepo(); a.worktreeMu.Unlock() })
		defer unlockWorktree()
		hasRemote := a.Git.HasRemote(proj.Repo, "origin")
		if existingBranch != "" {
			branch = existingBranch
			if hasRemote {
				_ = a.Git.Fetch(proj.Repo, existingBranch) // best-effort
			}
			// A branch that resolves to nothing is a typo far more often
			// than an intent to create it (that's what leaving this field
			// blank does). Fail before creating anything, with a message the
			// user can act on — git's own "fatal: invalid reference" doesn't
			// say which field was wrong or what to do about it.
			if !a.Git.BranchExists(proj.Repo, branch) && !a.Git.RemoteBranchExists(proj.Repo, branch) {
				return session.Session{}, "", fmt.Errorf("no branch %q in %s (checked local and origin) — fix the name, or clear the branch field to start a new branch off %s", branch, proj.Repo, baseBranchRef)
			}
		} else {
			branch = newBranchName(proj, name)
		}
		if newBranch && hasRemote {
			_ = a.Git.Fetch(proj.Repo, baseBranchRef) // best-effort
		}
		if _, err := os.Stat(wt); err == nil {
			// git's own "fatal: '<path>' already exists" doesn't say that
			// the session name is what picks the path.
			return session.Session{}, "", fmt.Errorf("a folder for %q already exists at %s (left over from an earlier session?) — pick another session name, or remove the folder", name, wt)
		}
		var err error
		if !newBranch {
			if staleWT, ferr := a.Git.WorktreeForBranch(proj.Repo, branch); ferr == nil && staleWT != "" && !samePath(staleWT, wt) {
				// Only a checkout moomux made (under WorktreeRoot) that no
				// session record owns, live or parked, may be removed. A
				// hand-made worktree or a parked session's checkout holds
				// work (gitignored files, locks) that "clean" doesn't cover.
				if busy, terr := a.tmuxSessionUsingWorktree(staleWT); terr != nil {
					return session.Session{}, "", fmt.Errorf("check tmux sessions for %s: %w", staleWT, terr)
				} else if busy != "" {
					return session.Session{}, "", fmt.Errorf("branch %q is already checked out at %s, in use by tmux session %q", branch, staleWT, busy)
				}
				if owner := a.sessionOwningWorktree(staleWT); owner != "" {
					return session.Session{}, "", fmt.Errorf("branch %q is already checked out at %s, which belongs to session %q", branch, staleWT, owner)
				}
				if !pathWithin(a.WorktreeRoot, staleWT) {
					return session.Session{}, "", fmt.Errorf("branch %q is already checked out at %s", branch, staleWT)
				}
				clean, cerr := a.Git.IsWorktreeClean(staleWT)
				if cerr != nil {
					return session.Session{}, "", fmt.Errorf("check existing worktree %s: %w", staleWT, cerr)
				}
				if !clean {
					return session.Session{}, "", fmt.Errorf("branch %q is already checked out at %s with uncommitted changes", branch, staleWT)
				}
				if err := a.Git.RemoveWorktree(proj.Repo, staleWT); err != nil {
					return session.Session{}, "", fmt.Errorf("remove stale worktree %s: %w", staleWT, err)
				}
				slog.Info("removed stale clean worktree for branch", "branch", branch, "path", staleWT)
			}
			err = a.Git.AddWorktreeExisting(proj.Repo, wt, branch)
		} else {
			err = a.Git.AddWorktree(proj.Repo, wt, branch, baseBranchRef)
		}
		if err != nil {
			slog.Error("git worktree add failed", "repo", proj.Repo, "path", wt, "branch", branch, "err", err)
			// wt did not exist before this attempt, so a folder now is a
			// half-made checkout (e.g. git killed at the timeout).
			if _, statErr := os.Stat(wt); statErr == nil {
				a.rollbackCreate(proj.Repo, wt, branch, newBranch)
			}
			if errors.Is(err, gitwt.ErrBaseBranchNotFound) {
				fix := "set a base branch that still exists in the project's settings"
				if baseBranch != "" {
					fix = fmt.Sprintf("fix the base branch field, or clear it to use the project's %q", proj.BaseBranch)
				}
				return session.Session{}, "", fmt.Errorf("%w — %s", err, fix)
			}
			return session.Session{}, "", fmt.Errorf("git worktree add: %w", err)
		}
		slog.Info("worktree added", "path", wt, "branch", branch)
		// The rest works in its own worktree: no need to hold others up.
		unlockWorktree()
		if home, err := os.UserHomeDir(); err != nil {
			slog.Warn("userscript run skipped", "err", err)
		} else {
			for _, w := range userscript.RunWorktreeCreate(home, userscript.Env{
				Project:  project,
				Worktree: wt,
				Repo:     proj.Repo,
				Branch:   branch,
			}) {
				slog.Warn("userscript", "warning", w)
				userscriptHint = JoinHints(userscriptHint, w)
			}
		}
	}
	hooksHint := installAgentSupport(agent)
	trustWorktree(agent, wt)
	cmd := buildAgentCmd(agent, dangerousVal, req.Model, req.Thinking, req.OpenCodeAgent)
	cmd, launchHint := applyCodexLaunchPreference(proj, agent, cmd)

	windowName := a.titleName(session.Session{Project: project, Name: name, Ticket: ticket})
	if err := a.newTmuxSession(tmuxName, wt, agent, cmd, windowName); err != nil {
		slog.Error("tmux new-session failed", "name", tmuxName, "cwd", wt, "err", err)
		if proj.UsesWorktree() {
			// Undo the worktree (and the branch, if this create made it), so
			// a retry with the same name and prompt can succeed rather than
			// hit "already exists" on what this failed attempt left behind.
			a.rollbackCreate(proj.Repo, wt, branch, newBranch)
		}
		return session.Session{}, "", fmt.Errorf("tmux new-session: %w", err)
	}
	slog.Info("tmux session created", "name", tmuxName)
	hint := JoinHints(hooksHint, launchHint)
	if !openTerminal {
		// Nobody is opening a terminal, so the session is only reachable by
		// hand. Composed here, not by the caller, so that a store-put
		// failure below can still carry it into the error — the tmux
		// session exists either way and the user needs a way in.
		hint = JoinHints(hint, fmt.Sprintf("tmux session started in background — attach with: tmux attach -t %s", tmuxName))
	}
	hint = JoinHints(hint, userscriptHint)

	s := session.Session{
		ID:           id,
		Project:      project,
		Name:         name,
		Branch:       branch,
		NewBranch:    proj.UsesWorktree() && newBranch,
		BaseBranch:   newBranchBaseBranch(proj, newBranch, baseBranchRef),
		WorktreePath: wt,
		TmuxSession:  tmuxName,
		CreatedAt:    time.Now().UTC(),
		Agent:        agent,
		Dangerous:    dangerousVal,
		Ticket:       ticket,
	}
	// A terminal being opened for this session means the user is dropped
	// straight into it — without this, a never-since-reopened session sorts
	// as if never opened at all and sinks to the bottom under
	// "most-recently-opened first". The core doesn't open the terminal (the
	// front end does, see main.go's terminalBackend); openTerminal is the
	// caller saying one is being opened.
	if openTerminal {
		s.LastOpened = time.Now()
	}
	if err := a.Store.Put(s); err != nil {
		slog.Error("store put failed", "id", s.ID, "err", err)
		// Without a record nothing can ever clean this up, so undo it all:
		// the agent, the worktree and the new branch.
		if kerr := a.Tmux.KillSession(tmuxName); kerr != nil {
			slog.Warn("roll back tmux session", "name", tmuxName, "err", kerr)
		}
		if proj.UsesWorktree() {
			a.rollbackCreate(proj.Repo, wt, branch, newBranch)
		}
		return session.Session{}, "", fmt.Errorf("store: %w", err)
	}
	return s, hint, nil
}

// paneStablePoll/paneStableChecks/paneReadyTimeout tune StartFirstPrompt's
// readiness wait: an agent CLI's startup render (splash, model warmup, hook
// setup) takes a variable amount of time, and typing into it before it's
// idle at its input box means the keystrokes land on a screen that never
// reads them — visible as text landing on the plain shell prompt, before the
// agent has even opened. Waiting for two consecutive identical captures is a
// generic proxy for "done redrawing, waiting on input" that doesn't need to
// know anything about the specific agent CLI's UI — but the idle shell
// prompt right after the launch command was typed looks just as "stable" as
// an idle agent input box does, so waitForPaneReady first waits for the pane
// to change at all (proving the agent process actually took over the
// terminal) before it starts checking for stability, using the whole
// readiness budget for that wait rather than a shorter carve-out of it.
//
// Vars, not consts, so the test binary can shrink them (TestMain): a fake
// pane that never changes otherwise sleeps out the full timeout per test.
var (
	paneStablePoll   = 300 * time.Millisecond
	paneStableChecks = 2
	paneReadyTimeout = 15 * time.Second
)

// stuckPromptMarkers are substrings seen in real incidents where a pane's
// tty landed on an interactive credential prompt — e.g. an SSH passphrase
// prompt, surfaced when a worktree-create userscript or the agent's own
// launch command needs to auth over SSH and the environment's ssh-agent
// socket is stale — instead of the agent CLI ever starting. Such a prompt
// looks exactly as "stable" as an idle agent input box, but typing the task
// text into it just spams a wrong-passphrase loop until the text runs out,
// and the agent itself never receives anything.
//
// "do you trust the files" covers Claude Code's own workspace-trust dialog.
// CreateSession pre-approves every new worktree in ~/.claude.json (see
// claudehook.TrustDirectory) specifically so this dialog never shows — but
// that file is a shared, unlocked read-modify-write target: back-to-back
// `moomux spawn` calls, or the long-running `claude` processes they launch
// each independently reading and writing it, can race and silently drop an
// entry another writer just added. When that happens the dialog shows up
// anyway, looks exactly as "stable" as a real idle prompt, and typing text
// into it does nothing (it's a Yes/No chooser, not a text field) — Enter
// just dismisses it, discarding the prompt with no error. Treating it as a
// stuck prompt turns that into a clear, actionable failure instead.
var stuckPromptMarkers = []string{
	"enter passphrase",
	"password:",
	"verification code",
	"do you trust the files",
	"do you trust the contents of this project",
	"trust this folder?",
	// Codex's hook approval list has a selected › row, which otherwise looks
	// like its chat composer and silently consumes a spawned session's prompt.
	"hook needs review before it can run",
	"hooks need review before they can run",
}

// stuckPromptMarker returns the first stuckPromptMarkers substring found in
// content (case-insensitive), or "" if none match.
func stuckPromptMarker(content string) string {
	lower := strings.ToLower(content)
	for _, m := range stuckPromptMarkers {
		if strings.Contains(lower, m) {
			return m
		}
	}
	return ""
}

// waitForPaneReady blocks until tmuxSession's pane content has visibly
// changed from its pre-launch state and then stops changing across
// paneStableChecks consecutive polls, or paneReadyTimeout elapses overall —
// whichever comes first. Timing out during either phase is not an error: the
// caller proceeds best-effort regardless, same as the fixed-delay behavior
// this replaces. Returns an error, without proceeding, if the pane it landed
// on looks like a stuck interactive prompt rather than the agent (see
// stuckPromptMarkers) — sending the caller's text into that would be
// actively harmful, not just wasted.
func (a *App) waitForPaneReady(tmuxSession string) error {
	deadline := time.Now().Add(paneReadyTimeout)
	before, _ := a.Tmux.CapturePane(tmuxSession)

	last := before
	changed := false
	for !changed && time.Now().Before(deadline) {
		time.Sleep(paneStablePoll)
		if cur, err := a.Tmux.CapturePane(tmuxSession); err == nil {
			changed = cur != before
			last = cur
		}
	}
	if !changed {
		// Never saw anything but the pre-launch state within the whole
		// budget — proceeding to check "stability" against it would just
		// immediately declare it stable, defeating the point of this wait.
		return nil
	}
	final := a.waitForPaneStable(tmuxSession, last, deadline)
	if marker := stuckPromptMarker(final); marker != "" {
		return fmt.Errorf("pane is showing an interactive prompt (%q), not the agent — refusing to type the prompt into it", marker)
	}
	return nil
}

// waitForPaneStable polls tmuxSession's pane, starting from the already-known
// seed content, until paneStableChecks consecutive captures come back
// identical (and non-empty) or deadline passes — whichever comes first. It
// returns the last content it saw, so callers can inspect what the pane
// settled on. Shared by waitForPaneReady (waiting for startup rendering to
// finish) and StartFirstPrompt (waiting for the just-typed prompt to finish
// rendering before Enter is pressed) — both are the same "stop guessing a
// fixed delay, wait for the pane to actually stop changing" problem.
func (a *App) waitForPaneStable(tmuxSession, seed string, deadline time.Time) string {
	last := seed
	stable := 0
	for {
		cur, err := a.Tmux.CapturePane(tmuxSession)
		if err == nil && cur == last && cur != "" {
			stable++
			if stable >= paneStableChecks {
				return cur
			}
		} else {
			stable = 0
		}
		last = cur
		if time.Now().After(deadline) {
			return last
		}
		time.Sleep(paneStablePoll)
	}
}

// waitForPaneAcceptingPaste blocks until tmuxSession's pane has bracketed
// paste enabled, or paneReadyTimeout elapses. waitForPaneReady's "the pane
// stopped changing" proxy for readiness can land on any plateau in a
// multi-phase startup (splash, then MCP connect, then ready), and pasting
// into one of those earlier plateaus is how a prompt half-lands: the agent's
// input layer isn't reading yet, so the tty's own line buffer swallows most
// of the text and only a tail of it shows up. The bracketed-paste flag is
// the process's own statement that it is now reading keystrokes — the shell
// clears it for the duration of the command it launched, so it going back on
// means the agent, not the shell, is waiting for input. Best-effort: agents
// that never enable it fall through to the old timing-based behavior.
func (a *App) waitForPaneAcceptingPaste(tmuxSession string) {
	deadline := time.Now().Add(paneReadyTimeout)
	for {
		// A transient error (e.g. the window not fully up yet) is not "the
		// flag is on" — it must keep polling like the flag-is-off case,
		// not fall through early into pasting against an unready pane.
		if on, err := a.Tmux.BracketedPaste(tmuxSession); err == nil && on {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(paneStablePoll)
	}
}

// waitForCodexComposer waits for Codex's input row, not just a stable
// screen. Codex enables bracketed paste before terminal probing and startup
// finish, so the flag alone can still send text into startup input handling.
func (a *App) waitForCodexComposer(tmuxSession string) error {
	deadline := time.Now().Add(paneReadyTimeout)
	last, stable := "", 0
	for {
		cur, err := a.Tmux.CapturePane(tmuxSession)
		ready := false
		if err == nil {
			if marker := stuckPromptMarker(cur); marker != "" {
				return fmt.Errorf("pane is showing an interactive prompt (%q), not the agent — refusing to type the prompt into it", marker)
			}
			for _, line := range strings.Split(cur, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "›") {
					ready = true
					break
				}
			}
		}
		if ready {
			on, flagErr := a.Tmux.BracketedPaste(tmuxSession)
			ready = flagErr == nil && on
		}
		if ready && cur == last {
			stable++
		} else {
			stable = 0
		}
		if stable >= paneStableChecks {
			return nil
		}
		last = cur
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for Codex's chat input; first prompt was not sent")
		}
		time.Sleep(paneStablePoll)
	}
}

// antigravityComposerReady reports whether pane contains Antigravity's
// bordered input box (a horizontal rule, a `>` prompt line, and a closing
// horizontal rule). Checking the bordered box rather than bare `>` avoids
// mistaking `agy`'s trust chooser (`> Yes, I trust this folder`) or a shell
// prompt for the ready chat composer.
func antigravityComposerReady(pane string) bool {
	isRule := func(line string) bool {
		trimmed := strings.TrimSpace(line)
		count := 0
		for _, r := range trimmed {
			if r != '─' {
				return false
			}
			count++
		}
		return count >= 10
	}
	lines := strings.Split(pane, "\n")
	for i := 0; i+2 < len(lines); i++ {
		if !isRule(lines[i]) {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(lines[i+1]), ">") {
			continue
		}
		for j := i + 2; j < len(lines); j++ {
			if isRule(lines[j]) {
				return true
			}
		}
	}
	return false
}

// waitForAntigravityComposer waits for Antigravity's bordered composer, not
// just a stable screen. `agy` enables bracketed paste on startup while still
// signing in or showing its workspace trust dialog, so the paste flag alone
// can send the first prompt into startup input handling or dismiss the trust
// chooser with Enter.
func (a *App) waitForAntigravityComposer(tmuxSession string) error {
	deadline := time.Now().Add(paneReadyTimeout)
	last, stable := "", 0
	for {
		cur, err := a.Tmux.CapturePane(tmuxSession)
		ready := false
		if err == nil {
			if marker := stuckPromptMarker(cur); marker != "" {
				return fmt.Errorf("pane is showing an interactive prompt (%q), not the agent — refusing to type the prompt into it", marker)
			}
			ready = antigravityComposerReady(cur)
		}
		if ready {
			on, flagErr := a.Tmux.BracketedPaste(tmuxSession)
			ready = flagErr == nil && on
		}
		if ready && cur == last {
			stable++
		} else {
			stable = 0
		}
		if stable >= paneStableChecks {
			return nil
		}
		last = cur
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for Antigravity's chat input; first prompt was not sent")
		}
		time.Sleep(paneStablePoll)
	}
}

// openCodeDraft reads the last bordered block, which is the composer once
// its agent/model row has rendered. The draft is between the two padding
// rows above that row. Earlier blocks can contain submitted messages.
func openCodeDraft(pane string) (string, bool) {
	lines := strings.Split(pane, "\n")
	end := len(lines)
	for end > 0 && !strings.HasPrefix(strings.TrimSpace(lines[end-1]), "┃") {
		end--
	}
	start := end
	for start > 0 && strings.HasPrefix(strings.TrimSpace(lines[start-1]), "┃") {
		start--
	}
	if end-start < 4 {
		return "", false
	}
	body := func(line string) string {
		return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "┃"))
	}
	if body(lines[start]) != "" || body(lines[end-2]) != "" || body(lines[end-1]) == "" {
		return "", false
	}
	draft := lines[start+1 : end-2]
	for i, line := range draft {
		draft[i] = body(line)
	}
	return strings.TrimSpace(strings.Join(draft, "\n")), true
}

func (a *App) waitForOpenCodeDraft(tmuxSession string, ready func(string) bool) bool {
	deadline := time.Now().Add(paneReadyTimeout)
	for {
		if pane, err := a.Tmux.CapturePane(tmuxSession); err == nil {
			if draft, ok := openCodeDraft(pane); ok && ready(draft) {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(paneStablePoll)
	}
}

func (a *App) startOpenCodeFirstPrompt(tmuxSession, prompt string, autoSubmit bool) error {
	var initialDraft string
	// OpenCode enables bracketed paste before the composer is ready. Check
	// the composer as well, without waiting for unrelated spinners to stop.
	if !a.waitForOpenCodeDraft(tmuxSession, func(draft string) bool {
		initialDraft = draft
		on, err := a.Tmux.OpenCodeAcceptingPaste(tmuxSession)
		return err == nil && on
	}) {
		return fmt.Errorf("timed out waiting for OpenCode's chat input; first prompt was not sent")
	}
	if err := a.Tmux.PasteText(tmuxSession, prompt); err != nil {
		return err
	}
	// Long pastes and images may render as a summary instead of literal text.
	if !a.waitForOpenCodeDraft(tmuxSession, func(draft string) bool {
		return draft != "" && draft != initialDraft
	}) {
		return fmt.Errorf("first prompt did not appear in OpenCode's chat input")
	}
	if !autoSubmit {
		return nil
	}
	if err := a.Tmux.PressEnter(tmuxSession); err != nil {
		return err
	}
	// A submitted prompt can remain visible in the transcript. Only check
	// the composer, and don't resend Enter while submission may be in flight.
	if !a.waitForOpenCodeDraft(tmuxSession, func(draft string) bool {
		return draft == "" || draft == initialDraft
	}) {
		return fmt.Errorf("couldn't confirm OpenCode submitted the first prompt")
	}
	return nil
}

// StartFirstPrompt waits for a freshly created session's agent pane to
// finish starting up and types prompt into it. If autoSubmit is true, it
// waits for the pane to finish re-rendering the typed prompt (a fixed delay
// isn't reliable here — see waitForPaneStable) and then separately presses
// Enter to start the agent working on it right away; otherwise the prompt is
// left typed in the pane for the user to review and send themselves. No-op
// if prompt is empty.
func (a *App) StartFirstPrompt(tmuxSession, prompt string, autoSubmit bool) error {
	if prompt == "" {
		return nil
	}
	agent := ""
	for _, s := range a.Store.All() {
		if s.TmuxSession == tmuxSession {
			agent = s.AgentName()
			break
		}
	}
	switch agent {
	case "opencode":
		return a.startOpenCodeFirstPrompt(tmuxSession, prompt, autoSubmit)
	case "codex":
		if err := a.waitForCodexComposer(tmuxSession); err != nil {
			return err
		}
	case "antigravity":
		if err := a.waitForAntigravityComposer(tmuxSession); err != nil {
			return err
		}
	default:
		if err := a.waitForPaneReady(tmuxSession); err != nil {
			return err
		}
		a.waitForPaneAcceptingPaste(tmuxSession)
	}
	if err := a.Tmux.PasteText(tmuxSession, prompt); err != nil {
		return err
	}
	if !autoSubmit {
		return nil
	}
	settled := a.waitForPaneStable(tmuxSession, "", time.Now().Add(paneReadyTimeout))
	if marker := stuckPromptMarker(settled); marker != "" {
		// The prompt text was already typed above — on a real passphrase
		// prompt (which doesn't echo input) it's already gone, consumed as a
		// failed auth attempt. Pressing Enter here would only submit another
		// one; report the failure instead of compounding it.
		return fmt.Errorf("pane shows an interactive prompt (%q) after typing the prompt — the agent likely never received it", marker)
	}
	return a.pressEnterUntilSubmitted(tmuxSession, prompt)
}

// enterConfirmPolls/enterConfirmRetries tune pressEnterUntilSubmitted: how
// long a single Enter press is given to actually clear the typed prompt
// before it's retried, and how many times it's retried.
const (
	enterConfirmPolls   = 5
	enterConfirmRetries = 2
)

// pressEnterUntilSubmitted presses Enter and confirms the just-typed prompt
// actually left the pane's input line, retrying if it didn't. waitForPaneReady
// can only prove the pane looked stable at some point after the agent took
// over — not that the plateau it caught was the agent's final, truly-idle
// input rather than an earlier pause in a multi-phase startup (splash screen,
// then connecting to MCP servers, then finally ready). Landing in an earlier
// plateau can put the Enter in the same narrow window the agent's own
// paste-safety heuristic swallows (see PasteText's doc comment), so instead
// of trusting the first press, check whether the prompt is still sitting
// there afterward and press again if so.
func (a *App) pressEnterUntilSubmitted(tmuxSession, prompt string) error {
	for attempt := 0; ; attempt++ {
		if err := a.Tmux.PressEnter(tmuxSession); err != nil {
			return err
		}
		submitted := false
		for i := 0; i < enterConfirmPolls; i++ {
			time.Sleep(paneStablePoll)
			cur, err := a.Tmux.CapturePane(tmuxSession)
			if err == nil && !strings.Contains(cur, prompt) {
				submitted = true
				break
			}
		}
		if submitted || attempt >= enterConfirmRetries {
			return nil
		}
	}
}

// ReorderSessions persists ids, verbatim, as the new manual Order for
// exactly those sessions — sessions outside ids are untouched. The caller
// (the TUI) is responsible for computing ids: it already has the exact
// visual order on screen, including any swap the user's keypress just made,
// so this never re-derives sibling order itself.
//
// An earlier version took (id, siblingIDs, delta) and swapped within
// siblingIDs here. Two problems with that: siblingIDs was re-derived via
// Store.ByProject in the very first version, which sorts differently (and
// doesn't filter archived) than what the TUI actually displays
// (pinned-first, archived-filtered) — "the row above/below" on screen
// often wasn't the pair that got swapped. Fixing the caller to pass its own
// displayed order closed that gap, but the delta-based API still meant two
// rapid keypresses raced two independent goroutines, each computing its own
// final order from a snapshot taken at dispatch time — if the *older*
// goroutine's write landed after the newer one's (tea.Cmd completion order
// isn't dispatch order), it would silently revert the newer move. Taking the
// caller's already-fully-resolved ids removes the need for this method to
// compute anything from a stale snapshot; internal/tui/update.go's
// dispatchReorder closes the remaining race by never letting two of these
// calls be in flight at once.
//
// The one thing it does work out is where pinned sessions go. ids is the
// order on screen, where pins float to the top (see sessionview), and
// persisting that verbatim would bake the float into Order — an unpinned
// session would then stay at the top. So ids only decides the order *within*
// the pinned and within the unpinned sessions; which slots of the stored
// order each group holds is kept. A move across that boundary therefore
// changes nothing, which is what the display already shows.
func (a *App) ReorderSessions(ids []string) error {
	pinned := map[string]bool{}
	var pins, rest []session.Session
	for _, id := range ids {
		s, ok := a.Store.Get(id)
		if !ok {
			continue
		}
		pinned[id] = s.Pinned
		if s.Pinned {
			pins = append(pins, s)
		} else {
			rest = append(rest, s)
		}
	}
	sessions := make([]session.Session, 0, len(pinned))
	for _, s := range a.Store.All() {
		p, named := pinned[s.ID]
		switch {
		case !named:
		case p && len(pins) > 0:
			sessions, pins = append(sessions, pins[0]), pins[1:]
		case !p && len(rest) > 0:
			sessions, rest = append(sessions, rest[0]), rest[1:]
		}
	}
	return a.Store.Reorder(sessions)
}

// statusGlyphs are the status prefixes titleGlyph applies, checked in order
// so a name that happens to start with one glyph doesn't get double-stripped
// by another (none currently overlap, but order stays explicit).
var statusGlyphs = []string{"● ", "⚠ ", "✓ "}

// stripStatusGlyph removes a leading status glyph titleGlyph previously
// applied, recovering the user-facing name underneath (which may be the
// session's stored name, or a name the user typed directly via tmux's own
// rename-window, e.g. Ctrl-B ,).
func stripStatusGlyph(name string) string {
	for _, g := range statusGlyphs {
		if trimmed, ok := strings.CutPrefix(name, g); ok {
			return trimmed
		}
	}
	return name
}

// titleName returns s's display name prefixed with its project's emoji, the
// base (unstatused) form titleGlyph and RenameSession build on. A Linear
// ticket's number goes in front of the name: a terminal tab shows about ten
// characters, and the number is how a tab is found. A name that already
// carries it (an older "eng-9025-...") gets no second copy.
//
// ponytail: Linear only; Jira/Asana keys when someone tabs by those.
// A ticket tagged after creation reaches the tab at the next status change.
func (a *App) titleName(s session.Session) string {
	a.cfgMu.RLock()
	emoji := a.Cfg.ProjectEmoji(s.Project)
	a.cfgMu.RUnlock()
	name := s.Name
	if m := linearIssueURL.FindStringSubmatch(s.Ticket); m != nil && !strings.Contains(name, m[2]) {
		name = m[2] + " " + name
	}
	return emoji + " " + name
}

// titleGlyph prefixes name with a marker for the given status so terminals
// tracking the tmux window name as their tab title (see
// tmux.Client.ConfigureTitleTracking) show it at a glance.
func titleGlyph(st watcher.State, name string) string {
	switch st {
	case watcher.Working:
		return "● " + name
	case watcher.NeedsInput:
		return "⚠ " + name
	case watcher.Done:
		return "✓ " + name
	case watcher.Background:
		return "◐ " + name
	default:
		return name
	}
}

// SetSessionStatusTitle renames id's tmux window to reflect st, so its
// terminal tab title updates live as the session's status changes. If the
// user renamed the window directly (e.g. via tmux's own rename-window), that
// name is preserved and only the status prefix is updated.
func (a *App) SetSessionStatusTitle(id string, st watcher.State) error {
	s, ok := a.Store.Get(id)
	if !ok {
		return nil
	}
	name := a.titleName(s)
	if current, err := a.Tmux.WindowName(s.TmuxSession); err == nil && current != "" {
		// Only a name that doesn't end in " <session name>" can be a user
		// rename; anything that does is one we generated, so regenerate it
		// from scratch rather than feeding tmux's own output back in.
		// tmux replaces every non-ASCII character in a name with "_" (one
		// per display cell) whenever it expands a format for a client it
		// thinks can't handle UTF-8, so a read-back name can come back with
		// the project emoji as "__" and the status glyph as "_". Writing
		// that back made the corruption permanent, and left stripStatusGlyph
		// with no glyph it recognised — so the next update prepended a
		// second glyph instead of replacing the first, growing names like
		// "⚠ _ _ _ __ speedly" one status change at a time.
		if cur := stripStatusGlyph(current); !strings.HasSuffix(cur, " "+s.Name) {
			name = cur
		}
	}
	return a.Tmux.SetWindowName(s.TmuxSession, titleGlyph(st, name))
}

func (a *App) SetSessionTags(id, ticket, pr string) (session.Session, error) {
	_, ok := a.Store.Get(id)
	if !ok {
		return session.Session{}, fmt.Errorf("unknown session %q", id)
	}
	s, err := a.Store.Update(id, func(s *session.Session) { s.Ticket, s.PR = ticket, pr })
	if err != nil {
		return s, fmt.Errorf("store: %w", err)
	}
	return s, nil
}

// withFolders runs mutate against a copy of the global folder map and
// persists the result, following the same cfgMu -> reload -> mutate -> save
// idiom as SetTheme and friends: the lock is what keeps a mutation from
// racing the ConfigSnapshot reads every front end does, and the reload makes
// the write land on top of whatever another process saved meanwhile. Mutating
// a copy is what makes the rollback a single reassignment — a.Cfg.Folders is
// aliased by every ConfigSnapshot clone taken before now, so undoing an
// in-place key write would otherwise mean replaying each change in reverse.
func (a *App) withFolders(mutate func(map[string]config.FolderMeta) error) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.Folders
	folders := maps.Clone(a.Cfg.Folders)
	if folders == nil {
		// A config that never had a folder loads as nil, and maps.Clone
		// keeps nil nil — the first folder ever created needs a real map.
		folders = map[string]config.FolderMeta{}
	}
	if err := mutate(folders); err != nil {
		return err
	}
	a.Cfg.Folders = folders
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.Folders = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// nextFolderOrder is the position a newly created folder takes: after every
// folder that already has one. Both creation paths (CreateFolder and
// SetSessionFolder's create-on-first-use) go through it, so a folder always
// has a position, and Order 0 — which sorts last — only ever means "written
// by a binary older than the global folder namespace".
func nextFolderOrder(folders map[string]config.FolderMeta) int64 {
	var highest int64
	for _, meta := range folders {
		if meta.Order > highest {
			highest = meta.Order
		}
	}
	return highest + 1
}

// refileSessions points every session currently filed under from at to ("" un-parents
// them back to top-level), across every project — folders are a global
// namespace, so one folder's members can live in several. Used by
// RenameFolder and DeleteFolder to bring membership — which lives on each
// Session, not in the folder map — in step with the config write they just
// made.
//
// It keeps going after a failed Store.Put and joins the errors instead of
// returning on the first. The blast radius of a half-finished retag is now
// every project at once, and stopping early only leaves more sessions
// pointing at a folder name that no longer exists.
//
// The config write and these store writes are two separate saves, not one
// transaction — a crash between them leaves members pointing at a name no
// longer in Config.Folders. That degrades gracefully (a missing FolderMeta
// reads as a zero-value one everywhere), so it is left as is; revisit with a
// combined write if orphaned folders show up in practice.
func (a *App) refileSessions(from, to string) error {
	var errs []error
	for _, s := range a.Store.All() {
		if s.Folder != from {
			continue
		}
		if _, err := a.Store.Update(s.ID, func(s *session.Session) {
			if s.Folder == from {
				s.Folder = to
			}
		}); err != nil {
			errs = append(errs, fmt.Errorf("store %s: %w", s.ID, err))
		}
	}
	return errors.Join(errs...)
}

// CreateFolder adds an empty, expanded folder so it exists (and can be filed
// into) before any session has been assigned to it — the Folders overlay's
// "n" (new) action. It's an error to create one that already exists; use
// SetSessionFolder/RenameFolder to file sessions or rename instead.
//
// The namespace is global, so this fails for a name whose only members live
// in some other project. That is the point of the namespace: one name is one
// folder everywhere, and the way to put a session next to that other
// project's is to file it into the same folder, not to make a second one.
//
// The new folder goes last in the folder-first view (nextFolderOrder). It
// has no place at all in the project-first view until something is filed
// into it, which is where a folder still sits wherever its first member does.
func (a *App) CreateFolder(name string) error {
	name, err := config.CleanFolderName(name)
	if err != nil {
		return err
	}
	return a.withFolders(func(folders map[string]config.FolderMeta) error {
		if _, exists := folders[name]; exists {
			return fmt.Errorf("folder %q already exists", name)
		}
		folders[name] = config.FolderMeta{Order: nextFolderOrder(folders)}
		return nil
	})
}

// SetSessionFolder files id under the named folder ("" moves it back to
// top-level), creating the folder (expanded, positioned last) on its first
// use. Folder names are global, so this reaches across projects: filing a
// session into "auth" joins it to whatever sessions of other projects are
// already there, which is what a folder-first view groups on.
func (a *App) SetSessionFolder(id, folder string) (session.Session, error) {
	s, ok := a.Store.Get(id)
	if !ok {
		return session.Session{}, fmt.Errorf("unknown session %q", id)
	}
	if folder != "" {
		clean, err := config.CleanFolderName(folder)
		if err != nil {
			return session.Session{}, err
		}
		folder = clean
		err = a.withFolders(func(folders map[string]config.FolderMeta) error {
			if _, exists := folders[folder]; !exists {
				folders[folder] = config.FolderMeta{Order: nextFolderOrder(folders)}
			}
			return nil
		})
		if err != nil {
			return session.Session{}, err
		}
	}
	prev := s.Folder
	s, err := a.Store.Update(id, func(s *session.Session) { s.Folder = folder })
	if err != nil {
		return s, fmt.Errorf("store: %w", err)
	}
	if prev != folder {
		if err := a.pruneFolderIfEmpty(prev); err != nil {
			return s, err
		}
	}
	return s, nil
}

// pruneFolderIfEmpty deletes the folder's definition once no session is left
// filed under it. Callers invoke it only right after a member has left, so a
// folder that was created and never filled (CreateFolder) is not swept.
func (a *App) pruneFolderIfEmpty(name string) error {
	if name == "" {
		return nil
	}
	for _, s := range a.Store.All() {
		if s.Folder == name {
			return nil
		}
	}
	return a.withFolders(func(folders map[string]config.FolderMeta) error {
		delete(folders, name)
		return nil
	})
}

// RenameFolder renames a folder, updating every member session's Folder
// field to match in the same pass — in every project, since one folder's
// members can span several.
func (a *App) RenameFolder(oldName, newName string) error {
	newName, err := config.CleanFolderName(newName)
	if err != nil {
		return err
	}
	if oldName == newName {
		return nil
	}
	err = a.withFolders(func(folders map[string]config.FolderMeta) error {
		meta, ok := folders[oldName]
		if !ok {
			return fmt.Errorf("unknown folder %q", oldName)
		}
		if _, exists := folders[newName]; exists {
			return fmt.Errorf("folder %q already exists", newName)
		}
		delete(folders, oldName)
		folders[newName] = meta
		return nil
	})
	if err != nil {
		return err
	}
	return a.refileSessions(oldName, newName)
}

// ReorderFolders persists names, verbatim, as the folder-first view's
// top-level order, numbering them 1..N. Like ReorderSessions it takes a
// resolved order rather than a session plus a delta — the client already
// knows the order it is displaying — but unlike ReorderSessions that order
// need not be complete.
//
// It keeps counting, numbering every folder *not* in names after them,
// in the order they already sort in (Order ascending, 0 last, ties by name).
// Three extra lines, and they make the call total: a folder has no Hidden
// affordance the way a session does, so a client showing a subset is showing
// its own filtered view, and renumbering only that subset would interleave
// two disjoint 1..N spaces. Unknown names are skipped rather than rejected —
// a reorder racing someone else's DeleteFolder shouldn't fail wholesale.
func (a *App) ReorderFolders(names []string) error {
	return a.withFolders(func(folders map[string]config.FolderMeta) error {
		var order int64
		placed := make(map[string]bool, len(folders))
		place := func(name string) {
			meta, ok := folders[name]
			if !ok || placed[name] {
				return // unknown folder, or a name listed twice
			}
			placed[name] = true
			order++
			meta.Order = order
			folders[name] = meta
		}
		// Snapshot the existing order before the first pass renumbers it:
		// the unnamed folders keep their relative order, not the shuffled
		// one they'd sort into halfway through.
		rest := sessionview.FolderOrder(folders)
		for _, name := range names {
			place(name)
		}
		for _, name := range rest {
			place(name)
		}
		return nil
	})
}

// SetFolderCollapsed persists a folder's collapsed/expanded display state.
func (a *App) SetFolderCollapsed(name string, collapsed bool) error {
	return a.withFolders(func(folders map[string]config.FolderMeta) error {
		meta, ok := folders[name]
		if !ok {
			// Writing a zero-value meta here would conjure the folder into
			// existence out of nothing but a stale client's collapse
			// keypress — at Order 0, which no creation path ever assigns.
			// Creating a folder is CreateFolder's job.
			return fmt.Errorf("unknown folder %q", name)
		}
		meta.Collapsed = collapsed
		folders[name] = meta
		return nil
	})
}

// DeleteFolder removes a folder definition and un-parents its member
// sessions back to top-level (Session.Folder = ""), in every project that
// has members in it.
func (a *App) DeleteFolder(name string) error {
	err := a.withFolders(func(folders map[string]config.FolderMeta) error {
		delete(folders, name)
		return nil
	})
	if err != nil {
		return err
	}
	return a.refileSessions(name, "")
}

// SessionForTmuxName finds the session running as tmux session tmuxName.
// Preferred over SessionForPath for identifying "the session we're in": it
// keys off the tmux session the caller's pane actually belongs to, which a
// stray `cd` earlier in the same shell can't change, unlike cwd.
func (a *App) SessionForTmuxName(tmuxName string) (session.Session, bool) {
	for _, s := range a.Store.All() {
		if s.TmuxSession == tmuxName {
			return s, true
		}
	}
	return session.Session{}, false
}

// SessionForPath finds the session whose worktree is path or an ancestor of
// path, letting `moomux tag` identify "the session we're in" from the
// caller's cwd without needing an explicit session ID.
func (a *App) SessionForPath(path string) (session.Session, bool) {
	path = filepath.Clean(path)
	sessions := a.Store.All()
	for _, s := range sessions {
		wt := filepath.Clean(s.WorktreePath)
		if path == wt || pathWithin(wt, path) {
			return s, true
		}
	}
	// A tool shell may report a physical cwd for a worktree registered
	// through a symlink (for example, /private/tmp and /tmp on macOS).
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return session.Session{}, false
	}
	for _, s := range sessions {
		wt, err := filepath.EvalSymlinks(s.WorktreePath)
		if err == nil && (physical == wt || pathWithin(wt, physical)) {
			return s, true
		}
	}
	return session.Session{}, false
}

func (a *App) SetSessionPrompt(id, prompt string) (session.Session, error) {
	_, ok := a.Store.Get(id)
	if !ok {
		return session.Session{}, fmt.Errorf("unknown session %q", id)
	}
	s, err := a.Store.Update(id, func(s *session.Session) { s.Prompt = prompt })
	if err != nil {
		return s, fmt.Errorf("store: %w", err)
	}
	return s, nil
}

// RenameSession changes id's display name and, to keep what's on screen
// aligned, its live tmux session name too — leaving ID (the store's key),
// WorktreePath, and Branch untouched, since nothing else derives from Name
// after creation. If the window title is still the plain session name (no
// manual tmux rename-window), it's updated to match; a user's own manual
// rename is preserved, same as SetSessionStatusTitle.
func (a *App) RenameSession(id, newName string) (session.Session, error) {
	unlock, err := a.lockLifecycle(id)
	if err != nil {
		return session.Session{}, err
	}
	defer unlock()
	s, ok := a.Store.Get(id)
	if !ok {
		return session.Session{}, fmt.Errorf("unknown session %q", id)
	}
	newName = sanitizeName(newName)
	if newName == s.Name {
		return s, nil
	}
	if _, exists := a.Store.Get(session.MakeID(s.Project, newName)); exists {
		return session.Session{}, fmt.Errorf("session %q already exists in project %q", newName, s.Project)
	}
	oldTmux := s.TmuxSession
	newTmux := TmuxSessionName(s.ID, newName)
	if has, err := a.Tmux.HasSession(oldTmux); err == nil && has {
		if current, err := a.Tmux.WindowName(oldTmux); err == nil {
			if stripped := stripStatusGlyph(current); stripped == a.titleName(s) {
				newS := s
				newS.Name = newName
				_ = a.Tmux.SetWindowName(oldTmux, current[:len(current)-len(stripped)]+a.titleName(newS))
			}
		}
		if err := a.Tmux.RenameSession(oldTmux, newTmux); err != nil {
			return session.Session{}, fmt.Errorf("tmux rename: %w", err)
		}
	}
	s, err = a.Store.Update(id, func(s *session.Session) {
		s.Name = newName
		s.TmuxSession = newTmux
	})
	if err != nil {
		return s, fmt.Errorf("store: %w", err)
	}
	return s, nil
}

func (a *App) SetSessionAgent(id, agent string, dangerous bool) (session.Session, error) {
	// Normalize first: validateAgent only knows the stored names.
	agent = config.AgentName(agent)
	if err := validateAgent(agent); err != nil {
		return session.Session{}, err
	}
	unlock, err := a.lockLifecycle(id)
	if err != nil {
		return session.Session{}, err
	}
	defer unlock()
	_, ok := a.Store.Get(id)
	if !ok {
		return session.Session{}, fmt.Errorf("unknown session %q", id)
	}
	s, err := a.Store.Update(id, func(s *session.Session) {
		if s.AgentName() != agent {
			s.Conversation = nil
			s.ClaudeSessionID = ""
		}
		s.Agent = agent
		s.Dangerous = dangerous
	})
	if err != nil {
		return session.Session{}, fmt.Errorf("store: %w", err)
	}
	return s, nil
}

// SetSessionArchived hides (or restores) a session from the default list
// without touching its tmux session or worktree — the reverse of
// DeleteSession, which is destructive.
func (a *App) SetSessionArchived(id string, archived bool) (session.Session, error) {
	return a.Store.SetArchived(id, archived)
}

// SetSessionPinned pins (or unpins) a session to the top of its project or
// folder. Display only: see session.Store.SetPinned.
func (a *App) SetSessionPinned(id string, pinned bool) (session.Session, error) {
	return a.Store.SetPinned(id, pinned)
}

// SetSessionProtected guards (or unguards) a session against DeleteSession.
func (a *App) SetSessionProtected(id string, protected bool) (session.Session, error) {
	return a.Store.SetProtected(id, protected)
}

// repairAgentSupport re-runs s's agent installers on open, backfilling
// sessions created before a given integration existed. See
// installAgentSupport — this only adds the "still a known project" guard.
func (a *App) repairAgentSupport(s session.Session) string {
	if _, ok := a.project(s.Project); !ok {
		return ""
	}
	trustWorktree(s.AgentName(), s.WorktreePath)
	return installAgentSupport(s.AgentName())
}

// codexHooksHint returns a message telling the user how to activate the
// codex hooks that were just installed or changed, or "" if agent isn't
// codex. Codex requires an explicit `/hooks` review before it will run a new
// or changed hook entry (trust is keyed by the file's path and per-entry
// content hash — see codexhook.EnsureHooks's doc comment) — without this
// nudge, needs-input would silently never activate for the new/changed
// entry and there'd be no indication why. Callers only call this when
// needsInputInstallers reported changed=true, so it naturally re-fires
// whenever a future moomux release adds another hook event, not just once
// ever.
func codexHooksHint(agent string) string {
	if agent != "codex" {
		return ""
	}
	return "Codex hooks (needs-input and messages) were installed/updated in ~/.codex/hooks.json — run /hooks inside Codex once to trust them"
}

// JoinHints combines two non-empty hint strings for display, e.g. a
// one-time educational note alongside a manual-attach fallback. Either may
// be empty. Exported because
// a front end that does part of a core operation itself (see main.go's
// terminalBackend) has to join its own hint to the core's, and two spellings
// of "how moomux punctuates hints" is exactly the drift worth avoiding.
func JoinHints(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "; " + b
	}
}

// samePath reports whether two paths name the same directory, resolving
// symlinks before comparing: tmux always reports a pane's cwd fully
// resolved, so a worktree reached through a symlink (macOS /tmp and /var, or
// a symlinked projects directory) compares unequal to the stored path even
// though it is the same directory — which read as a cwd mismatch and killed
// a perfectly live session, and the agent running in it, on every open.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return ra == rb
}

// EnsureTmux revives a session's tmux (and its agent) without touching a
// terminal: store lookup, agent-support repair, cwd-mismatch recreate, the
// lazy tmux-name migration, and the LastOpened stamp. Returns the hooks
// hint, which may be empty.
//
// It exists split out from OpenSession because a front end that attaches
// tmux itself (the macOS app's Attach button) must be able to wake a parked
// session without the core opening an iTerm tab.
func (a *App) EnsureTmux(id string) (string, error) {
	unlock, err := a.lockLifecycle(id)
	if err != nil {
		return "", err
	}
	defer unlock()
	s, ok := a.Store.Get(id)
	if !ok {
		return "", fmt.Errorf("unknown session %q", id)
	}
	hooksHint := a.repairAgentSupport(s)
	has, err := a.Tmux.HasSession(s.TmuxSession)
	slog.Info("ensure tmux", "id", id, "tmux_session", s.TmuxSession, "worktree", s.WorktreePath, "tmux_has_session", has)
	if err != nil {
		slog.Error("HasSession error", "id", id, "err", err)
		return "", err
	}
	if has {
		if cwd, err := a.Tmux.PaneCwd(s.TmuxSession); err == nil && !samePath(cwd, s.WorktreePath) {
			slog.Info("tmux session cwd mismatch, recreating", "tmux_session", s.TmuxSession, "pane_cwd", cwd, "want", s.WorktreePath)
			if err := a.Tmux.KillSession(s.TmuxSession); err != nil {
				slog.Error("KillSession failed", "id", id, "err", err)
				return "", err
			}
			has = false
		}
	}
	// A session that was already live keeps its window name: the watcher
	// owns the status glyph, and renaming here wiped it until the next state
	// change.
	titleName := a.titleName(s)
	if has {
		titleName = ""
	}
	if !has {
		if s.Conversation != nil && (s.AgentName() == "codex" || s.AgentName() == "antigravity") {
			if err := validateFreshExecutable(s.AgentName()); err != nil {
				return "", err
			}
			captureHint, err := prepareConversationCapture(s.AgentName())
			if err != nil {
				return "", err
			}
			hooksHint = JoinHints(hooksHint, captureHint)
		}
		if want := TmuxSessionName(s.ID, s.Name); s.TmuxSession != want {
			// Lazy migration to the collision-free naming scheme: rename
			// only while the tmux session is dead and being recreated
			// anyway, so a live session never loses its identifier.
			slog.Info("migrating tmux session name", "from", s.TmuxSession, "to", want)
			s.TmuxSession = want
			if _, err := a.Store.Update(id, func(r *session.Session) { r.TmuxSession = want }); err != nil {
				return "", fmt.Errorf("store tmux name: %w", err)
			}
		}
		slog.Info("tmux session absent, recreating", "tmux_session", s.TmuxSession, "cwd", s.WorktreePath)
		cmd, err := a.conversationCommand(s)
		if err != nil {
			return "", err
		}
		if s.Conversation == nil {
			proj, _ := a.project(s.Project)
			var launchHint string
			cmd, launchHint = applyCodexLaunchPreference(proj, s.AgentName(), cmd)
			hooksHint = JoinHints(hooksHint, launchHint)
		}
		if err := a.newTmuxSession(s.TmuxSession, s.WorktreePath, s.AgentName(), cmd, a.titleName(s)); err != nil {
			slog.Error("NewSession failed", "id", id, "tmux_session", s.TmuxSession, "cwd", s.WorktreePath, "err", err)
			return "", err
		}
	}
	if has {
		a.Tmux.ObserveTerminal(s.TmuxSession, s.AgentName())
	}
	a.Tmux.ConfigureTitleTracking(s.TmuxSession, titleName)
	now := time.Now()
	if _, err := a.Store.Update(id, func(r *session.Session) { r.LastOpened = now }); err != nil {
		slog.Error("store last-opened failed", "id", id, "err", err)
	}
	return hooksHint, nil
}

// OpenSession is EnsureTmux and nothing more: the core does not open
// terminals. Which emulator to launch, and in which tab, are facts about
// the machine a human is sitting at, so they belong to whichever front end
// has one — see terminalBackend in main.go, which is what every front end
// actually calls. This stays because tui.Backend (the core's whole API, and
// what the socket serves) has an "open" verb, and App has to satisfy it to
// be wrapped.
func (a *App) OpenSession(id string) (string, error) {
	return a.EnsureTmux(id)
}

// SuggestedProject is the add-project form's prefill: the working directory
// moomux's core is running in, and its base name. The common case is running
// moomux from inside the repo you want to add, and nobody wants to retype an
// absolute path.
//
// It's served rather than computed by the front end because the path has to
// exist on the machine that will clone, branch and run agents in it — over
// the socket that's this one, and a client offering its own cwd would prefill
// a path the core can't use (for a native app, its bundle or "/").
func (a *App) SuggestedProject() (name, repo string) {
	cwd, err := os.Getwd()
	if err != nil || cwd == "/" {
		return "", ""
	}
	return filepath.Base(cwd), cwd
}

// TmuxStates returns each live session's native state, or Unknown when its
// agent has not reported one. A missing session is parked.
func (a *App) TmuxStates() map[string]watcher.State {
	live := a.Tmux.SessionStates()
	if live == nil {
		return nil
	}
	states := make(map[string]watcher.State, len(live))
	claude := conversation.ClaudeRunning()
	for _, s := range a.Store.All() {
		status, ok := live[s.TmuxSession]
		if !ok {
			continue
		}
		a.rememberClaudeSession(s, claude)
		state := watcher.Unknown
		if tmux.ReportsTerminalState(s.AgentName()) {
			switch status {
			case "working":
				state = watcher.Working
			case "done":
				state = watcher.Done
			case "needs-input":
				state = watcher.NeedsInput
			}
		}
		if state == watcher.Unknown && s.Conversation != nil {
			home, _ := os.UserHomeDir()
			state = watcher.ConversationState(home, s.WorktreePath, *s.Conversation)
		}
		states[s.ID] = state
	}
	return states
}

// rememberClaudeSession stores the conversation s's Claude has open while it
// runs, so a revive resumes it after the process (and its record) is gone.
// It rides TmuxStates' poll: that is the core's one per-tick pass over the
// live sessions. A record counts when it names s's tmux session and its
// worktree; another Claude in another of its panes runs somewhere else.
// ponytail: matched by tmux session name, which a live rename leaves stale
// in Claude's record until it restarts; match pane ids too if that bites.
func (a *App) rememberClaudeSession(s session.Session, running []conversation.ClaudeRecord) {
	if s.AgentName() != "claude" {
		return
	}
	id, newest := "", int64(-1)
	for _, r := range running {
		name, _, _ := strings.Cut(r.Tmux, ":")
		if name == s.TmuxSession && r.UpdatedAt > newest && samePath(r.CWD, s.WorktreePath) {
			id, newest = r.SessionID, r.UpdatedAt
		}
	}
	if id == "" || id == s.ClaudeSessionID {
		return
	}
	if _, err := a.Store.Update(s.ID, func(r *session.Session) { r.ClaudeSessionID = id }); err != nil {
		slog.Warn("store claude session id failed", "id", s.ID, "err", err)
	}
}

// KillTmux kills the tmux session but keeps the moomux session entry (and
// its worktree) intact, so it can be re-opened later.
//
// The session's terminal tab is not closed here — that's the front end's,
// since the tab is on the front end's machine (see main.go's
// terminalBackend, which `moomux park` also goes through).
func (a *App) KillTmux(id string) error {
	unlock, err := a.lockLifecycle(id)
	if err != nil {
		return err
	}
	defer unlock()
	s, ok := a.Store.Get(id)
	if !ok {
		return fmt.Errorf("unknown session %q", id)
	}
	slog.Debug("KillTmux: starting", "id", id, "pid", os.Getpid(), "tmux_session", s.TmuxSession)
	has, err := a.Tmux.HasSession(s.TmuxSession)
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	return a.Tmux.KillSession(s.TmuxSession)
}

// lockRepo takes a cross-process lock in repo's git common dir, serialising
// the fetch-and-worktree-add that writes .git/config. Best-effort: if the dir
// can't be found or locked it returns a no-op and the per-process lock alone
// applies, as before.
func (a *App) lockRepo(repo string) func() {
	dir, err := a.Git.Runner.Run(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	dir = strings.TrimSpace(dir)
	if err != nil || !filepath.IsAbs(dir) {
		return func() {}
	}
	unlock, err := atomicfile.Lock(filepath.Join(dir, "moomux-create"))
	if err != nil {
		return func() {}
	}
	return unlock
}

// projectNameRE keeps a project name usable as a directory name: no "..",
// no leading dot (".trash" is moomux's own folder, which EmptyTrash empties),
// no separators or spaces.
var projectNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validateProjectLocked requires a.cfgMu held for writing: its duplicate-name
// check is only meaningful if it can't be overtaken before saveProjectLocked.
func (a *App) validateProjectLocked(name string, p *config.Project) error {
	if name == "" {
		return fmt.Errorf("project name required")
	}
	if !projectNameRE.MatchString(name) {
		return fmt.Errorf("project name must start with a letter or digit and use only letters, digits, '.', '_' or '-'")
	}
	// Reload before the duplicate check: a project another process added
	// since this config was loaded would otherwise pass it and be overwritten.
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	if _, exists := a.Cfg.Projects[name]; exists {
		return fmt.Errorf("project %q already exists", name)
	}
	if p.Repo == "" {
		return fmt.Errorf("repo path required")
	}
	if p.BaseBranch == "" {
		p.BaseBranch = "main"
	}
	p.Repo = config.ExpandHome(p.Repo)
	return nil
}

// saveProjectLocked requires a.cfgMu held for writing.
func (a *App) saveProjectLocked(name string, p config.Project) error {
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	if a.Cfg.Projects == nil {
		a.Cfg.Projects = map[string]config.Project{}
	}
	a.Cfg.Projects[name] = p
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		delete(a.Cfg.Projects, name)
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// AddProject's warning, when non-empty, accompanies a gitwt.ErrNotGitRepo
// failure: it's what the front end's "init it here / add as plain" dialog
// shows about the path it's being asked about. Computed here rather than by
// the client because it's a fact about the machine the path is on, which
// over the socket is this one, not the client's.
func (a *App) AddProject(name string, p config.Project) (warning string, err error) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := a.validateProjectLocked(name, &p); err != nil {
		return "", err
	}
	if err := gitwt.IsRepo(p.Repo); err != nil {
		return a.PathWarning(p.Repo), err
	}
	p.Kind = "git"
	return "", a.saveProjectLocked(name, p)
}

// InitProjectAndAdd creates the directory (if missing), runs `git init` with the
// given base branch + an empty initial commit, then saves the project.
func (a *App) InitProjectAndAdd(name string, p config.Project) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := a.validateProjectLocked(name, &p); err != nil {
		return err
	}
	if err := gitwt.Init(p.Repo, p.BaseBranch); err != nil {
		return err
	}
	p.Kind = "git"
	return a.saveProjectLocked(name, p)
}

// AddPlainProject saves a non-git project. Sessions run directly in the
// project folder; no branches, no worktrees, no per-session isolation.
func (a *App) AddPlainProject(name string, p config.Project) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := a.validateProjectLocked(name, &p); err != nil {
		return err
	}
	if err := os.MkdirAll(p.Repo, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", p.Repo, err)
	}
	p.Kind = "plain"
	p.BaseBranch = ""
	p.BranchPrefix = ""
	return a.saveProjectLocked(name, p)
}

func (a *App) UpdateProject(name string, updated config.Project) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	previous, ok := a.Cfg.Projects[name]
	if !ok {
		return fmt.Errorf("unknown project %q", name)
	}
	if updated.Repo == "" {
		return fmt.Errorf("repo path required")
	}
	updated.Repo = config.ExpandHome(updated.Repo)
	updated.Kind = previous.Kind
	if updated.CodexNoDaemon == nil {
		updated.CodexNoDaemon = previous.CodexNoDaemon
	}

	if updated.NoWorktree != previous.NoWorktree || filepath.Clean(updated.Repo) != filepath.Clean(previous.Repo) {
		// Existing sessions were created under the old mode and repo: their
		// WorktreePath and Branch belong to the old one, and deleting them
		// under the changed setting would target the wrong path or repo.
		_ = a.Store.Reload() // another process may have added a session
		for _, s := range a.Store.All() {
			if s.Project == name {
				return fmt.Errorf("cannot change the repo or worktree mode while project %q has sessions — delete them first", name)
			}
		}
	}

	if previous.IsPlain() {
		if err := os.MkdirAll(updated.Repo, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", updated.Repo, err)
		}
		updated.BaseBranch = ""
		updated.BranchPrefix = ""
		updated.NoWorktree = false
	} else {
		if err := gitwt.IsRepo(updated.Repo); err != nil {
			return err
		}
		if updated.BaseBranch == "" {
			updated.BaseBranch = "main"
		}
	}

	a.Cfg.Projects[name] = updated
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.Projects[name] = previous
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetTheme persists the chosen theme name and appearance override to config,
// following the same reload -> mutate -> save idiom as UpdateProject.
func (a *App) SetTheme(theme, appearance string) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prevTheme, prevAppearance := a.Cfg.Theme, a.Cfg.Appearance
	a.Cfg.Theme = theme
	a.Cfg.Appearance = appearance
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.Theme = prevTheme
		a.Cfg.Appearance = prevAppearance
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// lastAgent is the agent a session gets when its create names none. Read
// from the file, not a.Cfg: another moomux process (a second TUI) may have
// remembered a newer one since this core last reloaded.
func (a *App) lastAgent() string {
	if fresh, err := config.Load(a.CfgPath); err == nil {
		return config.AgentName(fresh.LastAgent)
	}
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return config.AgentName(a.Cfg.LastAgent)
}

// rememberAgent stores agent as the default for the next session, following
// the same reload -> mutate -> save idiom as SetTheme. Every non-spawned
// create goes through it, so the remembered agent is the same in every
// front end.
func (a *App) rememberAgent(agent string) error {
	// The usual case is "same agent as last time": answer it from a plain
	// read, without holding the write lock over a parse.
	if fresh, err := config.Load(a.CfgPath); err == nil && fresh.LastAgent == agent {
		return nil
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	if a.Cfg.LastAgent == agent {
		return nil
	}
	prev := a.Cfg.LastAgent
	a.Cfg.LastAgent = agent
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.LastAgent = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetAutoSubmitDefault persists the remembered default for the new-session
// form's auto-submit toggle, following the same reload -> mutate -> save
// idiom as SetTheme.
func (a *App) SetAutoSubmitDefault(autoSubmit bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.AutoSubmitDefault
	a.Cfg.AutoSubmitDefault = autoSubmit
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.AutoSubmitDefault = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetSortRecentFirst persists the session list's sort mode (manual Order vs.
// most-recently-opened first), following the same reload -> mutate -> save
// idiom as SetTheme.
func (a *App) SetSortRecentFirst(recentFirst bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.SortRecentFirst
	a.Cfg.SortRecentFirst = recentFirst
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.SortRecentFirst = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetTailnetListen persists tailnet_listen, following the same reload ->
// mutate -> save idiom as SetSortRecentFirst, and reports whether this call
// is what changed it. Pair announces the moment this machine opened to the
// tailnet on that answer, so it is read from the reloaded file under the
// same hold of cfgMu as the save: two front ends pairing at once can't both
// say they turned it on.
func (a *App) SetTailnetListen(on bool) (changed bool, err error) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return false, fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.TailnetListen
	a.Cfg.TailnetListen = on
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.TailnetListen = prev
		return false, fmt.Errorf("save config: %w", err)
	}
	return prev != on, nil
}

// SetCompactDetail persists whether the detail panel trims itself to the
// fields most useful at a glance, following the same reload -> mutate ->
// save idiom as SetSortRecentFirst.
func (a *App) SetCompactDetail(compact bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.CompactDetail
	a.Cfg.CompactDetail = compact
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.CompactDetail = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetAutoTmux persists whether moomux always relaunches itself inside a
// dedicated tmux session on startup, following the same reload -> mutate ->
// save idiom as SetSortRecentFirst. Previously this was only ever set once,
// interactively, by promptAutoTmux in main.go before the TUI starts; this
// gives it a second, always-available entry point via the settings screen.
func (a *App) SetAutoTmux(autoTmux bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.AutoTmux
	a.Cfg.AutoTmux = autoTmux
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.AutoTmux = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetTerminalPane persists whether new tmux sessions get a shell pane beside
// the agent, following the same reload -> mutate -> save idiom as
// SetSortRecentFirst. Sessions already running keep the layout they have.
func (a *App) SetTerminalPane(on bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.NoTerminalPane
	a.Cfg.NoTerminalPane = !on
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.NoTerminalPane = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// SetAgentExcluded changes picker visibility while keeping an agent available
// for new sessions. Existing sessions and explicit launches are unaffected.
func (a *App) SetAgentExcluded(agent string, excluded bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	next := *a.Cfg
	next.SetAgentExcluded(agent, excluded)
	if excluded && !slices.ContainsFunc(agentOptionsTable, func(o config.AgentOption) bool {
		return !next.AgentExcluded(o.Name)
	}) {
		return errors.New("at least one agent must stay visible")
	}
	if err := config.Save(a.CfgPath, &next); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	*a.Cfg = next
	return nil
}

// SetModelExcluded adds agent's model id to, or removes it from, the list
// model pickers leave out (config.ExcludedModels).
func (a *App) SetModelExcluded(agent, id string, excluded bool) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	prev := a.Cfg.ExcludedModels
	a.Cfg.SetModelExcluded(agent, id, excluded)
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.ExcludedModels = prev
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

func (a *App) RemoveProject(name string) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	if _, ok := a.Cfg.Projects[name]; !ok {
		return fmt.Errorf("unknown project %q", name)
	}
	for _, s := range a.Store.All() {
		if s.Project == name {
			return fmt.Errorf("project %q still has sessions (incl. archived) — delete them first", name)
		}
	}
	saved := a.Cfg.Projects[name]
	delete(a.Cfg.Projects, name)
	// No folder cleanup here on purpose. The check above means this project
	// has no sessions left, so it contributes nothing to which folders are
	// memberless — a sweep would delete every globally-empty folder,
	// including one the user just created in the overlay for a project they
	// are not touching. A memberless folder costs nothing either: it draws
	// no header (BuildRows emits one only where the folder has members in
	// that project), it sits in the Folders overlay showing (0), and d
	// deletes it there deliberately.
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		a.Cfg.Projects[name] = saved
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// RenameProject renames a project in the config, in every one of its
// sessions, and in its userscripts directory. It leaves session IDs,
// worktree folders, branches and tmux sessions alone, so live sessions keep
// running untouched. It refuses a name that is taken, and while a create
// in this process is still running for the old name.
//
// Three files change in turn: userscripts, config, sessions. A failure
// undoes the earlier steps, best-effort.
func (a *App) RenameProject(oldName, newName string) error {
	if oldName == newName {
		return nil
	}
	if !projectNameRE.MatchString(newName) {
		return fmt.Errorf("project name must start with a letter or digit and use only letters, digits, '.', '_' or '-'")
	}
	if userscript.IsEvent(newName) {
		return fmt.Errorf("%q is reserved for userscripts", newName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	p, ok := a.Cfg.Projects[oldName]
	if !ok {
		return fmt.Errorf("unknown project %q", oldName)
	}
	if _, exists := a.Cfg.Projects[newName]; exists {
		return fmt.Errorf("project %q already exists", newName)
	}
	a.nameMu.Lock()
	defer a.nameMu.Unlock()
	for id := range a.reservedNames {
		if strings.HasPrefix(id, oldName+":") {
			return fmt.Errorf("a session is still being created in %q — try again when it is done", oldName)
		}
	}

	if err := userscript.MoveProject(home, oldName, newName); err != nil {
		return fmt.Errorf("move userscripts: %w", err)
	}
	prevProjects, prevOrder := maps.Clone(a.Cfg.Projects), slices.Clone(a.Cfg.Order)
	restoreConfig := func() {
		a.Cfg.Projects, a.Cfg.Order = prevProjects, prevOrder
		_ = config.Save(a.CfgPath, a.Cfg)
		_ = userscript.MoveProject(home, newName, oldName)
	}
	a.Cfg.Projects = maps.Clone(prevProjects)
	delete(a.Cfg.Projects, oldName)
	a.Cfg.Projects[newName] = p
	a.Cfg.Order = slices.Clone(prevOrder)
	if i := slices.Index(a.Cfg.Order, oldName); i >= 0 {
		a.Cfg.Order[i] = newName
	}
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		restoreConfig()
		return fmt.Errorf("save config: %w", err)
	}
	if err := a.Store.RenameProject(oldName, newName); err != nil {
		restoreConfig()
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// validScriptProject requires project to be "" (every project) or a
// configured project, so a client can't create scopes for names that
// don't exist.
func (a *App) validScriptProject(project string) (string, error) {
	if project != "" {
		if _, ok := a.project(project); !ok {
			return "", fmt.Errorf("unknown project %q", project)
		}
	}
	return os.UserHomeDir()
}

// Userscripts lists the global scripts and project's.
func (a *App) Userscripts(project string) ([]userscript.Script, error) {
	home, err := a.validScriptProject(project)
	if err != nil {
		return nil, err
	}
	return userscript.List(home, project)
}

func (a *App) ReadUserscript(project, event, name string) ([]byte, error) {
	home, err := a.validScriptProject(project)
	if err != nil {
		return nil, err
	}
	return userscript.Read(home, project, event, name)
}

func (a *App) WriteUserscript(project, event, name string, data []byte) error {
	home, err := a.validScriptProject(project)
	if err != nil {
		return err
	}
	return userscript.Write(home, project, event, name, data)
}

func (a *App) DeleteUserscript(project, event, name string) error {
	home, err := a.validScriptProject(project)
	if err != nil {
		return err
	}
	return userscript.Delete(home, project, event, name)
}

// pathWithin reports whether path is strictly inside root.
func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// trashDir is where moveToTrash parks a checkout while it's being removed.
func (a *App) trashDir() string { return filepath.Join(a.WorktreeRoot, ".trash") }

// moveToTrash renames a linked worktree checkout out of its place and
// removes it in the background, so DeleteSession doesn't wait on `git
// worktree remove` unlinking every file in it — node_modules and build
// output made that seconds per session. git still unregisters it afterwards:
// `remove --force --force` accepts a checkout that's gone, locked or not.
// EmptyTrash finishes any removal a process quit before completing.
//
// Only a linked worktree (.git is a file) under WorktreeRoot is moved. A
// .git directory is a real repository, which RemoveWorktree refuses to
// delete, and this must not route around that. Anything not moved is left
// for RemoveWorktree's slower path.
func (a *App) moveToTrash(wt string) {
	if !pathWithin(a.WorktreeRoot, wt) {
		return
	}
	if info, err := os.Lstat(filepath.Join(wt, ".git")); err != nil || info.IsDir() {
		return
	}
	if err := os.MkdirAll(a.trashDir(), 0o755); err != nil {
		return
	}
	dir, err := os.MkdirTemp(a.trashDir(), filepath.Base(wt)+"-")
	if err != nil {
		return
	}
	if err := os.Rename(wt, filepath.Join(dir, "wt")); err != nil {
		slog.Warn("trash worktree", "path", wt, "err", err)
		_ = os.Remove(dir)
		return
	}
	a.trashWG.Add(1)
	go func() {
		defer a.trashWG.Done()
		_ = os.RemoveAll(dir)
	}()
}

// WaitTrash blocks until moveToTrash's background removals have finished. Tests
// call it before their TempDir cleanup, which would otherwise race them.
func (a *App) WaitTrash() { a.trashWG.Wait() }

// EmptyTrash removes whatever moveToTrash's background removals left behind
// when the process running them exited first.
func (a *App) EmptyTrash() { _ = os.RemoveAll(a.trashDir()) }

// WorktreeStatus reports id's worktree as dirty (uncommitted changes) and/or
// unpushed (commits missing from its upstream, including no upstream at all).
// ok is false when status can't be determined (unknown session, or the
// worktree isn't a git repo), in which case dirty/unpushed are meaningless.
func (a *App) WorktreeStatus(id string) (dirty, unpushed, ok bool) {
	s, exists := a.Store.Get(id)
	if !exists {
		return false, false, false
	}
	if s.Branch != "" && a.dueForFetch(id) && a.Git.HasRemote(s.WorktreePath, "origin") {
		_ = a.Git.Fetch(s.WorktreePath, s.Branch) // best-effort
	}
	clean, err := a.Git.IsWorktreeClean(s.WorktreePath)
	if err != nil {
		return false, false, false
	}
	hasUnpushed, err := a.Git.HasUnpushedCommits(s.WorktreePath)
	if err != nil {
		return !clean, false, true
	}
	return !clean, hasUnpushed, true
}

// ChangeSummary reports counts to back the delete-confirmation dialog's
// warning detail: how many files have uncommitted changes and how many
// commits are unpushed. Separate from WorktreeStatus (rather than folding
// the counts in there) since it's only fetched on-demand when the delete
// dialog opens, not on WorktreeStatus's routine per-session polling tick.
// ok is false when it can't be determined.
func (a *App) ChangeSummary(id string) (filesChanged, unpushedCommits int, ok bool) {
	s, exists := a.Store.Get(id)
	if !exists {
		return 0, 0, false
	}
	files, err := a.Git.FilesChangedCount(s.WorktreePath)
	if err != nil {
		return 0, 0, false
	}
	commits, err := a.Git.UnpushedCommitCount(s.WorktreePath)
	if err != nil {
		return files, 0, false
	}
	return files, commits, true
}

// PRStatus reports the merge/CI status of id's attached PR. ok is false when
// the session has no PR attached, or the lookup fails (gh not installed, not
// authenticated, or the PR can't be resolved).
func (a *App) PRStatus(id string) (prstatus.Info, bool) {
	s, exists := a.Store.Get(id)
	if !exists || a.PR == nil {
		return prstatus.Info{}, false
	}
	// An untagged session resolves its PR from the branch in its own
	// worktree (dir only matters for that form), so `moomux tag -pr` is an
	// override rather than the only way one ever gets attached: a PR opened
	// from another machine, or from the GitHub web UI, is picked up just the
	// same. A ticket link in the PR's title or body is picked up alongside
	// it — including for a session that already had its PR tagged but no
	// ticket, since the lookup returns both either way.
	dir := ""
	if s.PR == "" {
		dir = s.WorktreePath
	}
	tagged := s.PR
	pr, err := a.PR.Fetch(dir, s.PR)
	if err != nil {
		return prstatus.Info{}, false
	}
	// gh matches a branch name against closed and merged PRs too, so a
	// reused branch name resolves whatever shipped under it last time. Only
	// an OPEN PR is worth adopting; a tagged PR (s.PR != "") still reports
	// MERGED/CLOSED, which is the point of tagging it.
	if s.PR == "" && pr.State != "OPEN" {
		return prstatus.Info{}, false
	}
	// The gh call above can take seconds. Decide from the session as it is
	// now, not as it was before: a `moomux tag` landed meanwhile must not be
	// overwritten with the stale copy, and a PR tagged meanwhile means this
	// answer is for the wrong one.
	s, exists = a.Store.Get(id)
	if !exists || s.PR != tagged {
		return prstatus.Info{}, false
	}
	// Only ever fill a blank field: a value someone set by hand (or a
	// ticket deliberately re-pointed) outranks anything inferred here.
	ticket := s.Ticket
	if ticket == "" {
		ticket = pr.Ticket
	}
	if s.PR != pr.URL || s.Ticket != ticket {
		if _, err := a.SetSessionTags(s.ID, ticket, pr.URL); err != nil {
			return prstatus.Info{}, false
		}
	}
	return pr.Info, true
}

// branchToKeep returns a hint, non-empty when deleting s's branch could lose
// commits that exist nowhere else. It must run before the worktree is moved
// or removed. Two cases: the worktree has switched to another branch (the
// delete dialog measured that one, not s.Branch), and a branch whose
// upstream was pruned with commits no remote ref contains.
func (a *App) branchToKeep(repo string, s session.Session) string {
	if !s.NewBranch || s.Branch == "" {
		return ""
	}
	if cur, err := a.Git.CurrentBranch(s.WorktreePath); err == nil && cur != "" && cur != s.Branch {
		return fmt.Sprintf("kept branch %s: the worktree had %s checked out, so its commits were never checked", s.Branch, cur)
	}
	if a.Git.UpstreamPruned(repo, s.Branch) {
		if n, err := a.Git.CommitsNotOnRemote(repo, s.Branch); err != nil || n > 0 {
			return fmt.Sprintf("kept branch %s: its upstream is gone and it may have commits no remote has", s.Branch)
		}
	}
	return ""
}

// DeleteSession removes the session's worktree, branch, and store entry,
// and closes the terminal tab it was open in (see closeTermTab). The
// returned hint, when non-empty, is a user-facing message worth surfacing
// (currently: output printed by worktree-delete userscripts).
func (a *App) DeleteSession(id string) (string, error) {
	unlock, err := a.lockLifecycle(id)
	if err != nil {
		return "", err
	}
	defer unlock()
	s, ok := a.Store.Get(id)
	if !ok {
		return "", fmt.Errorf("unknown session %q", id)
	}
	// Checked here rather than in each front end, so the Mac app and any
	// other IPC client can't delete a protected session either.
	if s.Protected {
		return "", fmt.Errorf("%s is protected from deletion — turn it off in edit session first", s.Name)
	}
	// cleanupErr is recorded rather than returned immediately: Store.Delete
	// below must still run even when tmux or git cleanup fails, or the user
	// is left with a session record they asked to delete but can never clear
	// because its worktree/tmux side is already gone or broken (see
	// KillTmux for the same pattern).
	var cleanupErr error
	if has, _ := a.Tmux.HasSession(s.TmuxSession); has {
		if err := a.Tmux.KillSession(s.TmuxSession); err != nil {
			cleanupErr = fmt.Errorf("tmux kill-session: %w", err)
		}
	}
	var hint string
	if proj, ok := a.project(s.Project); ok {
		if proj.UsesWorktree() {
			if home, err := os.UserHomeDir(); err != nil {
				slog.Warn("userscript run skipped", "err", err)
			} else {
				for _, w := range userscript.RunWorktreeDelete(home, userscript.Env{
					Project:  s.Project,
					Worktree: s.WorktreePath,
					Repo:     proj.Repo,
					Branch:   s.Branch,
				}) {
					slog.Warn("userscript", "warning", w)
					hint = JoinHints(hint, w)
				}
			}
			if samePath(s.WorktreePath, proj.Repo) || !pathWithin(a.WorktreeRoot, s.WorktreePath) {
				// Not a checkout moomux made: removing it could wipe the
				// real repo or the user's own folder.
				hint = JoinHints(hint, fmt.Sprintf("left %s on disk: it is not a moomux worktree", s.WorktreePath))
			} else {
				keepBranch := a.branchToKeep(proj.Repo, s)
				a.moveToTrash(s.WorktreePath)
				if err := a.Git.RemoveWorktree(proj.Repo, s.WorktreePath); err != nil {
					if cleanupErr == nil {
						cleanupErr = fmt.Errorf("remove worktree: %w", err)
					}
				} else if s.NewBranch && s.Branch != "" {
					if keepBranch != "" {
						hint = JoinHints(hint, keepBranch)
					} else {
						_ = a.Git.DeleteBranch(proj.Repo, s.Branch)
					}
				}
			}
		}
	} else if pathWithin(a.WorktreeRoot, s.WorktreePath) {
		// Project gone from config (e.g. hand-edited TOML). Only clean up
		// paths moomux itself created — for plain/no-worktree sessions
		// WorktreePath is the user's real project folder, and deleting it
		// here would wipe their repo.
		_ = os.RemoveAll(s.WorktreePath)
	}
	if err := a.Store.Delete(id); err != nil && cleanupErr == nil {
		cleanupErr = err
	}
	if err := a.pruneFolderIfEmpty(s.Folder); err != nil && cleanupErr == nil {
		cleanupErr = err
	}
	a.forgetFetch(id)
	return hint, cleanupErr
}
