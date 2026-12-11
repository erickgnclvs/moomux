// Command uishot renders a moomux TUI screen to stdout as raw ANSI, using a
// fake backend and canned sample data — no real projects, git repos, or tmux
// sessions required. Pair it with scripts/screenshot.sh, which wraps the
// ANSI capture in a pty (so lipgloss emits color), converts it to HTML, and
// renders that HTML to a PNG with a headless browser.
//
// See CLAUDE.md ("UI changes") for when to run this.
package main

import (
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/app"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/tui"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/watcher"
	"github.com/erickgnclvs/moomux/internal/whatsnew"
)

// screens maps a scenario name to the key sequence that drives a freshly
// created Model from the list screen into that scenario. "list" needs no
// keys. Each entry is sent as a tea.KeyMsg: the named keys below map to
// their special tea.KeyType, anything else is typed as literal runes (so a
// whole word like "demo/Documents/foo" types into the focused input in one
// step).
// keys repeats one key n times, for walking a form's focus.
func keys(key string, n int) []string { return slices.Repeat([]string{key}, n) }

var screens = map[string][]string{
	"list":                {},
	"tmux-config-warning": {},
	// Same as "list" but with enough sessions to force scrolling in the
	// narrow stacked layout — see TestNarrowStackedDetailGrowsBeforeListClips.
	"long-list": {},
	// Same data as "long-list", cursor walked down past the first screenful
	// so both scrollHint chevrons are showing at once (⌃ above, ⌄ below) —
	// "long-list" alone only ever shows the ⌄ one, since it starts at the top.
	"long-list-scrolled": {"down", "down", "down", "down", "down", "down", "down", "down", "down", "down", "down", "down"},
	"new-session":        {"n"},
	"start-fresh":        {"F"},
	// The sample data has two projects, so the form opens on the project
	// row. From there, in newFormFields: prompt 1, thinking 2, name 3,
	// branch 4, base branch 5, ticket 6, PR 7, agent 8, model 9.
	//
	// Name field focused: its hint says what a blank name falls back to.
	"new-session-name": append([]string{"n"}, keys("tab", 3)...),
	// Branch field focused, so its hint (the field that most often needs
	// correcting) is the one on screen.
	"new-session-branch": append([]string{"n"}, keys("tab", 4)...),
	// The model selector, the furthest row down with its own scroll-into-view
	// and hint text.
	"new-session-model": append([]string{"n"}, keys("tab", 9)...),
	// One "right" picks codex's first named model, and the thinking row
	// switches to that model's own levels.
	"new-session-model-named": append(append([]string{"n"}, keys("tab", 9)...), "right"),
	// The agent selector, which the active sample project ("demo") defaults
	// to codex; one "right" cycles it to opencode, then a tab lands on the
	// OpenCode agent row. Choose Plan, the first model, and its high effort.
	"new-session-model-opencode":  append(append([]string{"n"}, keys("tab", 8)...), "right", "tab", "right", "tab", "right"),
	"new-session-effort-opencode": append(append([]string{"n"}, keys("tab", 8)...), "right", "tab", "right", "tab", "right", "tab", "right", "right"),
	// two "right" presses cycle to antigravity, then tab to model row.
	"new-session-model-antigravity": append(append([]string{"n"}, keys("tab", 8)...), "right", "right", "tab"),
	// Back up six rows from the agent to the thinking row, with antigravity's
	// own --effort hint — see newFormFieldHint.
	"new-session-thinking-antigravity": append(append([]string{"n"}, keys("tab", 8)...), append([]string{"right", "right"}, keys("shift+tab", 6)...)...),
	// "left" from the sample project's codex is claude; back up to its
	// thinking row — Claude Code's --effort levels, and a hint saying so.
	"new-session-thinking-claude": append(append([]string{"n"}, keys("tab", 8)...), append([]string{"left"}, keys("shift+tab", 6)...)...),
	// The first tab lands on the first-prompt textarea — both Enter and
	// ctrl+j insert a newline there, since that field is the one exception
	// to Enter submitting the form.
	"new-session-multiline": {"n", "tab", "first line", "ctrl+j", "second line"},
	// Submitting against a backend whose CreateSession fails: the form stays
	// open with everything typed still in it, plus the wrapped error. Two
	// tabs move off the prompt textarea to the name first, since Enter in
	// the prompt inserts a newline instead of submitting.
	"new-session-error":     {"n", "tab", "a first prompt that must survive the failure", "tab", "tab", "myfeat", "enter"},
	"new-session-wide-line": {"n", "tab", "this is a single long line typed into the first prompt field that should only wrap once it actually reaches the right edge of the box on a wide terminal"},
	// Adding/editing a project only happens inside the picker now (P/E were
	// removed from the main list), so these open it first.
	"new-project": {"/", "n"},
	"tag":         {"t"},
	// "folders" shows the plain list with one expanded folder ("auth", 2
	// members in demo interleaved into the session list) and one collapsed
	// folder ("legacy", header only) alongside loose sessions — see the
	// "folders" case in renderScreen for the sample data. Folders are a
	// global namespace, so that fixture also carries a memberless
	// "scratch" and — for the three overlay scenarios, see the case for
	// why not for "folders" itself — a member of "auth" in a second
	// project, which is what makes "folder-delete" say 3 sessions where
	// the overlay's project-filtered count says 2. "folders-manage" opens
	// the Folders (G) overlay; "folder-assign" opens the per-session
	// assign form (g) with a session already filed under "auth".
	"folders":        {},
	"folders-manage": {"G"},
	"folder-delete":  {"G", "d"},
	"folder-assign":  {"down", "down", "g"},
	// Same session as "list" but with a PR added alongside its existing
	// ticket — the case that motivated CompactDetail: a session tagged with
	// both blows up the detail pane. "compact-detail" is the same data with
	// the setting turned on, for a direct before/after comparison.
	"detail-ticket-and-pr": {},
	"compact-detail":       {},
	// Same before/after comparison, but in ModeMultiView's 3-project
	// side-by-side layout — "tab tab" moves focus to the 3rd column, the one
	// with the ticket+PR session, matching the single-column scenarios above.
	"multiview-detail-ticket-and-pr": {"tab", "tab"},
	"multiview-compact-detail":       {"tab", "tab"},
	"project-picker":                 {"/"},
	// Empty query browses every session across every project (see
	// matchSessions), demonstrating the default "nothing typed yet" state.
	"search": {"f"},
	// "old" only matches "old-spike", the archived sample session, showing
	// its dim "archived" tag in a filtered result.
	"search-typed": {"f", "old"},
	// Picks "spare" (the sessionless sample project) from the picker,
	// confirming multi-view pins it in alongside "demo" instead of it
	// staying invisible (see multiViewEligibleProjects/multiPinned).
	"multi-view-pin-empty-project": {"/", "down", "enter"},
	"edit-session":                 {"e"},
	"edit-project":                 {"/", "e"},
	// The emoji selector focused, showing its focused/[glyph] state rather
	// than the unfocused default the plain "edit-project" and "new-project"
	// scenarios capture. It is last in the edit form (see
	// editProjectFocuses), seven tabs down from the repo it opens on.
	"edit-project-emoji": append([]string{"/", "e"}, keys("tab", 7)...),
	"confirm-delete":     {"d"},
	// Batch delete: two rows marked with space (each steps the cursor down),
	// then the list with its marks, and the one dialog d opens on them.
	"list-marked":  {"space", "space"},
	"batch-delete": {"space", "space", "d"},
	// Same dialog, but caught mid-flight: the "d" press's fetchChangeSummaryCmd
	// (the live re-check kicked off when the dialog opens) is deliberately
	// left undrained by renderScreen, so this captures the "checking git
	// status…" loading note before it resolves.
	"confirm-delete-checking": {"d"},
	// Removing a project is a picker action ("/" then "d"). "demo" has
	// sample sessions, so "d" on it flashes the blocked error; the confirm
	// screen is only reachable on the sessionless "spare" project (one
	// "down" in the picker).
	"confirm-delete-project": {"/", "down", "d"},
	"delete-project-blocked": {"/", "d"},
	"archived":               {"A"},
	"help":                   {"?"},
	"help-bottom":            {"?"},
	// needs-input has no keys of its own; renderScreen feeds it a
	// StatusTickMsg marking the first sample session watcher.NeedsInput
	// (see screenStates).
	"needs-input": {},
	// states puts all four agent-state dots on screen at once — the only
	// place the served palette (internal/config) is fully visible — with
	// the ± / ↑ git badges on the done row, so the amber warn color shows
	// right beside the now-green done dot. No keys: the states arrive as a
	// StatusTickMsg, see screenStates.
	"states": {},
	// usage puts the core's Claude quota on screen (header right when wide,
	// footer when narrow) with one window at each level, plus a non-headline
	// one still at ok that must stay hidden. No keys: it arrives on the
	// StatusTickMsg, see screenUsage. usage-stale is the same windows once
	// agent-usage has stopped writing.
	"usage":        {},
	"usage-stale":  {},
	"usage-codex":  {},
	"usage-resets": {},
	// Submits the new-project form with a path under ~/Documents that isn't
	// a git repo, landing on the "skip git" choice screen with its macOS
	// Files-and-Folders warning (see App.PathWarning in internal/app). "$HOME" is
	// expanded to the real home dir at runtime so the warning actually
	// triggers regardless of machine. "ctrl+u" clears each field's cwd
	// prefill (see newProjectForm) before typing over it.
	"project-init-choice": {"/", "n", "ctrl+u", "$HOME/Documents/projects", "tab", "ctrl+u", "demo2", "enter"},
	// no-projects-startup is the actual first screen a zero-projects config
	// renders (tui.New's zero-projects branch auto-opens the add-project
	// form before any key is pressed) — no keys, since that's the point.
	"no-projects-startup": {},
	// no-projects starts from the same zero-projects config; esc backs out
	// of that auto-opened form to the empty list, to show its own
	// empty-state hint (for whoever backs out without adding one yet).
	"no-projects": {"esc"},
	// project-picker-emptied deletes the only (sessionless) project from
	// inside the picker itself, landing back on the picker's own "no
	// projects yet" render — a path the shared demo/spare sample data can't
	// reach (demo always has sessions, so it can never pass the delete
	// guard), hence the dedicated single-project config below.
	"project-picker-emptied": {"/", "d", "y"},
	"settings":               {"s"},
	// settings-usage-setup is the settings screen on a machine without
	// agent-usage, cursor on the Claude usage row (the last; "up"
	// wraps to it) so its install commands show under the list.
	"settings-usage-setup": {"s", "up"},
	// Diff tool is the settings screen's row at index 8: eight "down"s
	// from sort mode, then enter opens its inline text editor.
	"settings-difftool": append(append([]string{"s"}, keys("down", 8)...), "enter"),
	// Hidden models is row 6; enter opens its list of every served model.
	"settings-hidden-models": append(append([]string{"s"}, keys("down", 6)...), "enter"),
	// The same list after hiding the second model (Opus): its toggle reads
	// off and the flash says so.
	"settings-hidden-models-toggled": append(append([]string{"s"}, keys("down", 6)...), "enter", "down", "enter"),
	"settings-hidden-agents":         append(append([]string{"s"}, keys("down", 7)...), "enter", "down", "enter"),
	"new-session-agent-filtered":     append(append([]string{"s"}, keys("down", 7)...), append([]string{"enter", "down", "enter", "esc", "esc", "n"}, keys("tab", 8)...)...),
	// The first session uses Claude. It stays selected when Claude is hidden.
	"edit-session-hidden-agent": append(append([]string{"s"}, keys("down", 7)...), "enter", "enter", "esc", "esc", "e", "tab"),
	// Theme is the settings screen's second row (index 1): one "down" from
	// sort mode, then enter drills into the existing theme picker.
	"theme-picker": {"s", "down", "enter"},
	// Terminal pane is row 5; the backend refuses the write the way a core
	// older than SetTerminalPane does, so the row stays put and the error
	// flashes instead of a success message.
	"settings-save-error": {"s", "down", "down", "down", "down", "down", "enter"},
	// "down" moves the cursor onto "bugfix-timeout", the sample session with
	// a PR attached, so its detail panel shows the PR status row (see
	// renderScreen's prStatus wiring below).
	"pr-status": {"down"},
	// Same cursor move, with the PR merged instead of blocked — covers the
	// list row's merged glyph alongside the detail panel's "merged" row.
	"pr-merged": {"down"},
	// Same cursor move again, with CI still running — the pending glyph.
	"pr-pending": {"down"},
	// And again with green CI but unresolved review comments — the comment
	// glyph and the detail row's "2 open comments".
	"pr-comments": {"down"},
	// ModeMultiView is the default now (see tui.New), so "list" above already
	// captures it; these confirm normal session key bindings (delete/tag/
	// archived) still work and render their dialog correctly on top of it.
	"multi-view-delete":   {"d"},
	"multi-view-tag":      {"t"},
	"multi-view-archived": {"A"},
	// No keys of its own; renderScreen sets m.UpdateVersion directly to show
	// the footer's "update available" notice (checkUpdateCmd never runs in
	// this harness, since Init() is never called).
	"update-available":        {},
	"update-deb":              {},
	"update-deb-instructions": {"u"},
	"update-deb-help":         {"?"},
	// A go install / make install build: u shows how to update instead.
	"update-source-instructions": {"u"},
	// Two unseen releases, so the version headings and both category styles show.
	"whats-new": {},
}

var namedKeys = map[string]tea.KeyType{
	"tab":       tea.KeyTab,
	"shift+tab": tea.KeyShiftTab,
	"enter":     tea.KeyEnter,
	"esc":       tea.KeyEsc,
	"space":     tea.KeySpace,
	"up":        tea.KeyUp,
	"down":      tea.KeyDown,
	"left":      tea.KeyLeft,
	"right":     tea.KeyRight,
	"pgdown":    tea.KeyPgDown,
	"ctrl+u":    tea.KeyCtrlU,
	"ctrl+j":    tea.KeyCtrlJ,
}

func keyMsgFor(s string) tea.KeyMsg {
	if kt, ok := namedKeys[s]; ok {
		return tea.KeyMsg{Type: kt}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

// drive sends msg through Update, then synchronously runs any returned
// tea.Cmd and feeds its resulting message back in — needed for scenarios
// like project-init-choice where the form submission dispatches an async
// backend call (AddProject) whose result message drives the mode switch.
func drive(m *tui.Model, msg tea.Msg) {
	_, cmd := m.Update(msg)
	runCmd(m, cmd)
}

func runCmd(m *tui.Model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if msg == nil {
		return
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			runCmd(m, c)
		}
		return
	}
	_, next := m.Update(msg)
	runCmd(m, next)
}

type fakeBackend struct {
	sessions []session.Session
	// cfg, when set, is mutated by RemoveProject so scenarios that need to
	// screenshot the state *after* a removal (e.g. project-picker-emptied)
	// see it reflected in m.projects on the next refresh — every other
	// backend method here is a no-op since no other scenario needs its
	// project/session data to actually change.
	cfg *config.Config
	// worktreeStatus, keyed by session id, backs WorktreeStatus for scenarios
	// that need to show the dirty/unpushed delete warning; a missing entry
	// means "unknown" (ok=false), matching every other scenario's default.
	worktreeStatus map[string]struct{ dirty, unpushed bool }
	// changeSummary, keyed by session id, backs ChangeSummary for scenarios
	// that need to show the delete dialog's file/commit-count detail; a
	// missing entry means "unknown" (ok=false).
	changeSummary map[string]struct{ filesChanged, unpushedCommits int }
	// prStatus, keyed by session id, backs PRStatus for scenarios that need
	// to show the detail panel's PR status row; a missing entry means
	// "unknown" (ok=false), matching every other scenario's default.
	prStatus map[string]prstatus.Info
	// createErr, when set, makes CreateSession fail — for scenarios that
	// show what the new-session form looks like after a failed create.
	createErr error
	// terminalPaneErr, when set, makes SetTerminalPane fail.
	terminalPaneErr error
}

func (f *fakeBackend) CreateSession(req session.CreateRequest) (session.Session, string, error) {
	return session.Session{}, "", f.createErr
}
func (f *fakeBackend) OpenSession(id string) (string, error)       { return "", nil }
func (f *fakeBackend) EnsureTmux(id string) (string, error)        { return "", nil }
func (f *fakeBackend) StartFresh(id, agent string) (string, error) { return "", nil }
func (f *fakeBackend) DeleteSession(id string) (string, error)     { return "", nil }
func (f *fakeBackend) WorktreeStatus(id string) (dirty, unpushed, ok bool) {
	st, present := f.worktreeStatus[id]
	if !present {
		return false, false, false
	}
	return st.dirty, st.unpushed, true
}
func (f *fakeBackend) Diff(string) (gitwt.Patch, bool, error) { return gitwt.Patch{}, false, nil }
func (f *fakeBackend) ReadBaseFile(string, string, string) ([]byte, string, bool, error) {
	return nil, "", false, nil
}
func (f *fakeBackend) ChangeSummary(id string) (filesChanged, unpushedCommits int, ok bool) {
	st, present := f.changeSummary[id]
	if !present {
		return 0, 0, false
	}
	return st.filesChanged, st.unpushedCommits, true
}
func (f *fakeBackend) PRStatus(id string) (prstatus.Info, bool) {
	info, present := f.prStatus[id]
	return info, present
}
func (f *fakeBackend) KillTmux(id string) error                                { return nil }
func (f *fakeBackend) Capture([]string) map[string]string                      { return nil }
func (f *fakeBackend) CheckTmux() ([]string, error)                            { return nil, nil }
func (f *fakeBackend) Review(string) (string, error)                           { return "", nil }
func (f *fakeBackend) SelectWindow(string, int) error                          { return nil }
func (f *fakeBackend) SetSessionStatusTitle(id string, st watcher.State) error { return nil }
func (f *fakeBackend) ReorderSessions(ids []string) error                      { return nil }
func (f *fakeBackend) MoveProject(name string, delta int) error                { return nil }
func (f *fakeBackend) CreateFolder(name string) error {
	if f.cfg == nil {
		return nil
	}
	if f.cfg.Folders == nil {
		f.cfg.Folders = map[string]config.FolderMeta{}
	}
	if _, exists := f.cfg.Folders[name]; exists {
		return fmt.Errorf("folder %q already exists", name)
	}
	f.cfg.Folders[name] = config.FolderMeta{}
	return nil
}
func (f *fakeBackend) SetSessionFolder(id, folder string) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) RenameFolder(oldName, newName string) error { return nil }
func (f *fakeBackend) SetFolderCollapsed(name string, collapsed bool) error {
	if f.cfg == nil {
		return nil
	}
	if f.cfg.Folders == nil {
		f.cfg.Folders = map[string]config.FolderMeta{}
	}
	meta := f.cfg.Folders[name]
	meta.Collapsed = collapsed
	f.cfg.Folders[name] = meta
	return nil
}
func (f *fakeBackend) DeleteFolder(name string) error                           { return nil }
func (f *fakeBackend) ReorderFolders(names []string) error                      { return nil }
func (f *fakeBackend) SetProjectCollapsed(project string, collapsed bool) error { return nil }
func (f *fakeBackend) SetSessionTags(id, ticket, pr string) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) SetSessionAgent(id, agent string, dangerous bool) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) RenameSession(id, newName string) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) SetSessionPrompt(id, prompt string) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) SetSessionArchived(id string, archived bool) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) SetSessionPinned(id string, pinned bool) (session.Session, error) {
	return session.Session{}, nil
}
func (f *fakeBackend) SetSessionProtected(id string, protected bool) (session.Session, error) {
	return session.Session{}, nil
}

// TmuxStates reports every sample session as alive so the core's
// state join doesn't force them all to "parked" — that would hide whatever
// State a scenario sets via screenStates (see the "needs-input" scenario).
func (f *fakeBackend) TmuxStates() map[string]watcher.State {
	alive := make(map[string]watcher.State, len(f.sessions))
	for _, s := range f.sessions {
		alive[s.ID] = watcher.Unknown
	}
	return alive
}

func (f *fakeBackend) OpenCodeOptions(project string) (config.OpenCodeOptions, error) {
	return config.OpenCodeOptions{Models: []string{"local/atlas", "local/ember"}, DefaultModel: "local/atlas", Variants: map[string][]string{"local/atlas": {"low", "high"}}, Agents: []config.OpenCodeAgent{{ID: "build", Name: "Build"}, {ID: "plan", Name: "Plan"}}}, nil
}

func (f *fakeBackend) OpenCodeModelCatalog() config.OpenCodeModelCatalog {
	return config.OpenCodeModelCatalog{Models: []string{"local/atlas", "local/ember"}, Status: config.OpenCodeCatalogComplete}
}

// SuggestedProject mirrors the real core's cwd prefill. TestScreens pins the
// working directory to "/", which app.SuggestedProject reports as unusable —
// so the add-project screens render with empty fields, deterministically.
func (f *fakeBackend) SuggestedProject() (string, string) { return (&app.App{}).SuggestedProject() }

func (f *fakeBackend) Sessions() []session.Session { return f.sessions }

func (f *fakeBackend) AddProject(name string, p config.Project) (string, error) {
	// The path warning is the core's now, so ask the real one rather than
	// canning a string here — that's what the project-init-choice scenario
	// exists to show.
	return (&app.App{}).PathWarning(p.Repo), gitwt.ErrNotGitRepo
}
func (f *fakeBackend) InitProjectAndAdd(name string, p config.Project) error { return nil }
func (f *fakeBackend) AddPlainProject(name string, p config.Project) error   { return nil }
func (f *fakeBackend) UpdateProject(name string, p config.Project) error     { return nil }
func (f *fakeBackend) RemoveProject(name string) error {
	if f.cfg != nil {
		delete(f.cfg.Projects, name)
	}
	return nil
}
func (f *fakeBackend) SetTheme(theme, appearance string) error {
	if f.cfg != nil {
		f.cfg.Theme = theme
		f.cfg.Appearance = appearance
	}
	return nil
}

func (f *fakeBackend) SetAutoSubmitDefault(autoSubmit bool) error {
	if f.cfg != nil {
		f.cfg.AutoSubmitDefault = autoSubmit
	}
	return nil
}

func (f *fakeBackend) SetCompactDetail(compact bool) error {
	if f.cfg != nil {
		f.cfg.CompactDetail = compact
	}
	return nil
}

func (f *fakeBackend) SetTerminalPane(on bool) error {
	if f.terminalPaneErr != nil {
		return f.terminalPaneErr
	}
	if f.cfg != nil {
		f.cfg.NoTerminalPane = !on
	}
	return nil
}

func (f *fakeBackend) SetModelExcluded(agent, id string, excluded bool) error {
	if f.cfg != nil {
		f.cfg.SetModelExcluded(agent, id, excluded)
	}
	return nil
}

func (f *fakeBackend) SetAgentExcluded(agent string, excluded bool) error {
	f.cfg.SetAgentExcluded(agent, excluded)
	return nil
}

func (f *fakeBackend) SetSortRecentFirst(recentFirst bool) error {
	if f.cfg != nil {
		f.cfg.SortRecentFirst = recentFirst
	}
	return nil
}

func (f *fakeBackend) SetAutoTmux(autoTmux bool) error {
	if f.cfg != nil {
		f.cfg.AutoTmux = autoTmux
	}
	return nil
}

func (f *fakeBackend) ConfigSnapshot() config.Config {
	if f.cfg != nil {
		return f.cfg.Clone()
	}
	return config.Config{}
}

func sampleSessions() []session.Session {
	now := time.Now().UTC()
	return []session.Session{
		{
			ID:           "demo:feature-auth",
			Project:      "demo",
			Name:         "feature-auth",
			Branch:       "feature/auth",
			WorktreePath: "/tmp/demo/feature-auth",
			TmuxSession:  "moomux-feature-auth",
			CreatedAt:    now,
			Agent:        "claude",
			Ticket:       "https://tracker.example/TICK-123",
			Pinned:       true,
			Prompt:       "add JWT-based auth to the login flow, including refresh token rotation, session revocation on logout, and rate limiting on the token endpoint so we don't get hammered by retries",
		},
		{
			ID:           "demo:bugfix-timeout",
			Project:      "demo",
			Name:         "bugfix-timeout",
			Branch:       "bugfix/timeout",
			WorktreePath: "/tmp/demo/bugfix-timeout",
			TmuxSession:  "moomux-bugfix-timeout",
			CreatedAt:    now,
			Agent:        "codex",
			PR:           "https://github.com/example/repo/pull/42",
		},
		{
			ID:           "demo:old-spike",
			Project:      "demo",
			Name:         "old-spike",
			Branch:       "spike/old-idea",
			WorktreePath: "/tmp/demo/old-spike",
			TmuxSession:  "moomux-old-spike",
			CreatedAt:    now,
			Agent:        "claude",
			Archived:     true,
			Protected:    true,
		},
	}
}

// screenStates is the agent state each scenario forces on the sample
// sessions, by index — fed in as a StatusTickMsg, the same message the real
// watcher delivers.
var screenStates = map[string][]watcher.State{
	"start-fresh": {watcher.Parked},
	"needs-input": {watcher.NeedsInput},
	"states":      {watcher.Working, watcher.Done, watcher.NeedsInput},
}

// usageNow pins the clock the usage countdowns are measured against, so the
// goldens don't change by the minute.
var usageNow = time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

// screenUsage is the Claude quota a scenario's snapshot carries.
func screenUsage(screenName string) *usage.Usage {
	if screenName != "usage" && screenName != "usage-stale" {
		return nil
	}
	at := func(d time.Duration) string { return usageNow.Add(d).Format(time.RFC3339) }
	u := &usage.Usage{Status: "ok", Windows: []usage.Window{
		{Kind: "session", Name: "5h", Percent: 41, ResetsAt: at(2*time.Hour + 41*time.Minute), Level: "ok", Headline: true},
		{Kind: "weekly_all", Name: "Week", Percent: 83, ResetsAt: at(6*24*time.Hour + 3*time.Hour), Level: "warn", Headline: true},
		{Kind: "weekly_scoped", Name: "Fable", Percent: 96, ResetsAt: at(6*24*time.Hour + 3*time.Hour), Level: "critical"},
		{Kind: "weekly_scoped", Name: "Opus", Percent: 12, ResetsAt: at(6*24*time.Hour + 3*time.Hour), Level: "ok"},
	}}
	if screenName == "usage-stale" {
		u.Status = "stale"
	}
	return u
}

// renderScreen drives a freshly created Model through the key sequence
// registered for screenName against canned sample data, returning its final
// rendered view. It's the piece scripts/screenshot.sh's pty/HTML/Chromium
// pipeline wraps, and the piece that's practical to cover with a Go test.
func renderScreen(screenName string, width, height int, theme, appearance string) (string, error) {
	keys, ok := screens[screenName]
	if !ok {
		return "", fmt.Errorf("unknown screen %q (want one of: %s)", screenName, screenNames())
	}

	cfg := &config.Config{Projects: map[string]config.Project{
		"demo": {
			Kind: "git", Repo: "/tmp/demo", BaseBranch: "main",
			BranchPrefix: "feature",
		},
		"spare": {
			Kind: "git", Repo: "/tmp/spare", BaseBranch: "main",
			BranchPrefix: "feature",
		},
	}, LastAgent: "codex"}
	sessions := sampleSessions()
	switch screenName {
	case "long-list", "long-list-scrolled":
		now := time.Now().UTC()
		sessions = nil
		for i := 0; i < 25; i++ {
			name := fmt.Sprintf("session-%02d", i)
			sessions = append(sessions, session.Session{
				ID:           "demo:" + name,
				Project:      "demo",
				Name:         name,
				WorktreePath: "/tmp/demo/" + name,
				TmuxSession:  "moomux-" + name,
				CreatedAt:    now,
				Agent:        "claude",
			})
		}
	case "states":
		// Four rows for four dots: the two sample sessions carry working and
		// done, and these two carry needs-input and (by having no entry in
		// screenStates at all) parked. Every agent-state color the core
		// serves is on screen at once, which is the point of the scenario.
		now := time.Now().UTC()
		sessions = append(sessions[:2:2],
			session.Session{ID: "demo:review-copy", Project: "demo", Name: "review-copy", Branch: "chore/copy", WorktreePath: "/tmp/demo/review-copy", TmuxSession: "moomux-review-copy", CreatedAt: now, Agent: "claude"},
			session.Session{ID: "demo:stale-idea", Project: "demo", Name: "stale-idea", Branch: "spike/stale", WorktreePath: "/tmp/demo/stale-idea", TmuxSession: "moomux-stale-idea", CreatedAt: now, Agent: "codex"},
		)
	case "no-projects-startup", "no-projects":
		cfg = &config.Config{Projects: map[string]config.Project{}}
		sessions = nil
	case "detail-ticket-and-pr":
		sessions[0].PR = "https://github.com/example/repo/pull/5478"
	case "compact-detail":
		sessions[0].PR = "https://github.com/example/repo/pull/5478"
		cfg.CompactDetail = true
	case "multiview-detail-ticket-and-pr", "multiview-compact-detail":
		now := time.Now().UTC()
		cfg = &config.Config{Projects: map[string]config.Project{
			"storefront": {Kind: "git", Repo: "/tmp/storefront", BaseBranch: "main"},
			"dotfiles":   {Kind: "git", Repo: "/tmp/dotfiles", BaseBranch: "main"},
			"moomux":     {Kind: "git", Repo: "/tmp/moomux", BaseBranch: "main"},
		}, Order: []string{"storefront", "dotfiles", "moomux"}}
		sessions = []session.Session{
			{ID: "storefront:one", Project: "storefront", Name: "checkout-retry", WorktreePath: "/tmp/storefront/one", TmuxSession: "moomux-storefront-one", CreatedAt: now, Agent: "claude"},
			{ID: "dotfiles:one", Project: "dotfiles", Name: "show-ports", WorktreePath: "/tmp/dotfiles/one", TmuxSession: "moomux-dotfiles-one", CreatedAt: now, Agent: "claude"},
			{
				ID: "moomux:one", Project: "moomux", Name: "compact-detail-section",
				WorktreePath: "/tmp/moomux/one", TmuxSession: "moomux-moomux-one", CreatedAt: now, Agent: "claude",
				Ticket: "https://tracker.example/TICK-42", PR: "https://github.com/example/repo/pull/5478",
			},
		}
		if screenName == "multiview-compact-detail" {
			cfg.CompactDetail = true
		}
	case "folders", "folders-manage", "folder-assign", "folder-delete":
		now := time.Now().UTC()
		// The core serves sessions already in display order (see
		// sessionview.Snapshot.Sessions), so this fixture lays them out
		// that way rather than relying on Order fields a fake backend never
		// sorts by. The collapsed "legacy" folder sits between the two
		// loose sessions, which is the point being shown: a collapsed
		// folder holds the position of its members instead of sinking to
		// the bottom of the list.
		var ordered []session.Session
		for _, s := range sessions {
			ordered = append(ordered, s)
			if s.ID == "demo:feature-auth" {
				ordered = append(ordered, session.Session{
					ID: "demo:legacy-cleanup", Project: "demo", Name: "legacy-cleanup",
					WorktreePath: "/tmp/demo/legacy-cleanup", TmuxSession: "moomux-legacy-cleanup",
					CreatedAt: now, Agent: "claude", Folder: "legacy",
				})
			}
		}
		sessions = append(ordered, session.Session{
			ID: "demo:auth-refresh", Project: "demo", Name: "auth-refresh",
			WorktreePath: "/tmp/demo/auth-refresh", TmuxSession: "moomux-auth-refresh",
			CreatedAt: now, Agent: "claude", Folder: "auth",
		}, session.Session{
			ID: "demo:auth-logout", Project: "demo", Name: "auth-logout",
			WorktreePath: "/tmp/demo/auth-logout", TmuxSession: "moomux-auth-logout",
			CreatedAt: now, Agent: "claude", Folder: "auth",
		})
		if screenName != "folders" {
			// "auth" spans two projects — the whole point of a global
			// namespace, and what the delete dialog's global count is
			// counting: this session is nowhere in demo's list but still
			// moves back to top level when auth is deleted.
			//
			// Not in the plain "folders" list scenario, though: a second
			// project with sessions makes ModeMultiView split into two
			// stacked panels, and a stacked panel shows roughly one list
			// row — which would cost that scenario the interleave it
			// exists to show. The overlay scenarios cover the list
			// completely, so nothing is lost by only spanning there.
			sessions = append(sessions, session.Session{
				ID: "spare:auth-tokens", Project: "spare", Name: "auth-tokens",
				WorktreePath: "/tmp/spare/auth-tokens", TmuxSession: "moomux-auth-tokens",
				CreatedAt: now, Agent: "claude", Folder: "auth",
			})
		}
		cfg.Folders = map[string]config.FolderMeta{
			"auth":   {Order: 1},
			"legacy": {Order: 2, Collapsed: true},
			// A folder with no members anywhere: the overlay lists it as
			// "scratch (0)" — created and not yet filed into — while no
			// project's list grows a header for it.
			"scratch": {Order: 3},
		}
	case "project-picker-emptied":
		cfg = &config.Config{Projects: map[string]config.Project{
			"solo": {Kind: "git", Repo: "/tmp/solo", BaseBranch: "main"},
		}}
		sessions = nil
	}
	cfg.Theme = theme
	cfg.Appearance = appearance
	be := &fakeBackend{sessions: sessions, cfg: cfg}
	if screenName == "new-session-error" {
		be.createErr = errors.New("no branch \"merchant-physcal\" in /tmp/demo (checked local and origin) — fix the name, or clear the branch field to start a new branch off main")
	}
	if screenName == "settings-save-error" {
		be.terminalPaneErr = errors.New("unknown method SetTerminalPane")
	}
	if (screenName == "confirm-delete" || screenName == "batch-delete") && len(sessions) > 0 {
		// Must be set before the initial drive() below: git status is
		// fetched for every session up front (regardless of agent state —
		// it's no longer gated on being parked), so this needs to be in
		// place before that sweep runs in order to demonstrate the
		// dirty/unpushed delete warning on the session the "d" key sequence
		// lands the cursor on.
		be.worktreeStatus = map[string]struct{ dirty, unpushed bool }{
			sessions[0].ID: {dirty: true, unpushed: true},
		}
		be.changeSummary = map[string]struct{ filesChanged, unpushedCommits int }{
			sessions[0].ID: {filesChanged: 3, unpushedCommits: 2},
		}
	}
	if screenName == "states" && len(sessions) > 1 {
		be.worktreeStatus = map[string]struct{ dirty, unpushed bool }{
			sessions[1].ID: {dirty: true, unpushed: true},
		}
	}
	if screenName == "pr-status" && len(sessions) > 1 {
		// Must be set before drive() below, for the same reason as
		// confirm-delete's worktreeStatus above: PR status is swept for
		// every PR-attached session up front.
		be.prStatus = map[string]prstatus.Info{
			sessions[1].ID: {State: "OPEN", Mergeable: "CONFLICTING", CI: "FAILING"},
		}
	}
	if screenName == "pr-merged" && len(sessions) > 1 {
		be.prStatus = map[string]prstatus.Info{
			sessions[1].ID: {State: "MERGED", Mergeable: "UNKNOWN", CI: "PASSING"},
		}
	}
	if screenName == "pr-pending" && len(sessions) > 1 {
		be.prStatus = map[string]prstatus.Info{
			sessions[1].ID: {State: "OPEN", Mergeable: "MERGEABLE", CI: "PENDING"},
		}
	}
	if screenName == "pr-comments" && len(sessions) > 1 {
		be.prStatus = map[string]prstatus.Info{
			sessions[1].ID: {State: "OPEN", Mergeable: "MERGEABLE", CI: "PASSING", Unresolved: 2},
		}
	}
	if screenName == "detail-ticket-and-pr" || screenName == "compact-detail" {
		be.prStatus = map[string]prstatus.Info{
			sessions[0].ID: {State: "OPEN", Mergeable: "MERGEABLE", CI: "PASSING"},
		}
	}
	if screenName == "multiview-detail-ticket-and-pr" || screenName == "multiview-compact-detail" {
		be.prStatus = map[string]prstatus.Info{
			"moomux:one": {State: "OPEN", Mergeable: "MERGEABLE", CI: "PASSING"},
		}
	}
	// Closed immediately: nothing in this synthetic harness ever sends on it,
	// and closing lets drive() safely run a StatusTickMsg's returned batch
	// (which re-arms listenStatus(statusCh)) without blocking forever on an
	// open, empty channel.
	statusCh := make(chan sessionview.Snapshot)
	close(statusCh)
	if screenName == "whats-new" {
		// Opening the screen records the version as seen in client.toml;
		// keep that off the real one.
		dir, err := os.MkdirTemp("", "uishot-client")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		// Restored on return: TestScreens renders every screen in one process.
		if prev, ok := os.LookupEnv("XDG_CONFIG_HOME"); ok {
			defer os.Setenv("XDG_CONFIG_HOME", prev)
		} else {
			defer os.Unsetenv("XDG_CONFIG_HOME")
		}
		os.Setenv("XDG_CONFIG_HOME", dir)
		// Upgrading from 0.6.64, so both releases show with their headings.
		if err := config.SaveClient(config.ClientPath(), config.Client{WhatsNewSeen: "0.6.64"}); err != nil {
			return "", err
		}
	}
	tui.ApplySettings(cfg)
	// claude's and codex's models and thinking levels come from agent-usage's
	// models.json, so the core reads a sample one rather than this machine's.
	modelsDir, err := os.MkdirTemp("", "uishot-models")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(modelsDir)
	modelsPath := filepath.Join(modelsDir, "models.json")
	if err := os.WriteFile(modelsPath, sampleModels, 0o644); err != nil {
		return "", err
	}
	// UISHOT_MODELS renders against another models.json, such as this
	// machine's, to preview real lists. The goldens never set it.
	if p := os.Getenv("UISHOT_MODELS"); p != "" {
		modelsPath = p
	}
	m := tui.New(cfg, be, (&app.App{ModelsPath: modelsPath}).AgentOptions(), statusCh, func() {})
	m.Version = "dev"
	if strings.HasPrefix(screenName, "update-deb") {
		m.UpdateSteps = tui.DebUpdateSteps("amd64")
	}
	if screenName == "update-source-instructions" {
		m.UpdateSteps = tui.SourceUpdateSteps
	}
	if screenName == "update-available" || m.UpdateSteps != "" {
		m.Version = "0.5.3"
		m.UpdateVersion = "0.5.4"
	}
	home, _ := os.UserHomeDir()

	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	// The model holds no derived state of its own any more — it renders
	// whatever snapshot the core last sent (see internal/sessionview). This
	// harness never runs Init(), so nothing would ever arrive on statusCh;
	// sessionview.Once builds the one snapshot a real run's first tick
	// would have, from the same code path, against the fake backend.
	states := map[string]watcher.State{}
	for i, st := range screenStates[screenName] {
		if i < len(sessions) {
			states[sessions[i].WorktreePath] = st
		}
	}
	m.Now = func() time.Time { return usageNow }
	snap := sessionview.Once(be, "", states)
	snap.Usage = screenUsage(screenName)
	if screenName == "usage-codex" {
		snap.Usage = screenUsage("usage")
		snap.Usage.Tokens = &usage.Tokens{WindowDays: 30, Input: 123000, Output: 45000}
		snap.CodexUsage = &usage.Usage{Status: "ok", Windows: []usage.Window{{Kind: "weekly_all", Name: "Week", Percent: 62, Headline: true, Level: "ok"}}, Tokens: &usage.Tokens{WindowDays: 30, Input: 230000, Output: 12000}}
	}
	if screenName == "usage-resets" {
		snap.Usage = &usage.Usage{
			Status:      "ok",
			Windows:     []usage.Window{{Kind: "weekly_all", Name: "Week", Percent: 83, Headline: true, Level: "warn"}},
			LimitResets: &usage.LimitResets{AvailableCount: 2, RedeemableCount: new(1)},
		}
		snap.CodexUsage = &usage.Usage{
			Status:      "ok",
			Windows:     []usage.Window{{Kind: "weekly_all", Name: "Week", Percent: 62, Headline: true, Level: "ok"}},
			LimitResets: &usage.LimitResets{AvailableCount: 1},
		}
	}
	if screenName == "settings-usage-setup" {
		snap.UsageSetup = usage.NotInstalled
	}
	if screenName == "whats-new" {
		snap.WhatsNew = &whatsnew.Notes{Version: "0.6.66", Releases: []whatsnew.Release{
			{Version: "0.6.66", Sections: []whatsnew.Section{
				{Title: "New", Items: []string{"Show what's new after an upgrade, in the TUI and the Mac app"}},
				{Title: "Fixed", Items: []string{"Keep a parked session's cow from reading as working", "Stop the footer clipping mid-word on narrow terminals"}},
			}},
			{Version: "0.6.65", Sections: []whatsnew.Section{
				{Title: "Other changes", Items: []string{"Serve update_available on the Watch snapshot"}},
			}},
		}}
	}
	m.Update(tui.StatusTickMsg{Snap: snap})
	if screenName == "tmux-config-warning" {
		m.Update(tui.TmuxConfigCheckedMsg{Incomplete: true})
	}
	for _, k := range keys {
		msg := keyMsgFor(strings.ReplaceAll(k, "$HOME", home))
		if screenName == "confirm-delete-checking" {
			// Plain Update, not drive(): leaves the "d" press's
			// fetchChangeSummaryCmd undrained so the dialog is caught showing
			// its "checking git status…" note rather than the resolved
			// result.
			m.Update(msg)
			continue
		}
		drive(m, msg)
	}
	if screenName == "help-bottom" || screenName == "update-deb-help" {
		// The overlay viewport gets its content and height on the first View.
		// Initialize it before paging down so narrow screenshots can inspect
		// the command tips at the bottom rather than only the list's first rows.
		m.View()
		for range 5 {
			drive(m, keyMsgFor("pgdown"))
		}
	}

	return m.View(), nil
}

//go:embed samplemodels.json
var sampleModels []byte

func main() {
	screen := flag.String("screen", "list", fmt.Sprintf("screen to render: %s", screenNames()))
	width := flag.Int("width", 100, "terminal width")
	height := flag.Int("height", 32, "terminal height")
	theme := flag.String("theme", "", "theme name (default, terminal, gruvbox, catppuccin)")
	appearance := flag.String("appearance", "", "appearance override (light, dark; empty = auto)")
	flag.Parse()

	out, err := renderScreen(*screen, *width, *height, *theme, *appearance)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uishot: %s\n", err)
		os.Exit(1)
	}

	fmt.Print(out)
}

func screenNames() string {
	names := make([]string, 0, len(screens))
	for name := range screens {
		names = append(names, name)
	}
	sort.Strings(names)
	out := ""
	for i, name := range names {
		if i > 0 {
			out += ", "
		}
		out += name
	}
	return out
}
