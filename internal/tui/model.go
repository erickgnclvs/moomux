package tui

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/erickgnclvs/moomux/internal/browser"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/updatecheck"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/watcher"
	"github.com/erickgnclvs/moomux/internal/whatsnew"
	"sort"
)

// Backend is everything the TUI calls into. main wires the real impl;
// tests can supply fakes.
type Backend interface {
	// CheckTmux reports recommended global settings that the core's running
	// tmux server doesn't satisfy. An error means the check couldn't run.
	CheckTmux() ([]string, error)
	// CreateSession runs the whole new-session transaction — worktree, tmux
	// pane, PR tag, composed first prompt, and typing that prompt into the
	// agent — returning the session plus a hint for anything that degraded
	// without failing the create (e.g. "run: tmux attach -t ..."); a hint is
	// not an error. The sequence and the prompt-composition rules live in
	// the core (see app.CreateSession), so a front end fills in the request
	// and renders what comes back rather than replaying six calls in order.
	CreateSession(req session.CreateRequest) (s session.Session, hint string, err error)
	// OpenSession revives the session if needed and opens a terminal on it.
	// The terminal half is not the core's — it's implemented by the
	// front-end-side wrapper every front end goes through (terminalBackend
	// in main.go), because the machine with a terminal is the one the user
	// is sitting at, not necessarily the one running the core. On App and
	// ipc.Client this is EnsureTmux and nothing else.
	OpenSession(id string) (hint string, err error)
	// StartFresh launches a new conversation in a parked session. The TUI's
	// terminal wrapper attaches after the core succeeds, as with OpenSession.
	StartFresh(id, agent string) (hint string, err error)
	// EnsureTmux revives a session's tmux and agent without opening a
	// terminal — for front ends that attach tmux themselves (the macOS
	// app). The TUI doesn't call it; it lives here because Backend is the
	// core's whole API, and that's what the socket serves.
	EnsureTmux(id string) (hint string, err error)
	DeleteSession(id string) (hint string, err error)
	// WorktreeStatus reports id's worktree as dirty/unpushed, fetching the
	// remote first when it's due; ok is false if status can't be determined.
	// The TUI no longer calls it (the fetch is what made the delete dialog
	// slow — see fetchChangeSummaryCmd), but the socket still serves it.
	WorktreeStatus(id string) (dirty, unpushed, ok bool)
	// ChangeSummary reports id's worktree change counts (files with
	// uncommitted changes, commits unpushed) for the delete dialog, checked
	// fresh and local-only; ok is false if it can't be determined. Routine
	// dirty/unpushed status rides the view stream instead (see
	// sessionview.Watcher).
	ChangeSummary(id string) (filesChanged, unpushedCommits int, ok bool)
	// Capture returns the visible text of each session's active pane, keyed
	// by session id, for a front end that draws a grid of live sessions.
	// Nothing in the TUI calls it — it is already inside one of these panes
	// — but a remote front end has no tmux binary to run capture-pane
	// itself, and the batching (one invocation for the whole set) belongs
	// next to the session-id-to-tmux-name mapping either way. Ids that
	// can't be captured are absent rather than an error: a caller polling
	// this must not read a failure as an empty pane.
	Capture(ids []string) map[string]string
	// Review opens (or reuses) a "review" window in the session's tmux
	// session, running its diff against the base branch. Also not a TUI
	// caller; it is here for the same reason EnsureTmux is — Backend is the
	// core's whole API, and that is what the socket serves. It is a tmux
	// window and not a rendered patch so the diff reaches a real tty and
	// the user's own pager.
	Review(id string) (hint string, err error)
	// SelectWindow moves a live session's tmux session to its next (+1) or
	// previous (-1) window. Not a TUI caller either: it is for a front end
	// that would otherwise type the tmux prefix into the pane.
	SelectWindow(id string, delta int) error
	// Diff is Review's diff as a raw patch rather than a tmux window, for a
	// front end with no tty to open one on (the phone): committed and
	// uncommitted work against the same base, untracked files included,
	// cut at a file boundary past a size cap — see gitwt.Diff. ok is false
	// for a worktree that isn't a git repo. It never needs tmux, so a
	// parked session diffs like a live one.
	Diff(id string) (patch gitwt.Patch, ok bool, err error)
	// ReadBaseFile is a repo-relative path's content at Diff's base — the
	// commit a Diff answered, or resolved afresh when commit is empty —
	// for a front end showing a changed file before and after. ok is false
	// for a file the base doesn't have. Not a TUI caller either.
	ReadBaseFile(id, path, commit string) (data []byte, baseCommit string, ok bool, err error)
	KillTmux(id string) error
	SetSessionTags(id, ticket, pr string) (session.Session, error)
	SetSessionPrompt(id, prompt string) (session.Session, error)
	SetSessionAgent(id, agent string, dangerous bool) (session.Session, error)
	// RenameSession changes id's display name and its live tmux session name.
	RenameSession(id, newName string) (session.Session, error)
	// SetSessionArchived hides (or restores) a session from the default
	// list without touching its tmux session or worktree.
	SetSessionArchived(id string, archived bool) (session.Session, error)
	// SetSessionPinned lists a session first within its project or folder,
	// or stops doing so. Display only — its manual order is untouched.
	SetSessionPinned(id string, pinned bool) (session.Session, error)
	// SetSessionProtected stops DeleteSession from deleting a session.
	SetSessionProtected(id string, protected bool) (session.Session, error)
	// ReorderSessions persists ids, verbatim, as the new manual Order for
	// exactly those sessions. The caller supplies the fully-resolved final
	// order (not a delta) — see internal/app.App.ReorderSessions's doc.
	ReorderSessions(ids []string) error
	MoveProject(name string, delta int) error
	// CreateFolder adds an empty, expanded folder. Folders are one flat
	// global namespace — the name is the id, across every project — so this
	// errors if any project already has a folder by that name.
	CreateFolder(name string) error
	// SetSessionFolder files id under the named folder ("" removes it from
	// any folder), creating the folder on first use. The folder need not
	// have a member in id's project: a folder spans projects.
	SetSessionFolder(id, folder string) (session.Session, error)
	// RenameFolder renames a folder, updating every member session's Folder
	// field to match — in every project, not just one.
	RenameFolder(oldName, newName string) error
	// SetProjectCollapsed persists whether a whole project's group is
	// collapsed. Nothing in the TUI calls it — it shows one project at a
	// time — but it is part of the same display state folders are, and
	// front ends that render projects as a tree reach it over
	// internal/ipc (same arrangement as EnsureTmux above).
	SetProjectCollapsed(project string, collapsed bool) error
	// SetFolderCollapsed persists a folder's collapsed/expanded state.
	SetFolderCollapsed(name string, collapsed bool) error
	// DeleteFolder removes a folder definition and un-parents its members
	// back to top-level, in every project the folder had members in.
	DeleteFolder(name string) error
	// ReorderFolders persists names, verbatim, as the folder-first view's
	// top-level order; folders not named keep their relative order after
	// them, so a caller need not send the complete list. Nothing in the TUI
	// calls it — the TUI stays project-first, where a folder still sits
	// where its first member sits — but it is the folder-level twin of
	// ReorderSessions for front ends that group by folder
	// (sessionview.BuildFolderRows).
	ReorderFolders(names []string) error
	Sessions() []session.Session
	// SuggestedProject is the add-project form's name/repo prefill, from
	// the core's own working directory — see app.SuggestedProject.
	SuggestedProject() (name, repo string)
	OpenCodeOptions(project string) (config.OpenCodeOptions, error)
	OpenCodeModelCatalog() config.OpenCodeModelCatalog
	// AddProject's warning, when non-empty, accompanies a
	// gitwt.ErrNotGitRepo failure — see app.AddProject.
	AddProject(name string, p config.Project) (warning string, err error)
	InitProjectAndAdd(name string, p config.Project) error
	AddPlainProject(name string, p config.Project) error
	UpdateProject(name string, p config.Project) error
	RemoveProject(name string) error
	// SetTheme persists the chosen theme name and appearance override
	// ("light"/"dark"/"" for auto) to config.
	SetTheme(theme, appearance string) error
	// SetAutoSubmitDefault persists the remembered default for the
	// new-session form's auto-submit toggle.
	SetAutoSubmitDefault(autoSubmit bool) error
	// SetSortRecentFirst persists the session list's sort mode.
	SetSortRecentFirst(recentFirst bool) error
	// SetAutoTmux persists whether moomux always relaunches itself inside a
	// dedicated tmux session on startup.
	SetAutoTmux(autoTmux bool) error
	// SetCompactDetail persists whether the detail panel trims itself to the
	// fields most useful at a glance.
	SetCompactDetail(compact bool) error
	// SetTerminalPane persists whether new sessions get a shell pane beside
	// the agent.
	SetTerminalPane(on bool) error
	// SetModelExcluded adds agent's model id to, or removes it from, the
	// list model pickers leave out.
	SetModelExcluded(agent, id string, excluded bool) error
	// SetAgentExcluded hides or shows an agent in pickers.
	SetAgentExcluded(agent string, excluded bool) error
	// ConfigSnapshot returns the backend's current config. Only ever call
	// this from inside a tea.Cmd closure, after the mutation it's reporting
	// on — never from Update()/View() directly (it may do I/O, e.g. an IPC
	// round trip). The result is handed back via a Msg's Cfg field for
	// Update() to apply with *m.cfg = *msg.Cfg — see ProjectAddedMsg and
	// friends in messages.go for why the model never touches the backend's
	// live config directly.
	ConfigSnapshot() config.Config
}

type Mode int

const (
	ModeList Mode = iota
	ModeNewForm
	ModeConfirmDelete
	ModeNewProject
	ModeConfirmDeleteProject
	ModeProjectInitChoice
	ModeTagForm
	ModeHelp
	ModeEditSession
	ModeEditProject
	ModeProjectPicker
	ModeThemePicker
	ModeMultiView
	ModeSearch
	ModeSettings
	ModeFolderForm
	ModeFolders
	ModePickerFilter
	ModeConfirmDeleteFolder
	ModeWhatsNew
	ModeStartFresh
)

// agentNames lists the agent CLIs a session/project can run, in the core's
// order. Every form pairs a selector over this list with its own independent
// "dangerous" toggle row, rather than a single combined "codex (dangerous)"
// -style list — opencode has no permission-skipping flag (see dangerousFlag
// in internal/app), so its toggle is simply a no-op.
//
// Sourced from m.agentOptions, fetched from the backend at startup and then
// replaced by each snapshot's Agents (App.AgentOptions) — this used to be a
// hardcoded copy here that could silently drift from what the core actually
// launches; now the TUI and any other front end read the same table.
func (m *Model) agentNames() []string {
	if len(m.agentOptions) == 0 {
		// A Backend (e.g. an IPC front end) that returns no options at all
		// would otherwise leave every index/modulo against this list
		// (newFormAgentIdx and friends) dividing by zero. A backend serving
		// no agents can't create a session anyway, so this is a floor to
		// keep the form renderable, not a claim about which agent is
		// canonical — that's the core's, and it's the table's first entry.
		return []string{""}
	}
	names := make([]string, len(m.agentOptions))
	for i, o := range m.agentOptions {
		names[i] = o.Name
	}
	return names
}

// pickerAgents keeps the current choice editable even if it was hidden,
// so changing another field never silently changes the session's agent.
func (m *Model) pickerAgents(current string) []string {
	names := m.agentNames()
	first := names[0]
	shown := slices.DeleteFunc(names, func(name string) bool {
		return name != current && m.cfg.AgentExcluded(name)
	})
	if len(shown) == 0 {
		// A hand-edited config can hide every agent. Keep the form usable.
		return []string{first}
	}
	return shown
}

func (m *Model) cycleAgent(current string, step int) int {
	choices := m.pickerAgents(current)
	i := slices.Index(choices, current)
	return m.agentNameIndex(choices[(i+step+len(choices))%len(choices)])
}

func (m *Model) lastVisibleAgent() string {
	choices := m.pickerAgents("")
	if last := config.AgentName(m.cfg.LastAgent); slices.Contains(choices, last) {
		return last
	}
	return choices[0]
}

// modelNamesFor returns agent's model choices, falling back to the first
// agent the core serves — not to a name spelled out here — for an agent the
// table doesn't mention, so the selector always has at least "default".
func (m *Model) modelNamesFor(agent string) []string {
	if agent == "opencode" {
		if m.projectAt(m.newFormProjIdx) == m.openCodeCatalog.key.project {
			return m.shownModels(agent, append([]string{"default"}, m.openCodeCatalog.Models...))
		}
		return []string{"default"}
	}
	for _, o := range m.agentOptions {
		if o.Name == agent && len(o.Models) > 0 {
			return m.shownModels(agent, o.Models)
		}
	}
	if len(m.agentOptions) > 0 {
		return m.agentOptions[0].Models
	}
	return nil
}

// shownModels drops the models the hidden-models screen excluded (read live
// from m.cfg, which the core streams), always keeping "default".
func (m *Model) shownModels(agent string, ids []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		return id != "default" && m.cfg.ModelExcluded(agent, id)
	})
}

// modelLabels returns what a picker shows for agent's model IDs: each one's
// display name from the core (ModelNames), or the ID itself when it has none.
// Only the labels change; the form still stores and submits the ID.
func (m *Model) modelLabels(agent string, ids []string) []string {
	var names map[string]string
	for _, o := range m.agentOptions {
		if o.Name == agent {
			names = o.ModelNames
		}
	}
	labels := make([]string, len(ids))
	for i, id := range ids {
		labels[i] = id
		if n, ok := names[id]; ok {
			labels[i] = n
		}
	}
	return labels
}

// thinkingNamesFor returns the thinking/reasoning-level choices for model
// on agent: the model's own list when the core serves one (ModelThinking),
// else the agent's, with the same core-served fallback as modelNamesFor.
// What a level *means* per agent — a real launch flag
// (-c model_reasoning_effort, --effort), or a phrase prepended to the first
// prompt — is the core's too; see App.FirstPrompt. "default" always means
// "pass/prepend nothing".
func (m *Model) thinkingNamesFor(agent, model string) []string {
	var fallback []string
	if len(m.agentOptions) > 0 {
		fallback = m.agentOptions[0].Thinking
	}
	for _, o := range m.agentOptions {
		if o.Name == agent {
			if levels, ok := o.ModelThinking[model]; ok {
				return levels
			}
			return o.Thinking
		}
	}
	return fallback
}

// newFormAgentModel returns the new-session form's current agent and model
// ("" for an agent not yet chosen).
func (m *Model) newFormAgentModel() (agent, model string) {
	if m.newFormAgentIdx >= 0 {
		agent = m.agentNames()[m.newFormAgentIdx]
	}
	if names := m.newFormModelChoices(agent); m.newFormModelIdx >= 0 && m.newFormModelIdx < len(names) {
		model = names[m.newFormModelIdx]
	}
	return agent, model
}

// newFormThinkingNames is thinkingNamesFor the form's current agent and model.
func (m *Model) newFormThinkingNames() []string {
	agent, model := m.newFormAgentModel()
	if agent == "opencode" {
		return append([]string{"default"}, m.openCodeCatalog.Variants[m.openCodeEffortModel()]...)
	}
	return m.thinkingNamesFor(agent, model)
}

func (m *Model) openCodeAgent() config.OpenCodeAgent {
	c := m.openCodeCatalog
	if c.key.project == m.projectAt(m.newFormProjIdx) && c.agentIdx >= 0 && c.agentIdx < len(c.Agents) {
		return c.Agents[c.agentIdx]
	}
	return config.OpenCodeAgent{}
}

func (m *Model) openCodeEffortModel() string {
	_, model := m.newFormAgentModel()
	if model != "default" {
		return model
	}
	if id := m.openCodeAgent().Model; id != "" && slices.Contains(m.openCodeCatalog.Models, id) {
		return id
	}
	return m.openCodeCatalog.DefaultModel
}

// newFormModelChoices is the new-session form's model selector: the agent's
// shown models, plus newFormExtraModel (a chosen model that dropped out of
// them under the open form: hidden from another front end, or no longer in
// models.json) right after "default", so it isn't swapped for a neighbour.
func (m *Model) newFormModelChoices(agent string) []string {
	choices := m.modelNamesFor(agent)
	if e := m.newFormExtraModel; e != "" && len(choices) > 0 && !slices.Contains(choices, e) {
		return slices.Insert(slices.Clone(choices), 1, e)
	}
	return choices
}

// formSelection is what the new-session form has chosen, by value, so it can
// be put back after the lists under it change.
type formSelection struct {
	agent, model, thinking string
}

// captureFormSelection records the form's choices before a snapshot changes
// the lists they index into, or before submission in case the create fails.
func (m *Model) captureFormSelection() formSelection {
	var s formSelection
	s.agent, s.model = m.newFormAgentModel()
	if names := m.newFormThinkingNames(); m.newFormThinkingIdx >= 0 && m.newFormThinkingIdx < len(names) {
		s.thinking = names[m.newFormThinkingIdx]
	}
	return s
}

// restoreFormSelection re-points the form's indexes at the values s recorded.
// A model that dropped out of its list stays chosen as the extra entry rather
// than becoming a neighbour.
func (m *Model) restoreFormSelection(s formSelection) {
	m.newFormAgentIdx = m.agentNameIndex(s.agent)
	if m.agentNames()[m.newFormAgentIdx] != s.agent {
		m.newFormAgentIdx = m.agentNameIndex(m.pickerAgents("")[0])
		s = formSelection{agent: m.agentNames()[m.newFormAgentIdx]}
		m.newFormExtraModel = ""
	}
	if s.model != "" && s.model != "default" && !slices.Contains(m.newFormModelChoices(s.agent), s.model) {
		m.newFormExtraModel = s.model
	}
	m.newFormModelIdx = max(slices.Index(m.newFormModelChoices(s.agent), s.model), 0)
	m.newFormKeepThinking(s.thinking)
}

// newFormKeepThinking re-points newFormThinkingIdx after the model changes:
// at the same level if the new model offers it, else at "default".
func (m *Model) newFormKeepThinking(prev string) {
	m.newFormThinkingIdx = max(slices.Index(m.newFormThinkingNames(), prev), 0)
}

// agentNameIndex finds agent's position in agentNames, defaulting to 0
// (claude) if it's unrecognized.
func (m *Model) agentNameIndex(agent string) int {
	for i, a := range m.agentNames() {
		if a == agent {
			return i
		}
	}
	return 0
}

// projFormInputCount is the number of plain text inputs in the project form
// (name, repo, base branch, branch prefix). Non-text controls follow at
// fixed offsets from it: focus==projFormInputCount is the emoji selector,
// +1 the dangerous toggle, +2 the worktree toggle.
const projFormInputCount = 4

type projectForm struct {
	inputs   []textinput.Model
	focus    int
	emojiIdx int // index into emojiChoices; 0 is the "auto" (deterministic pick) sentinel
	// emojiChoices is normally projectEmojiChoices, but editProjectForm
	// inserts the project's existing Emoji as its own entry when it isn't
	// one of projectEmojiPalette's glyphs (e.g. hand-edited into the TOML
	// config) — otherwise it would be indistinguishable from "auto" and
	// saving any unrelated field would silently discard it.
	emojiChoices []string
	dangerous    bool // whether new sessions run with the agent's permission-skipping flag
	noWorktree   bool
	err          string
}

type pendingProject struct {
	name string
	p    config.Project
	// warning is the core's note about the path, carried on the
	// not-a-git-repo error that opened the dialog — see App.PathWarning.
	warning string
}

type tagForm struct {
	id     string            // the session the form opened for; Enter tags this one, not whatever the cursor is on by then
	inputs []textinput.Model // [0]=ticket, [1]=PR
	focus  int
}

// sessionFormNameFocus through sessionFormProtectedFocus are the
// sessionForm.focus values for the edit-session form's controls, in tab order.
const (
	sessionFormNameFocus      = 0
	sessionFormAgentFocus     = 1
	sessionFormDangerousFocus = 2
	sessionFormProtectedFocus = 3
	sessionFormFocusCount     = 4
)

type sessionForm struct {
	id        string
	project   string
	nameInput textinput.Model
	agentIdx  int
	dangerous bool
	protected bool
	focus     int // one of the sessionForm*Focus values
	err       string
}

func newSessionForm(id, project, name string, agentIdx int, dangerous, protected bool) sessionForm {
	ni := textinput.New()
	ni.CharLimit = 256
	ni.SetValue(name)
	ni.Focus()
	return sessionForm{
		id:        id,
		project:   project,
		nameInput: ni,
		agentIdx:  agentIdx,
		dangerous: dangerous,
		protected: protected,
	}
}

// folderForm is the single-field form ModeFolderForm uses both to file a
// session under a folder (m.folderFormKind == "assign") and to rename one
// (m.folderFormKind == "rename") — see internal/tui/folders.go.
type folderForm struct {
	input textinput.Model
}

func newFolderForm(placeholder, current string) folderForm {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.Width = 32
	ti.CharLimit = 64
	ti.SetValue(current)
	ti.Focus()
	return folderForm{input: ti}
}

func newTagForm(ticket, pr string) tagForm {
	mk := func(placeholder, value string) textinput.Model {
		ti := textinput.New()
		ti.Placeholder = placeholder
		ti.Width = 48
		ti.CharLimit = 256
		ti.SetValue(value)
		return ti
	}
	tf := tagForm{
		inputs: []textinput.Model{
			mk("ticket url", ticket),
			mk("pr url", pr),
		},
	}
	tf.inputs[0].Focus()
	return tf
}

type Model struct {
	cfg *config.Config
	// cfgAppliedAt is when this front end last applied a config snapshot
	// from one of its own mutations. The snapshot stream also carries a
	// config (sessionview.Snapshot.Cfg), and one built before that write
	// must not be allowed to land on top of it — see applyStreamedCfg.
	cfgAppliedAt time.Time
	backend      Backend
	// agentOptions is the core's agent/model/thinking-level tables, fetched
	// at startup (see New) and refreshed from the stream (setAgentOptions) —
	// the single source every form's agent,
	// model and thinking selectors read from instead of a copy of their own.
	agentOptions []config.AgentOption
	keys         KeyMap
	// client is this front end's own settings (currently just the diff
	// tool), loaded from and saved to clientPath — this machine's file,
	// never the core's served config. See config.Client.
	client     config.Client
	clientPath string
	// draftPath is the new-session form's saved prompt; see draft.go.
	draftPath string
	// settingsInput is the inline editor for the settings screen's one
	// free-text row (diff tool); settingsEditing is whether it has focus.
	settingsInput   textinput.Model
	settingsEditing bool
	// Version is shown in the bottom-right corner of the footer; empty hides it.
	Version string
	// UpdateSteps, set by the front end, is what u shows instead of updating
	// through Homebrew: a .deb or a build from source can't do that.
	// DebUpdateSteps and SourceUpdateSteps are the two it uses.
	UpdateSteps string
	// Now is the clock usage countdowns are measured against; nil means
	// time.Now. Pinned by cmd/uishot so its goldens don't drift.
	Now func() time.Time
	// usage is the core's Claude quota from the last real snapshot, nil when
	// the core sent none. See usageCandidates.
	usage            *usage.Usage
	codexUsage       *usage.Usage
	antigravityUsage *usage.Usage
	// usageSetup is why usage is nil (Snapshot.UsageSetup), for the
	// settings screen's Claude usage row.
	usageSetup string
	// UpdateVersion is the latest GitHub release, set from Snapshot.UpdateAvailable
	// (or a u press); empty unless it's newer than Version.
	UpdateVersion string
	// whatsNew is the release notes ModeWhatsNew shows, picked once from the
	// first snapshot that carries notes (see maybeShowWhatsNew).
	whatsNew []whatsnew.Release
	// whatsNewChecked is set once this run has compared the core's notes with
	// client.WhatsNewSeen, so later snapshots don't ask again.
	whatsNewChecked bool
	// relaunchPending: the upgrade finished while a create was in flight;
	// quit (and relaunch) once the creates drain.
	relaunchPending bool
	// updating is true while runUpdateCmd's `brew upgrade` is in flight, so
	// a repeat press of Update doesn't shell out twice concurrently.
	updating bool
	// Relaunch is set right before quitting once an update installs
	// successfully. main() checks it after p.Run() returns and, if set,
	// execs the freshly-installed binary in place of this process.
	Relaunch bool

	projects     []string
	activeProj   int
	sessions     []session.Session
	showArchived bool // when true, the list shows archived sessions instead of active ones
	cursor       int
	// views is everything derived about each session — effective state,
	// label, quip, git/PR status, first prompt — keyed by session id and
	// replaced wholesale on every snapshot. The core computes it (see
	// internal/sessionview); the TUI only renders it, which is why there
	// are no per-session caches or refresh policies left here.
	views map[string]sessionview.View
	// snapSessions is the session list the last snapshot carried, already
	// in display order. nil means "ask the backend instead" — the state
	// before the first snapshot, and briefly after a mutation this client
	// made (see sessionsChanged).
	snapSessions []session.Session
	// snapOrder is that list's positions by session id, kept so the backend
	// fallback can be put back into the order the core last served rather
	// than rendering in raw store order for a frame.
	snapOrder  map[string]int
	statusCh   <-chan sessionview.Snapshot
	cancelPoll context.CancelFunc
	// Nudge asks the core for a snapshot now rather than at its next tick.
	// Set by main once the source is running; nil in tests, hence nudge().
	Nudge func()

	// sessCache memoizes the session list for the duration of one Update
	// or one View pass — see allSessions.
	sessCache      []session.Session
	sessCacheValid bool
	// detailHeights memoizes maxDetailContentHeight's synthetic probe render
	// for the same pass, keyed by everything the answer depends on. Cleared
	// alongside sessCache; see invalidateSessions.
	detailHeights map[detailHeightKey]int

	mode                    Mode
	freshForm               freshForm
	nameInput               textinput.Model
	branchInput             textinput.Model
	baseBranchInput         textinput.Model
	ticketInput             textinput.Model
	prInput                 textinput.Model
	promptInput             textarea.Model
	newFormGeneration       uint64
	promptPastePending      bool
	openCodeCatalog         openCodeCatalog
	openCodeDiscoveries     map[openCodeProject]openCodeDiscovery
	newFormFocus            int // 0=project selector, 1=nameInput, 2=branchInput, 3=baseBranchInput, 4=promptInput, 5=ticketInput, 6=prInput, 7=agent selector, 8=model selector, 9=thinking selector, 10=open-terminal toggle, 11=auto-submit toggle
	newFormErr              string
	newFormAgentIdx         int    // index into agentNames; preset to the last agent used
	newFormModelIdx         int    // index into newFormModelChoices(chosen agent); 0 ("default") initially, reset on agent change
	newFormExtraModel       string // a chosen model that dropped out of the shown list under the open form; see newFormModelChoices
	newFormThinkingIdx      int    // index into newFormThinkingNames(); 0 ("default") initially, reset on agent change, kept by name on model change
	newFormProjIdx          int    // project selector in the new-session form; index into m.projects
	newFormOpenInBackground bool   // whether to skip opening a terminal window for the new session; off by default
	newFormAutoSubmit       bool   // whether to press Enter after typing the first prompt into the pane; seeded from cfg.AutoSubmitDefault
	projForm                projectForm
	sessionForm             sessionForm
	editProjectName         string
	tagForm                 tagForm
	folderForm              folderForm
	// folderFormKind is "assign" (filing a session into a folder) or
	// "rename" (renaming a folder), deciding both what Enter does in
	// updateFolderForm and which of folderFormSessionID/folderFormOldName is
	// the relevant target.
	folderFormKind string
	// folderDeleteName is the folder ModeConfirmDeleteFolder is asking
	// about — deleting one is unmakeable in a keystroke (every member has
	// to be re-filed by hand), so it confirms like the other deletes do.
	folderDeleteName    string
	folderFormSessionID string // set when folderFormKind == "assign"
	folderFormOldName   string // set when folderFormKind == "rename"
	// folderCursor indexes the global folder-name list (see
	// currentFolders) while ModeFolders is open.
	folderCursor int
	// reorderInFlight is true while a dispatchReorder persist is running.
	// reorderDirty means another reorder happened locally while it was in
	// flight; dispatchReorder's completion handler fires one more persist
	// (carrying whatever the latest m.sessions order is by then) instead of
	// letting a second persist run concurrently — see dispatchReorder's doc
	// for why two in-flight persists at once can silently revert a move.
	reorderInFlight bool
	reorderDirty    bool
	// reorderPending is the order the deferred persist should send: the
	// latest one computed locally while a write was in flight.
	reorderPending []string
	pickerCursor   int // index into m.projects while ModeProjectPicker is open
	searchInput    textinput.Model
	// searchResults is the flattened, filtered session list (every project,
	// active + archived) while ModeSearch is open, recomputed on every
	// keystroke by refreshSearchResults. searchCursor indexes into it.
	searchResults []session.Session
	searchCursor  int
	// confirmGit starts out as whatever the last snapshot said (possibly
	// stale or empty) the instant ModeConfirmDelete opens, so the dialog
	// never pauses. confirmChecking is true while a fresh
	// fetchChangeSummaryCmd for the session is in flight; the dialog shows a
	// small loading note until it resolves and confirmGit is updated for real
	// (see ChangeSummaryMsg in update.go). confirmAck becomes true once the user has pressed y
	// through a dirty/unpushed warning once; a second y then actually deletes.
	confirmGit      gitStatusInfo
	confirmChecking bool
	confirmAck      bool
	// confirmID is the session the single-delete dialog opened for. The
	// dialog acts on this, never on m.cursor: a late result or a snapshot
	// can move the cursor while the dialog is open.
	confirmID string
	// confirmSummary is the file/commit-count detail for the warning line in
	// the delete dialog, from the same check that resolves confirmGit.
	confirmSummary changeSummary
	// marked is the batch-delete selection, by session id (see
	// batchdelete.go). Ids rather than indexes, so marks survive switching
	// projects and the list re-sorting under them. While it's non-empty, d
	// opens the batch dialog instead of the single one.
	marked map[string]bool
	// parkArmed is the session id a first x press (on a working agent) is
	// waiting to confirm; any other key clears it.
	parkArmed string
	// batchIDs is what the open batch dialog will delete, and batchSummary
	// their fresh checks. batchIDs is nil whenever ModeConfirmDelete is the
	// single-session dialog, which is how the two tell themselves apart.
	batchIDs     []string
	batchSummary map[string]changeSummary
	// deleting hides a confirmed batch from every list at once, while
	// deleteBatchCmd works through it one session at a time — without it
	// the rows trickle out as each delete lands. Cleared when the batch
	// finishes; a session that failed to delete is still in the store, so
	// it simply reappears.
	deleting map[string]bool
	// pickerFilterCursor indexes the agent or model visibility rows.
	pickerFilterCursor int
	filterAgents       bool
	modelFilterCatalog config.OpenCodeModelCatalog
	modelFilterRequest uint64
	// themeCursor is an index into themeNames while ModeThemePicker is open.
	// previewAppearance holds the appearance being live-previewed there
	// ("", "light", or "dark") until Enter persists it or Esc reverts to
	// m.cfg.Appearance — cfg itself isn't touched until the user confirms.
	themeCursor       int
	previewAppearance string
	// settingsCursor is an index into settingsRows while ModeSettings is open.
	settingsCursor int
	// projectDialogReturn is where ModeConfirmDeleteProject/ModeEditProject/
	// ModeNewProject send the user back to (cancel, error, or success) —
	// ModeList when P/D/E was pressed there, ModeProjectPicker when
	// p/d/e was pressed in the picker. Also read by finishProjectAdded to
	// decide whether a successful add returns to the picker or opens the
	// new-session form.
	projectDialogReturn Mode
	// sessionDialogReturn is where a session-level dialog (new/delete/tag/
	// edit-session, help) sends the user back to once it closes — ModeList
	// normally, or ModeMultiView when it was opened from there (see
	// updateMultiView's delegation to updateList). Mirrors
	// projectDialogReturn's role for the project dialogs.
	sessionDialogReturn Mode
	pending             pendingProject
	flash               string
	flashKind           string // "info" or "error"
	tmuxConfigWarning   bool
	flashTime           time.Time
	busy                bool // true while a background op (e.g. a settings save) is in flight; suppresses flash expiry
	// creating holds the first prompt of each session create still in
	// flight; its length is how many. Creates overlap — the form reopens
	// while earlier ones are still running — so this is a list, not a flag.
	creating []string
	// failedCreates are creates that failed while another new-session form
	// was open, oldest first. Reopening the failed one over it would lose
	// whatever was being typed there, so n brings each back in turn.
	failedCreates []CreateFailedMsg
	// forceCopyLinks overrides browser.Remote()'s auto-detection, forcing
	// ticket/PR clicks to copy instead of open. Auto-detection has no
	// signal at all for transports like mosh that don't set SSH_TTY/
	// SSH_CONNECTION/SSH_CLIENT, so this lets a user force the behavior
	// from inside the running session instead of needing shell/env access
	// on the host. Toggled with R; there's no "force open" counterpart —
	// if auto-detection isn't already saying remote, links just open.
	forceCopyLinks bool

	// multiFocus is a global index into m.projects — which project Tab/
	// Shift-Tab and Up/Down/Open act on while ModeMultiView is active. It can
	// point outside the currently visible window (see multiOffset); that's
	// exactly what tells ensureMultiFocusVisible to slide the window.
	multiFocus int
	// multiOffset is the index of the first project shown in ModeMultiView's
	// side-by-side panels — panning this is how focus moving past either
	// edge of the visible window "slides" the view instead of the focused
	// project just going off-screen.
	multiOffset int
	// multiCursors is each project's selected row within its own panel in
	// ModeMultiView, keyed by project name so it survives switching focus
	// away and back. Unlike m.cursor (a single index into the one active
	// project's m.sessions), multi-view shows several projects' lists at
	// once and each needs its own independent selection.
	multiCursors map[string]int
	// multiPinned is a project name multiViewEligibleProjects() shows even
	// though it wouldn't otherwise qualify — set when the project picker
	// jumps to a project with nothing to show yet (see updateProjectPicker),
	// so multi-view actually lands on it instead of leaving it invisible.
	// Cleared as soon as focus moves elsewhere (Tab/Shift-Tab); it's a
	// one-shot "show me this one," not a standing exception.
	multiPinned string

	width, height int

	linkHits        []resolvedLinkHit
	rowHits         []resolvedRowHit
	folderHits      []resolvedFolderHit
	panelHits       []resolvedPanelHit
	overlayViewport viewport.Model
	overlayMode     Mode
	overlayFocus    int
}

// resolvedLinkHit is a linkHit translated into absolute terminal
// coordinates, computed fresh on every View() call and consulted by the
// mouse handler in Update() to resolve a click to a session's ticket/PR URL.
type resolvedLinkHit struct {
	sessionID string
	url       string
	copyOnly  bool
	y         int
	x0, x1    int // half-open column range
}

// resolvedRowHit is a rowHit translated into absolute terminal coordinates,
// computed fresh on every View() call and consulted by the mouse handler in
// Update() to resolve a click anywhere on a session's row (not just its
// ticket/PR icons) to that session.
type resolvedRowHit struct {
	sessionID string
	y         int
	x0, x1    int // half-open column range
}

// resolvedFolderHit is a folder header's line in absolute terminal
// coordinates. Headers aren't a cursor stop — the cursor is a session index
// — so clicking one is how a folder gets collapsed or expanded without
// opening the Folders overlay.
type resolvedFolderHit struct {
	folder string
	y      int
	x0, x1 int // half-open column range
}

// resolvedPanelHit records one ModeMultiView panel's full rendered
// rectangle (border included) in absolute terminal coordinates, computed
// fresh by renderMultiView on every View() call. It's the fallback the mouse
// handler in Update() consults when a click doesn't land on a link or a
// session row — e.g. the detail pane, the panel's title line, or empty
// space below a short list — so clicking anywhere in a project's panel
// picks that project, not just its session rows.
type resolvedPanelHit struct {
	project string
	x0, x1  int // half-open column range
	y0, y1  int // half-open row range
}

// panelAt returns the project whose panel rectangle contains absolute
// terminal coordinates (x, y), if any.
func (m *Model) panelAt(x, y int) (string, bool) {
	for _, h := range m.panelHits {
		if x >= h.x0 && x < h.x1 && y >= h.y0 && y < h.y1 {
			return h.project, true
		}
	}
	return "", false
}

// updateLinkHits recomputes m.linkHits and m.rowHits in absolute terminal
// coordinates from the list- and detail-local hits produced during
// rendering. It's a no-op (clearing hits) outside ModeList and ModeMultiView,
// since panels aren't clickable behind an overlay. ModeMultiView only ever
// reaches here via renderListView's own single-project fallback (see
// renderMultiView) — its actual multi-panel layout computes and appends its
// own hits directly (one origin per panel) and never calls this. Either way
// m.panelHits (the real multi-panel layout's own project-rectangle hits) is
// cleared here too — it's stale outside that layout, e.g. right after a
// resize drops down to a single panel.
func (m *Model) updateLinkHits(header string, listHits, detailHits []linkHit, detailX, detailY int, listRows []rowHit, listHeaders []folderHit, listWidth int) {
	m.panelHits = nil
	if m.mode != ModeList && m.mode != ModeMultiView {
		m.linkHits = nil
		m.rowHits = nil
		m.folderHits = nil
		return
	}
	m.linkHits = m.linkHits[:0]
	appendHits := func(hits []linkHit, originX, originY int) {
		for _, h := range hits {
			m.linkHits = append(m.linkHits, resolvedLinkHit{
				sessionID: h.sessionID,
				url:       h.url,
				copyOnly:  h.copyOnly,
				y:         originY + h.line,
				x0:        originX + h.col0,
				x1:        originX + h.col1,
			})
		}
	}
	listX := panelBorder.GetBorderLeftSize() + panelBorder.GetPaddingLeft()
	listY := lipgloss.Height(header) + panelBorder.GetBorderTopSize()
	appendHits(listHits, listX, listY)
	appendHits(detailHits, detailX, detailY)

	m.rowHits = m.rowHits[:0]
	for _, r := range listRows {
		m.rowHits = append(m.rowHits, resolvedRowHit{
			sessionID: r.sessionID,
			y:         listY + r.line,
			x0:        listX,
			x1:        listX + listWidth,
		})
	}

	m.folderHits = m.folderHits[:0]
	for _, h := range listHeaders {
		if m.activeProj >= len(m.projects) {
			break
		}
		m.folderHits = append(m.folderHits, resolvedFolderHit{
			folder: h.folder,
			y:      listY + h.line,
			x0:     listX,
			x1:     listX + listWidth,
		})
	}
}

// folderHeaderAt returns the folder header at absolute terminal
// coordinates (x, y), if any — a click there toggles it.
func (m *Model) folderHeaderAt(x, y int) (folder string, ok bool) {
	for _, h := range m.folderHits {
		if y == h.y && x >= h.x0 && x < h.x1 {
			return h.folder, true
		}
	}
	return "", false
}

// sessionRowAt returns the session ID whose row contains absolute terminal
// coordinates (x, y), for turning a mouse click anywhere on a row (mobile
// clients can't easily land a tap on the exact cursor column) into a
// selection.
func (m *Model) sessionRowAt(x, y int) (string, bool) {
	for _, h := range m.rowHits {
		if y == h.y && x >= h.x0 && x < h.x1 {
			return h.sessionID, true
		}
	}
	return "", false
}

// isRemote decides whether a ticket/PR icon click should copy the URL
// (true) or open it in a browser (false), honoring the user's R toggle
// before falling back to browser.Remote()'s SSH auto-detection.
func (m *Model) isRemote() bool {
	return m.forceCopyLinks || browser.Remote()
}

// linkAt returns the URL of the ticket/PR/tmux icon at absolute terminal
// coordinates (x, y), if any, and whether it must always be copied rather
// than opened in a browser (true for non-URL text like a tmux command).
func (m *Model) linkAt(x, y int) (string, bool) {
	for _, h := range m.linkHits {
		if y == h.y && x >= h.x0 && x < h.x1 {
			return h.url, h.copyOnly
		}
	}
	return "", false
}

func New(cfg *config.Config, backend Backend, agentOptions []config.AgentOption, statusCh <-chan sessionview.Snapshot, cancel context.CancelFunc) *Model {
	ti := textinput.New()
	ti.Placeholder = "session name (optional)"
	ti.CharLimit = 64
	ti.Width = 40

	bi := textinput.New()
	bi.Placeholder = "existing branch (optional)"
	bi.CharLimit = 128
	bi.Width = 40

	bbi := textinput.New()
	bbi.Placeholder = "base branch (optional, defaults to project's)"
	bbi.CharLimit = 128
	bbi.Width = 40

	tki := textinput.New()
	tki.Placeholder = "ticket url (optional)"
	tki.CharLimit = 256
	tki.Width = 40

	pri := textinput.New()
	pri.Placeholder = "PR url (optional)"
	pri.CharLimit = 256
	pri.Width = 40

	si := textinput.New()
	si.Placeholder = "session name"
	si.CharLimit = 64
	si.Width = 40

	pi := textarea.New()
	pi.Placeholder = "first prompt (optional)"
	pi.CharLimit = 4096
	pi.ShowLineNumbers = false
	pi.Prompt = "> "
	pi.SetHeight(4)
	pi.SetWidth(40)
	// "shift+enter" can't be told apart from plain "enter" over a raw
	// terminal (no kitty keyboard protocol here), so binding it as a
	// separate newline key silently submitted the form instead — see
	// updateNewForm's Enter case, which only treats Enter as a global
	// submit outside this field.
	pi.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("enter", "ctrl+j", "ctrl+m"), key.WithHelp("enter", "newline"))

	// own decouples m.cfg from cfg: locally cfg is the same *config.Config
	// App itself mutates from tea.Cmd goroutines (see App.Cfg's doc
	// comment), and over the socket ipc.Client used to keep it refreshed in
	// place from a Cmd goroutine too — either way, Update()/View() read
	// m.cfg's fields unlocked from the event-loop goroutine, so the model
	// must own memory nothing else ever writes. Every config-mutating Cmd
	// instead hands Update() a fresh snapshot via a Msg's Cfg field (see
	// ProjectAddedMsg and friends), applied with *m.cfg = *msg.Cfg.
	own := cfg.Clone()
	// The front end's own settings come from this machine's file, not from
	// cfg — over a socket cfg is the core's, possibly on another host. A
	// missing or unreadable file just means "nothing configured".
	clientPath := config.ClientPath()
	client, err := config.LoadClient(clientPath)
	if err != nil {
		slog.Warn("read client config", "path", clientPath, "err", err)
	}
	m := &Model{
		cfg:             &own,
		client:          client,
		clientPath:      clientPath,
		draftPath:       newSessionDraftPath(),
		backend:         backend,
		agentOptions:    agentOptions,
		keys:            DefaultKeyMap(),
		views:           map[string]sessionview.View{},
		detailHeights:   map[detailHeightKey]int{},
		statusCh:        statusCh,
		cancelPoll:      cancel,
		nameInput:       ti,
		branchInput:     bi,
		baseBranchInput: bbi,
		ticketInput:     tki,
		prInput:         pri,
		promptInput:     pi,
		searchInput:     si,
		overlayViewport: viewport.New(1, 1),
		overlayMode:     ModeList,
		overlayFocus:    -1,
		multiCursors:    map[string]int{},
	}
	m.projects = cfg.OrderedProjectNames()
	// Land on the first project with active sessions rather than always
	// project 0 — a config-order project with nothing going on isn't a
	// useful thing to open on by default when another one has active work.
	for i, name := range m.projects {
		if m.projectHasSessions(name) {
			m.activeProj = i
			break
		}
	}
	m.refreshSessions()
	// views is deliberately left empty here — the first snapshot arrives
	// asynchronously, rather than blocking the first render on a tmux list
	// and a sweep of git calls. Until it lands, viewFor's fallback reads
	// every session as parked, which self-corrects within one render.
	if len(m.projects) == 0 {
		m.mode = ModeNewProject
		m.projForm = m.newProjectForm()
	} else {
		// Multi-view is the primary view now — it already collapses to the
		// classic single-project layout whenever only one project would show
		// (see renderMultiView), so this costs nothing when there's just one
		// project and surfaces the rest at a glance when there's more.
		m.mode = ModeMultiView
		if idx := indexOfProject(m.multiViewEligibleProjects(), m.projects[m.activeProj]); idx >= 0 {
			m.multiFocus = idx
		}
	}
	return m
}

// allSessions returns backend.Sessions(), memoized for the rest of the
// current Update or View pass.
//
// Both passes ask for the session list many times over — measured at 15
// calls for one View of an eight-project list and 6 more for one
// StatusTickMsg, since every panel-count, eligible-project and per-project
// filter helper fetches it again.
//
// Normally it doesn't cost a backend call at all: the list rides the
// snapshot stream, in display order (see sessionview.Snapshot.Sessions), so
// rendering reads memory. It used to be a sessions.json read, unmarshal and
// sort (57us and 45 KB with 29 sessions) — or, on the socket-backed
// backend, a whole unix round trip — twice per keystroke.
//
// The backend fallback covers startup, before the first snapshot lands, and
// the moment right after a mutation this client made, where the streamed
// list is a beat behind the store. Nothing mutates the backend from the
// Update goroutine — every mutator runs inside a tea.Cmd and reports back
// as a message — so one snapshot per pass is exactly as fresh as re-reading
// it 21 times.
func (m *Model) allSessions() []session.Session {
	if !m.sessCacheValid {
		m.sessCache = m.snapSessions
		if m.sessCache == nil {
			m.sessCache = m.inLastServedOrder(m.backend.Sessions())
		}
		if len(m.deleting) > 0 {
			// A filtered copy: sessCache may alias snapSessions.
			kept := make([]session.Session, 0, len(m.sessCache))
			for _, s := range m.sessCache {
				if !m.deleting[s.ID] {
					kept = append(kept, s)
				}
			}
			m.sessCache = kept
		}
		m.sessCacheValid = true
	}
	return m.sessCache
}

// inLastServedOrder puts a backend read back into the order the core last
// served, appending anything it hasn't seen yet. The backend answers in
// store order, without the pinned-first grouping the core owns — so rendering
// it raw made every mutation visibly re-shuffle the list for one round trip
// and then snap back when the nudged snapshot landed. Reordering to a
// remembered answer is not the same as re-deriving the rule: sessions the
// core hasn't ranked simply go last, until it has.
func (m *Model) inLastServedOrder(all []session.Session) []session.Session {
	if len(m.snapOrder) == 0 {
		return all
	}
	rank := func(id string) int {
		if i, ok := m.snapOrder[id]; ok {
			return i
		}
		return len(m.snapOrder)
	}
	out := append([]session.Session(nil), all...)
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i].ID) < rank(out[j].ID) })
	return out
}

// sessionsChanged is called by every handler for a mutation this client
// made. It drops the streamed list and asks the core for a fresh snapshot
// right away; until that lands, allSessions reads the backend directly, so a
// handler acting on the change in the same pass — moving the cursor off a
// deleted session, focusing a newly created one — sees it immediately
// instead of a frame late.
func (m *Model) sessionsChanged() {
	m.snapSessions = nil
	m.invalidateSessions()
	m.nudge()
}

// detailHeightKey is everything maxDetailContentHeight's answer depends on:
// the panel width it's measuring for, the terminal width (which decides
// whether the header already shows a cow), and compact mode.
type detailHeightKey struct {
	width, screenWidth int
	compact            bool
}

// invalidateSessions drops the per-pass memos. Called at the top of both
// Update and View, so each pass computes them at most once but never
// carries one across passes.
func (m *Model) invalidateSessions() {
	m.sessCacheValid = false
	clear(m.detailHeights)
}

// gitStatusInfo is a session's git worktree status. ok is false when it
// couldn't be determined (unknown session, not a git repo, or simply not
// fetched yet), in which case dirty/unpushed are meaningless.
type gitStatusInfo struct {
	dirty, unpushed, ok bool
}

// changeSummary is the file/commit-count detail for one session's delete
// dialog warning line. ok is false when it couldn't be determined, in which
// case the counts are meaningless and the dialog falls back to its plain
// dirty/unpushed wording.
type changeSummary struct {
	filesChanged, unpushedCommits int
	ok                            bool
}

// fetchChangeSummaryCmd is the delete dialog's fresh check, run off the
// event-loop goroutine once per delete-key-press. It is local git only: the
// core's WorktreeStatus also fetches the remote, 2-4s the dialog used to sit
// on. A stale remote ref can only over-report unpushed commits.
func fetchChangeSummaryCmd(backend Backend, id string) tea.Cmd {
	return func() tea.Msg {
		files, commits, ok := backend.ChangeSummary(id)
		return ChangeSummaryMsg{ID: id, Summary: changeSummary{filesChanged: files, unpushedCommits: commits, ok: ok}}
	}
}

// viewFor returns s's derived state as the core computed it.
//
// The fallback covers exactly one moment: the frames before the first
// snapshot arrives. It reads as parked rather than blank, and calls the
// core's own Label/Quip rather than keeping a second copy of that wording
// here — the whole point of serving them.
func (m *Model) viewFor(id string) sessionview.View {
	if v, ok := m.views[id]; ok {
		return v
	}
	return sessionview.View{
		ID:    id,
		State: watcher.Parked,
		Label: sessionview.Label(watcher.Parked),
		Quip:  sessionview.Quip(id, watcher.Parked),
	}
}

// gitStatusOf adapts a view's git fields to the shape the delete dialog
// takes, so its on-demand fetch and the streamed snapshot are
// interchangeable there.
func (m *Model) gitStatusOf(id string) gitStatusInfo {
	v := m.viewFor(id)
	return gitStatusInfo{dirty: v.Dirty, unpushed: v.Unpushed, ok: v.GitOK}
}

// nudge asks the core for a fresh snapshot now, for the moments where
// waiting out the tick is visible — a session just created, or just parked.
func (m *Model) nudge() {
	if m.Nudge != nil {
		m.Nudge()
	}
}

func (m *Model) refreshProjects() {
	// newFormProjIdx indexes m.projects too: re-anchor it by name so a
	// project added or moved elsewhere doesn't retarget an open form.
	formName := m.projectAt(m.newFormProjIdx)
	m.projects = m.cfg.OrderedProjectNames()
	if formName != "" {
		if i := indexOfProject(m.projects, formName); i >= 0 {
			m.newFormProjIdx = i
		} else {
			m.newFormProjIdx = -1 // gone: make the user choose again
		}
	}
	if m.activeProj >= len(m.projects) {
		m.activeProj = 0
	}
	if m.pickerCursor >= len(m.projects) {
		m.pickerCursor = 0
	}
}

// newProjectForm builds the add-project form, pre-filling name/repo with
// whatever the core suggests (its own working directory, when that looks
// usable — see app.SuggestedProject).
func (m *Model) newProjectForm() projectForm {
	mk := func(placeholder string, width int) textinput.Model {
		ti := textinput.New()
		ti.Placeholder = placeholder
		ti.Width = width
		ti.CharLimit = 256
		return ti
	}
	pf := projectForm{
		inputs: []textinput.Model{
			mk("name (e.g. my-app)", 32),
			mk("repo path (e.g. ~/code/my-app)", 48),
			mk("base branch (default: main)", 24),
			mk("branch prefix (optional)", 24),
		},
		emojiChoices: projectEmojiChoices,
	}
	if name, repo := m.backend.SuggestedProject(); repo != "" {
		pf.inputs[0].SetValue(name)
		pf.inputs[1].SetValue(repo)
	}
	// Repo first, as newProjectFocuses renders it.
	pf.inputs[1].Focus()
	pf.focus = 1
	return pf
}

func (m *Model) editProjectForm(name string, p config.Project) projectForm {
	pf := m.newProjectForm()
	pf.inputs[0].SetValue(name)
	pf.inputs[1].SetValue(p.Repo)
	pf.inputs[2].SetValue(p.BaseBranch)
	pf.inputs[3].SetValue(p.BranchPrefix)
	pf.emojiIdx = 0
	for i, e := range projectEmojiPalette {
		if e == p.Emoji {
			pf.emojiIdx = i + 1
			break
		}
	}
	if p.Emoji != "" && pf.emojiIdx == 0 {
		// p.Emoji isn't one of the palette's glyphs — keep it as its own
		// selectable entry (right after "auto") instead of collapsing it
		// into the auto sentinel, which would silently discard it the next
		// time this project is saved without touching the emoji field.
		pf.emojiChoices = append([]string{"auto", p.Emoji}, projectEmojiPalette...)
		pf.emojiIdx = 1
	}
	pf.dangerous = p.Dangerous
	pf.noWorktree = p.NoWorktree
	return pf
}

// projectSessionCountFor returns how many sessions a project has, archived
// or not — a project can only be removed once it has none. Takes a name
// rather than using the active project: removing one is a project-picker
// action, checked against the highlighted entry.
func (m *Model) projectSessionCountFor(proj string) int {
	n := 0
	for _, s := range m.allSessions() {
		if s.Project == proj {
			n++
		}
	}
	return n
}

// projectHasSessions reports whether the named project has any session
// matching the current archived/active view — used to skip empty projects
// when cycling. It must respect m.showArchived: a project with only
// archived sessions is "empty" while viewing the active list, else cycling
// lands you on a project whose list renders empty anyway.
func (m *Model) projectHasSessions(name string) bool {
	for _, s := range m.allSessions() {
		if s.Project == name && s.Archived == m.showArchived {
			return true
		}
	}
	return false
}

// nextNonEmptyProject returns the index to land on when cycling projects in
// the given direction (+1/-1), skipping projects with no sessions. If every
// other project is empty and the current one has sessions, it stays put. If
// every project including the current one is empty, it takes one step, so
// cycling never gets stuck — that's how you still reach an empty project on
// purpose.
func (m *Model) nextNonEmptyProject(dir int) int {
	n := len(m.projects)
	if n == 0 {
		return 0
	}
	i := m.activeProj
	for step := 0; step < n-1; step++ {
		i = (i + dir + n) % n
		if m.projectHasSessions(m.projects[i]) {
			return i
		}
	}
	if m.projectHasSessions(m.projects[m.activeProj]) {
		return m.activeProj
	}
	return (m.activeProj + dir + n) % n
}

// archivedCount returns how many archived sessions the active project has.
func (m *Model) archivedCount() int {
	if len(m.projects) == 0 {
		return 0
	}
	proj := m.projects[m.activeProj]
	n := 0
	for _, s := range m.allSessions() {
		if s.Project == proj && s.Archived {
			n++
		}
	}
	return n
}

// focusSession moves the cursor onto id, if it's in the current list. A
// no-op otherwise, which is what callers want after a refresh that may have
// filtered the session out (archived, deleted, or now in another project).
// focusSession moves the cursor to id, reporting whether it was there to
// move to. A session filed under a collapsed folder is not in m.sessions at
// all, so callers that jump to an arbitrary session (search) have to notice
// the miss and expand the folder rather than silently leaving the cursor —
// and whatever the next keypress acts on — on some other session.
func (m *Model) focusSession(id string) bool {
	for i, s := range m.sessions {
		if s.ID == id {
			m.cursor = i
			return true
		}
	}
	return false
}

// neighborSessionID returns the ID of whichever session should take over the
// selection once the one at m.cursor drops out of the current view (deleted,
// or archived/restored past the showArchived filter) — whichever is directly
// below it, or above if it was last. Call it at the moment the delete/archive
// actually fires (before the mutation's own async result arrives), and thread
// the result through the resulting message (SessionDeletedMsg.NextID /
// SessionArchivedMsg.NextID) rather than recomputing it once that message
// lands: a snapshot can resort the list before it does (another front end
// reorders or pins), independently of the deletion itself.
// refreshSessions' own selectedID-preserving logic can't anchor through that
// resort because the previously-selected session is the one disappearing —
// so without pinning the neighbor up front, the cursor can visibly hop twice
// for one delete: once from the resort, once from the list
// shrinking.
func (m *Model) neighborSessionID() string {
	return m.neighborOf(m.cursor)
}

// neighborOf is neighborSessionID for the session at index i.
func (m *Model) neighborOf(i int) string {
	if i < 0 || i >= len(m.sessions) {
		return ""
	}
	if i+1 < len(m.sessions) {
		return m.sessions[i+1].ID
	}
	if i-1 >= 0 {
		return m.sessions[i-1].ID
	}
	return ""
}

// indexOfSession returns where id sits in m.sessions, or -1.
func (m *Model) indexOfSession(id string) int {
	for i, s := range m.sessions {
		if s.ID == id {
			return i
		}
	}
	return -1
}

// cursorOn reports whether the cursor is on session id. Async results that
// would refocus the list check it first, so a late result for a session the
// user has moved off doesn't drag the cursor back.
func (m *Model) cursorOn(id string) bool {
	return m.cursor >= 0 && m.cursor < len(m.sessions) && m.sessions[m.cursor].ID == id
}

// refreshSessionsFocusing refreshes the session list and, if nextID is set,
// lands the cursor there instead of wherever refreshSessions' own
// (deleted/archived-session-relative) fallback would leave it. nextID should
// come pre-pinned from neighborSessionID at the moment the delete/archive
// was fired — see SessionDeletedMsg for why recomputing it here, from
// whatever m.sessions has become by the time this message arrives, isn't
// good enough.
func (m *Model) refreshSessionsFocusing(nextID string) {
	m.refreshSessionsAndSync()
	if nextID == "" {
		return
	}
	m.focusSession(nextID)
	if m.mode == ModeMultiView && m.activeProj < len(m.projects) {
		m.leaveSingleProjectContext(m.projects[m.activeProj])
	}
}

func (m *Model) refreshSessions() {
	if len(m.projects) == 0 {
		m.sessions = nil
		return
	}
	var selectedID string
	if m.cursor >= 0 && m.cursor < len(m.sessions) {
		selectedID = m.sessions[m.cursor].ID
	}

	// One pass produces both the sessions the cursor indexes and the lines
	// they render as, so the two can't disagree — see visibleList.
	_, sessions := m.visibleList(m.projects[m.activeProj])
	m.sessions = sessions

	if selectedID != "" {
		m.focusSession(selectedID)
	}
	if m.cursor >= len(m.sessions) {
		if len(m.sessions) == 0 {
			m.cursor = 0
		} else {
			m.cursor = len(m.sessions) - 1
		}
	}
	if m.mode == ModeConfirmDelete && m.batchIDs == nil && m.indexOfSession(m.confirmID) < 0 {
		m.mode = m.sessionDialogReturn // its session is gone: nothing left to confirm
	}
}

func (m *Model) Init() tea.Cmd {
	return tea.Batch(listenStatus(m.statusCh), tickFlash(), m.prefetchOpenCodeOptions(), m.checkTmux)
}

func (m *Model) checkTmux() tea.Msg {
	mismatches, err := m.backend.CheckTmux()
	// No running server (or an older core without the method) is not a
	// config mismatch and should not interrupt startup.
	return TmuxConfigCheckedMsg{Incomplete: err == nil && len(mismatches) > 0}
}

// recheckUpdateCmd is the explicit u press, on top of the core's own hourly
// check (Snapshot.UpdateAvailable): it always replies, so the user hears "up to date" or the error instead of silence.
func recheckUpdateCmd(current string) tea.Cmd {
	return func() tea.Msg {
		latest, err := updatecheck.Latest(context.Background())
		if err != nil {
			return UpdateCheckedMsg{Err: err}
		}
		if !updatecheck.Newer(current, latest) {
			return UpdateCheckedMsg{}
		}
		return UpdateCheckedMsg{Version: strings.TrimPrefix(latest, "v")}
	}
}

// runUpdateCmd runs the same commands the footer/help already tell users to
// run by hand. Homebrew-only: other installs set UpdateSteps, and u shows
// those instead of getting here.
func runUpdateCmd() tea.Cmd {
	return func() tea.Msg { return UpdateAppliedMsg{Err: applyUpdate()} }
}

// brew runs one Homebrew command; a var so tests can stand in for it.
var brew = func(args ...string) ([]byte, error) {
	return exec.Command("brew", args...).CombinedOutput()
}

// applyUpdate upgrades moomux and then restarts its `brew services` core,
// if one is running: relaunching only the TUI left the old binary saving
// settings and creating sessions, and the new TUI's calls to methods it
// didn't know yet failed. The restart doesn't touch agent sessions — tmux
// daemonizes into its own process group, which launchd leaves alone when
// it stops the job; on Linux the core starts tmux in its own systemd scope
// (tmux.ServerScope), since systemd would otherwise stop the whole unit. A service that isn't started stays that way; starting
// a daemon the user never asked for isn't an update's call.
func applyUpdate() error {
	for _, args := range [][]string{{"update"}, {"upgrade", "moomux"}} {
		if out, err := brew(args...); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	// No `brew services` (Linux without it, say) reads as no service.
	if out, err := brew("services", "list"); err != nil || !serviceStarted(out) {
		return nil
	}
	if out, err := brew("services", "restart", "moomux"); err != nil {
		return fmt.Errorf("updated, but restarting the background core failed — run `brew services restart moomux`: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// serviceStarted reports whether `brew services list` output shows the
// moomux service started (columns: Name Status User File).
func serviceStarted(list []byte) bool {
	for line := range strings.Lines(string(list)) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "moomux" {
			return f[1] == "started"
		}
	}
	return false
}

// listenStatus waits for the next snapshot, then folds in every other
// snapshot already queued behind it before handing one message to Update.
//
// The core emits independently of the TUI and each snapshot costs a full
// handler pass plus a re-render, so a burst — a flurry of filesystem events
// under an active agent, or several background status fetches landing at
// once — would otherwise be processed one whole pass at a time for state
// that the last snapshot in the burst already supersedes.
func listenStatus(ch <-chan sessionview.Snapshot) tea.Cmd {
	return func() tea.Msg {
		snap, ok := <-ch
		if !ok {
			return StatusChannelClosedMsg{}
		}
		for {
			select {
			case next, ok := <-ch:
				if !ok {
					// Deliver what we have; the next listenStatus reads the
					// closed channel and reports it.
					return StatusTickMsg{Snap: snap}
				}
				snap = mergeSnapshots(snap, next)
			default:
				return StatusTickMsg{Snap: snap}
			}
		}
	}
}

// mergeSnapshots coalesces a burst down to the newest snapshot. A Snapshot
// is absolute state rather than a delta, so the newer one simply supersedes
// the older. The one field worth carrying forward is an error the newer
// snapshot didn't repeat, which would otherwise never reach the user at
// all; PollTime is kept monotonic alongside it so the pair stays coherent,
// though nothing here reads it today.
func mergeSnapshots(older, newer sessionview.Snapshot) sessionview.Snapshot {
	if newer.Err == "" {
		newer.Err = older.Err
	}
	if newer.PollTime.Before(older.PollTime) {
		newer.PollTime = older.PollTime
	}
	return newer
}

func tickFlash() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return InfoMsg{When: t} })
}

const (
	infoFlashDuration  = 3 * time.Second
	errorFlashDuration = 8 * time.Second
)

func (m *Model) setFlash(kind, text string) {
	m.flash = text
	m.flashKind = kind
	m.flashTime = time.Now()
}

func (m *Model) setError(err error) {
	m.setFlash("error", err.Error())
}
