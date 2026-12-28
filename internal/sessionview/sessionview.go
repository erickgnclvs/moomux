// Package sessionview turns the raw agent-activity stream into the state a
// front end actually renders.
//
// Everything here used to live in internal/tui, which meant every client —
// the TUI, the Mac app, anything else that speaks internal/ipc — had to
// re-derive it: join the watcher's path-keyed states against tmux liveness
// to get "parked", run its own git/PR status cache with its own staleness
// policy, scan the agent's own logs for a session's first prompt, and keep
// the tmux window titles in step with agent state. Two front ends attached
// at once did all of that twice, from two different code bases, and drifted
// (the served quip was picked from the raw state while the TUI's was picked
// from the effective one, so a parked session's cow said it was working).
//
// So the core does it once and hands out finished Views. Same shape whether
// it's read in-process (the local TUI) or over the socket — internal/ipc
// serializes Snapshot as-is.
package sessionview

import (
	"context"
	"hash/fnv"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/updatecheck"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/watcher"
	"github.com/erickgnclvs/moomux/internal/whatsnew"
)

// View is everything about one session that isn't stored on the session
// itself: what it's doing, and what that costs a subprocess to find out.
//
// State is the *effective* state — tmux liveness is already folded in, so a
// session whose tmux window is gone reads Parked here regardless of what
// its agent last wrote to its own log. Clients render this; they don't
// recompute it.
type View struct {
	// Chat is the access a client can offer when opening the session.
	Chat string `json:"chat,omitempty"`
	// A reader can ask the host to check reply support for the open thread.
	CheckChatReply bool          `json:"check_chat_reply,omitempty"`
	ID             string        `json:"id"`
	State          watcher.State `json:"state"`
	Label          string        `json:"label"`
	Quip           string        `json:"quip"`
	// Prompt is the session's first prompt: the one captured at creation
	// time, or — for a session moomux didn't start, or one created before
	// that was captured — the one recovered from the agent's own logs.
	Prompt string `json:"prompt,omitempty"`
	// GitOK is false when the worktree's status couldn't be determined (not
	// a git repo, or simply not checked yet), in which case Dirty and
	// Unpushed are meaningless.
	GitOK    bool `json:"git_ok,omitempty"`
	Dirty    bool `json:"dirty,omitempty"`
	Unpushed bool `json:"unpushed,omitempty"`
	// PR is the attached pull request's merge/CI status, nil when the
	// session has no PR or it couldn't be looked up.
	PR *prstatus.Info `json:"pr,omitempty"`
}

// Snapshot is the session list and the full set of views, as of PollTime.
// Absolute state, never a delta — a client that misses one loses nothing.
//
// Sessions is in display order, so a client renders the slice as it comes
// and looks up Views by id. Order is served rather than derived because it
// was only half the core's to begin with: Sessions() applied the manual
// order or the recent-first sort, but the "sessions with a live tmux window
// float to the top" tiebreak was applied per client, off each client's own
// liveness map — so two front ends could list the same project in different
// orders. Clients filter (by project, by archived) and render; they don't
// sort. Streaming it also takes the session list off the render path: it
// used to be a store re-read, or a whole socket round trip, on every single
// keystroke — once per Update and again per View.
//
// Err is the underlying watcher's scan error, as a string: it crosses the
// socket, and an error value doesn't survive JSON.
type Snapshot struct {
	Sessions []session.Session `json:"sessions"`
	Views    map[string]View   `json:"views"`
	// Rows is Sessions laid out as display rows — folder headers spliced
	// in, members grouped under them — keyed by project, since every client
	// renders one project at a time (a panel, or the whole list). Same
	// reasoning as Sessions' order: grouping is derived once here instead of
	// once per front end. See BuildRows.
	Rows map[string][]Row `json:"rows,omitempty"`
	// FolderRows is the same sessions laid out folder-first — folder,
	// then project, then session — for a client that groups that way. One
	// global list rather than a map keyed by anything: folders are a global
	// namespace now, and the whole point of the layout is that a folder's
	// members span projects. See BuildFolderRows.
	FolderRows []FolderRow `json:"folder_rows,omitempty"`
	// Cfg is the core's config as of PollTime: projects, the folder table,
	// theme, and the display settings. It rides the stream for the same
	// reason everything else here does — a front end that only learned
	// about config changes it made itself went stale the moment a *second*
	// front end added a project or switched the theme, and stayed stale
	// until it was restarted.
	//
	// A pointer so a Snapshot built without one (the error-only snapshot
	// ipc.Client emits when the connection drops, and every test literal)
	// reads as "no answer" rather than as an empty config a client would
	// dutifully apply over the real one.
	Cfg *config.Config `json:"cfg,omitempty"`
	// Usage is Claude quota usage from agent-usage's usage.json, absent when
	// there is nothing to draw (no file, no quota, or idle). See
	// internal/usage.
	Usage            *usage.Usage `json:"usage,omitempty"`
	CodexUsage       *usage.Usage `json:"codex_usage,omitempty"`
	AntigravityUsage *usage.Usage `json:"antigravity_usage,omitempty"`
	// UsageSetup says why Usage is omitted (usage.NotInstalled et al.), so a
	// client can tell the user how to turn it on; empty whenever Usage is set.
	UsageSetup string `json:"usage_setup,omitempty"`
	// Agents is App.AgentOptions as of PollTime. It rides the stream because
	// claude's, codex's and antigravity's models come from agent-usage's
	// models.json, which changes under a running core (hourly, and first
	// appears minutes after install). Absent (an older core, the error-only
	// snapshot) means "no answer": keep the last one.
	Agents []config.AgentOption `json:"agents,omitempty"`
	// UpdateAvailable is set when GitHub Releases has a version newer than
	// the one this core runs; absent otherwise (up to date, a dev build, or
	// the check hasn't answered yet), so absent means nothing to draw.
	UpdateAvailable *UpdateInfo `json:"update_available,omitempty"`
	// WhatsNew is the release notes baked into this core's build; absent for
	// a build without any. It never changes while the core runs.
	WhatsNew *whatsnew.Notes `json:"whats_new,omitempty"`
	PollTime time.Time       `json:"poll_time"`
	Err      string          `json:"err,omitempty"`
}

// UpdateInfo is a pending update, both versions without the "v" prefix.
type UpdateInfo struct {
	Current string `json:"current"`
	Latest  string `json:"latest"`
}

// updateCheckInterval is how often a long-running core re-polls GitHub
// Releases, so one left up for days still notices new versions.
const updateCheckInterval = 1 * time.Hour

// Source is a stream of Snapshots. Implemented by Watcher (the real thing,
// in-process) and by ipc.Client (the same stream, over a socket), so the TUI
// can't tell which end of the wire it's on.
type Source interface {
	Run(ctx context.Context, out chan<- Snapshot)
	// Nudge asks for a snapshot now rather than at the next tick, for the
	// moments where waiting a whole interval is visible: a session just
	// created, or just parked. Cheap and idempotent — a Nudge with nothing
	// to report just re-sends what the last tick would have.
	Nudge()
}

// Core is the slice of the orchestration core a Watcher needs. *app.App
// satisfies it.
type Core interface {
	Sessions() []session.Session
	// ConfigSnapshot is the whole config as of now, cloned so the Watcher
	// can hold it while the core mutates. It supplies the project list (the
	// only thing that knows about a project whose sessions have all been
	// deleted, and the order BuildFolderRows lists project subheaders in),
	// the global folder table, and everything else a client renders from
	// config — see Snapshot.Cfg.
	ConfigSnapshot() config.Config
	TmuxStates() map[string]watcher.State
	WorktreeStatus(id string) (dirty, unpushed, ok bool)
	PRStatus(id string) (prstatus.Info, bool)
	SetSessionStatusTitle(id string, st watcher.State) error
}

// DefaultInterval is how often a Watcher re-checks tmux liveness and
// re-emits. The raw watcher is event-driven, but tmux windows die without
// producing an event, so this is the floor on noticing a parked session.
const DefaultInterval = 2 * time.Second

// Watcher is the real Source: it runs a raw watcher.Watcher, joins its
// output with tmux liveness, and maintains the caches for everything that
// costs a subprocess (git status, `gh pr view`, agent-log prompt scans).
//
// One goroutine owns all of that state — the run loop. Background fetches
// report back through a channel rather than writing the caches themselves,
// so there are no locks here and no chance of a client observing a half
// -applied refresh.
type Watcher struct {
	Core Core
	// Raw is the agent-activity watcher whose path-keyed states get joined
	// with tmux liveness here.
	Raw watcher.Watcher
	// Home is the user's home directory, where the agents keep the logs a
	// first prompt is recovered from. Empty disables prompt recovery.
	Home string
	// Interval defaults to DefaultInterval.
	Interval time.Duration
	// Usage, when set, is read into every snapshot. Owned by the run loop.
	Usage *usage.Reader
	// Version is the running binary's version. Empty disables the update
	// check; a non-release value ("dev") never reports an update.
	Version string
	// Latest fetches the newest release tag; defaults to updatecheck.Latest.
	Latest func(context.Context) (string, error)
	// UpdateEvery defaults to updateCheckInterval.
	UpdateEvery time.Duration

	// WhatsNew is copied into every snapshot.
	WhatsNew *whatsnew.Notes
	// Agents, when set, is called for every snapshot's Agents.
	Agents func() []config.AgentOption

	// latest is the newest release tag seen, owned by the run loop.
	latest string

	nudgeOnce sync.Once
	nudgeCh   chan struct{}
	// titleCh serializes tmux window renames onto one goroutine. A goroutine
	// per emit could deliver two renames out of order (Working then
	// NeedsInput arriving reversed), and w.titles already records the newer
	// state — so the window would keep the older title for good.
	titleCh chan map[string]watcher.State

	// Everything below is owned by the run loop.
	states  map[string]watcher.State // by worktree path, cumulative; see Run
	live    map[string]watcher.State // by session id
	git     map[string]gitEntry      // by session id
	pr      map[string]prEntry       // by session id
	prompts map[string]promptEntry   // by session id
	titles  map[string]watcher.State // last state pushed as each session's tmux window title
	pending map[fetchKey]bool        // fetches in flight, so a slow one isn't re-issued every tick
	// resolved caches each worktree path's symlink-resolved form: agents
	// record the physical cwd, so a worktree reached through a symlink would
	// otherwise never match its agent's path.
	resolved     map[string]string
	aliveRunning bool // a liveness poll is in flight; owned by the run loop
	lastErr      string
	// sessions is the list the last build() read, reused by schedule() so
	// one pass costs one Sessions() call rather than two.
	sessions []session.Session
}

type gitEntry struct {
	dirty, unpushed, ok bool
	checkedAt           time.Time
	// parked is whether the session was parked when the check started.
	parked bool
}

type prEntry struct {
	info      prstatus.Info
	ok        bool
	checkedAt time.Time
	// url is the PR the entry was fetched for, so a session re-pointed at a
	// new PR is not treated as finished because the old one merged.
	url string
}

// A merged or closed PR can stop polling once its timed checks have finished.
func (p prEntry) done(url string) bool {
	if !p.ok || p.url != url || (p.info.State != "MERGED" && p.info.State != "CLOSED") {
		return false
	}
	for _, check := range p.info.Checks {
		if check.CompletedAt == nil {
			return false
		}
	}
	return true
}

type promptEntry struct {
	text string
	// agent the text was recovered from. A first prompt is read out of that
	// agent's own logs, so switching a session's agent invalidates it —
	// without this, a session moved from claude to codex kept showing the
	// claude-log prompt for the life of the process.
	agent     string
	checkedAt time.Time
}

type fetchKind int

const (
	fetchGit fetchKind = iota
	fetchPR
	fetchPrompt
)

type fetchKey struct {
	kind fetchKind
	id   string
}

// result is one completed background fetch, applied by the run loop.
type result struct {
	key    fetchKey
	git    gitEntry
	pr     prEntry
	prompt promptEntry
}

func (w *Watcher) nudger() chan struct{} {
	w.nudgeOnce.Do(func() { w.nudgeCh = make(chan struct{}, 1) })
	return w.nudgeCh
}

// Nudge implements Source.
func (w *Watcher) Nudge() {
	select {
	case w.nudger() <- struct{}{}:
	default: // one pending nudge is as good as ten
	}
}

// Run streams snapshots until ctx is cancelled.
//
// A complete raw snapshot replaces the state map: watcher.MultiWatcher
// emits the full merge of every sub-watcher, so a path that vanished (an
// agent that exited mid-turn) must vanish here too. An Incomplete snapshot (a
// source that could not be read) is merged into the previous map instead.
func (w *Watcher) Run(ctx context.Context, out chan<- Snapshot) {
	w.states = map[string]watcher.State{}
	w.live = nil
	w.git = map[string]gitEntry{}
	w.pr = map[string]prEntry{}
	w.prompts = map[string]promptEntry{}
	w.titles = map[string]watcher.State{}
	w.pending = map[fetchKey]bool{}

	interval := w.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}

	raw := make(chan watcher.Snapshot, 8)
	if w.Raw != nil {
		go w.Raw.Run(ctx, raw)
	}
	results := make(chan result, 32)
	alive := make(chan map[string]watcher.State, 1)
	w.titleCh = make(chan map[string]watcher.State, 8)
	go w.pushTitles(ctx)
	latest := make(chan string, 1)
	if w.Version != "" {
		go w.pollLatest(ctx, latest)
	}

	tick := time.NewTicker(interval)
	defer tick.Stop()
	nudge := w.nudger()

	// A raw snapshot can arrive far more often than interval (the darwin
	// watchers are fsevents-driven), and re-listing tmux sessions on each
	// one would be a subprocess per file write. Liveness is refreshed on
	// the ticker and on an explicit nudge instead.
	w.refreshAlive()
	w.emit(ctx, out)
	// Start the first status sweep now rather than at the first tick: every
	// session is "never checked" at this point, and waiting a whole interval
	// to begin means a front end renders its first frames with no git or PR
	// status at all.
	w.schedule(ctx, results)

	for {
		select {
		case <-ctx.Done():
			return
		case snap := <-raw:
			prevStates, prevErr := w.states, w.lastErr
			if snap.Incomplete {
				w.states = maps.Clone(prevStates)
			} else {
				w.states = map[string]watcher.State{}
			}
			for path, st := range snap.States {
				w.states[path] = st
			}
			w.lastErr = ""
			if snap.Err != nil {
				w.lastErr = snap.Err.Error()
			}
			// The fsevents watcher re-sends identical snapshots about twice
			// a second; each emit is a store reload, a config clone and a
			// JSON snapshot per client, so skip the ones that say nothing new.
			if w.lastErr == prevErr && maps.Equal(w.states, prevStates) {
				continue
			}
			w.emit(ctx, out)
		case <-tick.C:
			w.pollAlive(ctx, alive)
		case <-nudge:
			w.pollAlive(ctx, alive)
		case live := <-alive:
			w.aliveRunning = false
			if live != nil {
				w.live = live
			}
			w.emit(ctx, out)
		case w.latest = <-latest:
			w.emit(ctx, out)
		case r := <-results:
			w.apply(r)
			// Drain whatever else landed in the same instant, so a burst of
			// completed fetches costs one snapshot rather than one each.
		drain:
			for {
				select {
				case r := <-results:
					w.apply(r)
				default:
					break drain
				}
			}
			w.emit(ctx, out)
		}
		w.schedule(ctx, results)
	}
}

// pushTitles renames tmux windows in the order emit produced them, one at a
// time. Renaming shells out, so it can't run on the run loop.
// pollLatest reports the newest release tag now and then every UpdateEvery.
// A failed check (offline, rate-limited) sends nothing; the last answer stands.
func (w *Watcher) pollLatest(ctx context.Context, out chan<- string) {
	fetch := w.Latest
	if fetch == nil {
		fetch = updatecheck.Latest
	}
	every := w.UpdateEvery
	if every <= 0 {
		every = updateCheckInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if tag, err := fetch(ctx); err == nil {
			select {
			case out <- tag:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

func (w *Watcher) pushTitles(ctx context.Context) {
	for {
		select {
		case changed := <-w.titleCh:
			for id, st := range changed {
				_ = w.Core.SetSessionStatusTitle(id, st)
			}
		case <-ctx.Done():
			return
		}
	}
}

func (w *Watcher) apply(r result) {
	delete(w.pending, r.key)
	switch r.key.kind {
	case fetchGit:
		// Two fetches for the same session can resolve out of order (the
		// delete dialog's on-demand check racing a routine refresh) — never
		// let an older answer clobber a newer one.
		if cur, ok := w.git[r.key.id]; ok && !r.git.checkedAt.After(cur.checkedAt) {
			return
		}
		w.git[r.key.id] = r.git
	case fetchPR:
		cur, ok := w.pr[r.key.id]
		if ok && !r.pr.checkedAt.After(cur.checkedAt) {
			return
		}
		// A transient gh failure must not blank a badge that was showing:
		// keep the last good answer for the same PR and retry on schedule.
		if ok && cur.ok && !r.pr.ok && cur.url == r.pr.url {
			cur.checkedAt = r.pr.checkedAt
			r.pr = cur
		}
		w.pr[r.key.id] = r.pr
	case fetchPrompt:
		w.prompts[r.key.id] = r.prompt
	}
}

// pollAlive asks tmux for liveness off the run loop: a hung tmux server
// takes up to its 10s timeout per call, and the loop must keep serving raw
// snapshots and fetch results meanwhile. One poll runs at a time; a request
// made while one is in flight is covered by it.
func (w *Watcher) pollAlive(ctx context.Context, out chan<- map[string]watcher.State) {
	if w.Core == nil || w.aliveRunning {
		return
	}
	w.aliveRunning = true
	go func() {
		select {
		case out <- w.Core.TmuxStates():
		case <-ctx.Done():
		}
	}()
}

func (w *Watcher) refreshAlive() {
	if w.Core == nil {
		return
	}
	// A failed poll must not park every session and then re-announce
	// every pending question as a new request on recovery.
	if live := w.Core.TmuxStates(); live != nil {
		w.live = live
	}
}

// stateOf is the join this package exists for: with tmux gone, whatever the
// agent last wrote to its own session log is stale, so the session is
// parked no matter what that log says.
func (w *Watcher) stateOf(s session.Session) watcher.State {
	st, live := w.live[s.ID]
	if !live {
		return watcher.Parked
	}
	if st != watcher.Unknown {
		return st
	}
	if s.Conversation != nil {
		// Path-keyed logs can belong to the conversation StartFresh replaced.
		// The core supplies identity-scoped state for these sessions.
		return watcher.Unknown
	}
	if st, ok := w.states[s.WorktreePath]; ok {
		return st
	}
	return w.states[w.resolve(s.WorktreePath)]
}

// resolve returns path with symlinks evaluated, cached per path. A failure
// (worktree not on disk yet) is not cached, so it is retried next time.
func (w *Watcher) resolve(path string) string {
	if r, ok := w.resolved[path]; ok {
		return r
	}
	r, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	if w.resolved == nil {
		w.resolved = map[string]string{}
	}
	w.resolved[path] = r
	return r
}

// emit sends a snapshot and pushes any tmux window titles that went stale
// with it. Renaming a window is a tmux subprocess, so it happens off this
// goroutine — the run loop must not block on it.
func (w *Watcher) emit(ctx context.Context, out chan<- Snapshot) {
	snap, changedTitles := w.build()
	if len(changedTitles) > 0 && w.titleCh != nil {
		select {
		case w.titleCh <- changedTitles:
		case <-ctx.Done():
		}
	}
	select {
	case out <- snap:
	case <-ctx.Done():
	}
}

// build assembles the current snapshot, prunes caches for sessions that no
// longer exist, and reports which sessions' tmux window titles no longer
// match their state.
func (w *Watcher) build() (Snapshot, map[string]watcher.State) {
	sessions := w.Core.Sessions()
	w.sessions = sessions
	views := make(map[string]View, len(sessions))
	live := make(map[string]bool, len(sessions))
	changedTitles := map[string]watcher.State{}

	// One read of the config, not one per thing derived from it: the order,
	// the rows a client renders, and the Cfg it renders them under have to
	// agree.
	cfg := w.Core.ConfigSnapshot()

	// Pinned sessions first, each group keeping the order Sessions() gave
	// it: the input is already in base order, so this is just a stable
	// partition. In manual order liveness plays no part: a parked session
	// sat below every live one regardless of its stored order, so dragging
	// it among live sessions persisted the move but drew it straight back
	// to the bottom. Recent-first has no drag to protect, so there live
	// sessions go above parked ones within each group.
	rank := func(s session.Session) int {
		r := 0
		if !s.Pinned {
			r += 2
		}
		if cfg.SortRecentFirst && w.stateOf(s) == watcher.Parked {
			r++
		}
		return r
	}
	ordered := slices.Clone(sessions)
	slices.SortStableFunc(ordered, func(a, b session.Session) int { return rank(a) - rank(b) })

	for _, s := range sessions {
		live[s.ID] = true
		st := w.stateOf(s)
		v := View{ID: s.ID, State: st, Label: Label(st), Quip: Quip(s.ID, st)}
		if st != watcher.Parked && !s.Archived {
			switch s.AgentName() {
			case "claude":
				v.Chat = "interactive"
			case "codex":
				v.Chat = "read-only"
				v.CheckChatReply = s.Conversation == nil
			}
		}
		// The prompt captured at creation wins: it is the session's real
		// first prompt. The agent's log is only the fallback (a session
		// made without a prompt, or resumed on an existing branch). The
		// agent prunes old logs, and once the original conversation's log
		// is gone the scan returns some later conversation's first prompt.
		if s.Prompt != "" {
			v.Prompt = s.Prompt
		} else if p := w.prompts[s.ID]; p.text != "" && p.agent == s.AgentName() {
			v.Prompt = p.text
		}
		if g, ok := w.git[s.ID]; ok {
			v.GitOK, v.Dirty, v.Unpushed = g.ok, g.dirty, g.unpushed
		}
		if p, ok := w.pr[s.ID]; ok && p.ok {
			info := p.info
			v.PR = &info
		}
		views[s.ID] = v

		if prev, ok := w.titles[s.ID]; !ok || prev != st {
			w.titles[s.ID] = st
			changedTitles[s.ID] = st
		}
	}

	w.prune(sessions, live)

	folders := cfg.Folders
	projects := cfg.OrderedProjectNames()
	known := projectsOf(ordered, projects)
	rows := make(map[string][]Row, len(known))
	for project := range known {
		rows[project] = BuildRows(ordered, folders, project)
	}

	now := time.Now()
	var u, codex, antigravity *usage.Usage
	var setup string
	if w.Usage != nil {
		u, setup = w.Usage.Read(now)
		codex, _ = w.Usage.ReadAgent(now, "codex")
		antigravity, _ = w.Usage.ReadAgent(now, "antigravity")
	}
	var agents []config.AgentOption
	if w.Agents != nil {
		agents = w.Agents()
	}
	var upd *UpdateInfo
	if updatecheck.Newer(w.Version, w.latest) {
		upd = &UpdateInfo{
			Current: strings.TrimPrefix(w.Version, "v"),
			Latest:  strings.TrimPrefix(w.latest, "v"),
		}
	}
	snap := Snapshot{
		UpdateAvailable:  upd,
		WhatsNew:         w.WhatsNew,
		Usage:            u,
		CodexUsage:       codex,
		AntigravityUsage: antigravity,
		UsageSetup:       setup,
		Agents:           agents,
		Sessions:         ordered,
		Views:            views,
		Rows:             rows,
		FolderRows:       BuildFolderRows(ordered, folders, projects),
		Cfg:              &cfg,
		PollTime:         now,
		Err:              w.lastErr,
	}
	return snap, changedTitles
}

// prune drops per-session bookkeeping for sessions that no longer exist.
// Without it every map here grows for the life of the process, holding on
// to whole prompt strings for sessions deleted hours ago.
func (w *Watcher) prune(sessions []session.Session, live map[string]bool) {
	livePaths := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		livePaths[s.WorktreePath] = true
		livePaths[w.resolve(s.WorktreePath)] = true
	}
	for p := range w.resolved {
		if !livePaths[p] {
			delete(w.resolved, p)
		}
	}
	for path := range w.states {
		if !livePaths[path] {
			delete(w.states, path)
		}
	}
	for id := range w.git {
		if !live[id] {
			delete(w.git, id)
		}
	}
	for id := range w.pr {
		if !live[id] {
			delete(w.pr, id)
		}
	}
	for id := range w.prompts {
		if !live[id] {
			delete(w.prompts, id)
		}
	}
	for id := range w.titles {
		if !live[id] {
			delete(w.titles, id)
		}
	}
	for k := range w.pending {
		if !live[k.id] {
			delete(w.pending, k)
		}
	}
}

// maxConcurrentFetches caps how many git/gh/log-scan fetches run at once, so
// a sweep over a lot of sessions doesn't burst that many subprocesses at the
// same instant.
const maxConcurrentFetches = 8

var fetchSem = make(chan struct{}, maxConcurrentFetches)

// schedule starts a background fetch for everything that's due. Each one is
// marked pending first, so a `git status` that runs long isn't re-issued on
// every tick until it finally returns.
func (w *Watcher) schedule(ctx context.Context, results chan<- result) {
	for _, s := range w.sessions {
		if w.gitDue(s) {
			parked := w.stateOf(s) == watcher.Parked
			w.start(ctx, results, fetchKey{fetchGit, s.ID}, func() result {
				dirty, unpushed, ok := w.Core.WorktreeStatus(s.ID)
				return result{
					key: fetchKey{fetchGit, s.ID},
					git: gitEntry{dirty: dirty, unpushed: unpushed, ok: ok, checkedAt: time.Now(), parked: parked},
				}
			})
		}
		if w.prDue(s) {
			url := s.PR
			w.start(ctx, results, fetchKey{fetchPR, s.ID}, func() result {
				info, ok := w.Core.PRStatus(s.ID)
				return result{
					key: fetchKey{fetchPR, s.ID},
					pr:  prEntry{info: info, ok: ok, checkedAt: time.Now(), url: url},
				}
			})
		}
		if w.promptDue(s) {
			agent, path, since := s.AgentName(), s.WorktreePath, s.CreatedAt
			w.start(ctx, results, fetchKey{fetchPrompt, s.ID}, func() result {
				return result{
					key:    fetchKey{fetchPrompt, s.ID},
					prompt: promptEntry{text: prompt.ForAgent(w.Home, agent, path, since), agent: agent, checkedAt: time.Now()},
				}
			})
		}
	}
}

func (w *Watcher) start(ctx context.Context, results chan<- result, key fetchKey, fetch func() result) {
	w.pending[key] = true
	go func() {
		select {
		case fetchSem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-fetchSem }()
		r := fetch()
		select {
		case results <- r:
		case <-ctx.Done():
		}
	}()
}

// gitDue reports whether s's worktree status is worth re-checking.
//
// A parked session is checked once more after it parks, then left alone
// however stale it gets: no agent is running in that worktree, so
// dirty/unpushed can't change on their own. That one check matters: an agent
// typically commits, pushes and parks within seconds, well inside
// gitStaleAfter, so the last check taken while it was live predates the push
// and would otherwise show dirty/unpushed for as long as the core runs. It
// comes due again the moment it stops being parked — checkedAt didn't
// advance while it was.
func (w *Watcher) gitDue(s session.Session) bool {
	if w.pending[fetchKey{fetchGit, s.ID}] {
		return false
	}
	cur, ok := w.git[s.ID]
	if !ok {
		return true
	}
	if w.stateOf(s) == watcher.Parked {
		return !cur.parked
	}
	return time.Since(cur.checkedAt) > staleAfter(s.ID, gitStaleAfter)
}

// prDue, unlike gitDue, keeps polling a parked session. A parked worktree's
// dirty/unpushed state can't change on its own, but its PR is exactly what
// does: the work is finished and pushed, and the merge happens on GitHub,
// with nothing local to notice it. A parked session that stopped being
// re-checked would sit on "open" forever.
//
// A session with no PR attached is polled too, on a slower cadence: that
// call is what discovers a PR opened for its branch (see App.PRStatus) and
// attaches it, so a fetch that comes back empty is a cost paid by every
// session that never gets one.
func (w *Watcher) prDue(s session.Session) bool {
	if w.pending[fetchKey{fetchPR, s.ID}] {
		return false
	}
	stale := prStaleAfter
	if s.PR == "" {
		stale = prDiscoverAfter
	}
	cur, ok := w.pr[s.ID]
	if cur.done(s.PR) {
		return false
	}
	return !ok || time.Since(cur.checkedAt) > staleAfter(s.ID, stale)
}

// promptDue stops re-scanning once a prompt is found, and backs off when one
// isn't. Without the back-off every session with no discoverable prompt
// re-ran the scan on every tick forever — a line-by-line pass over every
// .jsonl under ~/.claude/projects/<cwd>/, or a sqlite3 subprocess per
// codex/opencode database — because an empty result is the very condition
// that selects a session for scanning. Prompts do appear late (the agent
// writes its log a moment after the session exists), hence a back-off
// rather than giving up.
func (w *Watcher) promptDue(s session.Session) bool {
	if w.Home == "" || s.Prompt != "" || w.pending[fetchKey{fetchPrompt, s.ID}] {
		return false
	}
	cur, ok := w.prompts[s.ID]
	if !ok || cur.agent != s.AgentName() {
		return true
	}
	return cur.text == "" && time.Since(cur.checkedAt) > promptRetryAfter
}

const (
	// gitStaleAfter bounds how long a cached git status is trusted. Long
	// enough that no session is re-checked every tick (those calls can run
	// well past one), short enough that a session sitting untouched still
	// eventually reflects changes made outside moomux.
	gitStaleAfter = time.Minute
	// prStaleAfter is longer: a PR's merge/CI status changes less often
	// than a worktree's dirty state, and `gh` hits the network (slower,
	// rate-limited) rather than a local git call.
	prStaleAfter = 2 * time.Minute
	// prDiscoverAfter paces the branch lookup for a session with no PR yet.
	// Longer than prStaleAfter because most of those calls find nothing:
	// plenty of sessions never open a PR at all, and `moomux tag -pr`
	// attaches one immediately when an agent does.
	prDiscoverAfter = 5 * time.Minute
	// promptRetryAfter bounds how often a session with no discoverable
	// first prompt is re-scanned.
	promptRetryAfter = 30 * time.Second
	// staleJitter varies each threshold by up to this fraction, per
	// session. Without it every session first fetched in the same moment
	// (notably: all of them, at startup) would keep coming due in the same
	// tick forever after — a thundering herd every minute, on the minute,
	// instead of spread out.
	staleJitter = 0.2
)

// staleAfter returns id's jittered threshold: deterministic, so it never
// flaps between "stale" and "fresh" from call to call, without storing
// anything extra per session.
func staleAfter(id string, base time.Duration) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	frac := float64(h.Sum32()) / float64(math.MaxUint32) // in [0,1)
	return time.Duration(float64(base) * (1 + staleJitter*(2*frac-1)))
}

// Once computes a single snapshot synchronously, fetching everything inline
// instead of in the background. For tests and cmd/uishot, which want a
// settled snapshot without running a loop; the real path is Run.
func Once(core Core, home string, states map[string]watcher.State) Snapshot {
	w := &Watcher{Core: core, Home: home}
	w.states = states
	if w.states == nil {
		w.states = map[string]watcher.State{}
	}
	w.git = map[string]gitEntry{}
	w.pr = map[string]prEntry{}
	w.prompts = map[string]promptEntry{}
	w.titles = map[string]watcher.State{}
	w.pending = map[fetchKey]bool{}
	w.refreshAlive()

	now := time.Now()
	for _, s := range core.Sessions() {
		dirty, unpushed, ok := core.WorktreeStatus(s.ID)
		w.git[s.ID] = gitEntry{dirty: dirty, unpushed: unpushed, ok: ok, checkedAt: now, parked: w.stateOf(s) == watcher.Parked}
		if s.PR != "" {
			info, ok := core.PRStatus(s.ID)
			w.pr[s.ID] = prEntry{info: info, ok: ok, checkedAt: now}
		}
		if home != "" {
			w.prompts[s.ID] = promptEntry{
				text: prompt.ForAgent(home, s.AgentName(), s.WorktreePath, s.CreatedAt), agent: s.AgentName(), checkedAt: now,
			}
		}
	}

	snap, _ := w.build()
	return snap
}

// projectsOf is every project worth building rows for: every project the
// user has, plus any a session claims that the config somehow doesn't list.
// The second half is belt and braces; the first is what stops a project
// whose sessions were all deleted from vanishing out of Snapshot.Rows —
// that used to be answered by "projects that have folders", which folders
// moving to a global namespace made unanswerable.
func projectsOf(sessions []session.Session, projects []string) map[string]struct{} {
	out := make(map[string]struct{}, len(projects))
	for _, p := range projects {
		out[p] = struct{}{}
	}
	for _, s := range sessions {
		out[s.Project] = struct{}{}
	}
	return out
}
