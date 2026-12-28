package tui

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

// testAgentOptions is the agent/model/thinking-level table every test Model
// is constructed with — a fixture standing in for what App.AgentOptions
// would serve in production, kept in lockstep with it by
// TestAgentOptionsMatchesTUIFixture in agent_options_test.go.
var testAgentOptions = []config.AgentOption{
	{Name: "claude", Models: []string{"default", "sonnet", "opus", "fable"}, Thinking: []string{"default", "low", "medium", "high", "xhigh", "max"},
		ModelNames: map[string]string{"sonnet": "Sonnet", "opus": "Opus", "fable": "Fable"},
		ModelThinking: map[string][]string{
			"sonnet": {"default", "low", "medium", "high"},
			"opus":   {"default", "low", "medium", "high", "xhigh", "max"},
			"fable":  {"default", "low", "medium", "high", "xhigh", "max"},
		}},
	{Name: "codex", Models: []string{"default", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"}, Thinking: []string{"default", "minimal", "low", "medium", "high", "xhigh"},
		ModelNames: map[string]string{"gpt-5.6-sol": "Sol", "gpt-5.6-terra": "Terra", "gpt-5.6-luna": "Luna"},
		ModelThinking: map[string][]string{
			"gpt-5.6-sol":   {"default", "minimal", "low", "medium", "high", "xhigh"},
			"gpt-5.6-terra": {"default", "low", "medium", "high"},
			"gpt-5.6-luna":  {"default"},
		}},
	{Name: "opencode", Models: []string{"default"}, Thinking: []string{"default"}},
	{Name: "antigravity", Models: []string{"default", "gemini-4-neon", "gemini-4-carbon", "gemini-pro-orchestrator-neon"}, Thinking: []string{"default", "low", "medium", "high", "xhigh"},
		ModelNames: map[string]string{
			"gemini-4-neon":                "Gemini Neon",
			"gemini-4-carbon":              "Gemini Carbon",
			"gemini-pro-orchestrator-neon": "Orchestrator (Neon)",
		},
		ModelThinking: map[string][]string{
			"gemini-4-neon":                {"default", "low", "medium", "high", "xhigh"},
			"gemini-4-carbon":              {"default", "low", "medium", "high"},
			"gemini-pro-orchestrator-neon": {"default"},
		}},
}

type fakeBackend struct {
	sessions       []session.Session
	tmuxMismatches []string
	tmuxCheckErr   error

	// Call counters for the CPU-cost tests in cpu_test.go. Atomic because
	// TmuxStates is reached from a tea.Cmd goroutine.
	sessionsCalls  atomic.Int64
	tmuxAliveCalls atomic.Int64

	reorderSessionsCalls []reorderSessionsCall

	setModelExcludedCalls []setModelExcludedCall
	openCodeModelCatalog  config.OpenCodeModelCatalog
	reorderSessionsErr    error

	moveProjectCalls []moveProjectCall
	moveProjectErr   error

	createFolderCalls []createFolderCall
	createFolderErr   error

	setSessionFolderCalls []setSessionFolderCall
	setSessionFolderErr   error

	renameFolderCalls []renameFolderCall
	renameFolderErr   error

	setFolderCollapsedCalls []setFolderCollapsedCall
	setFolderCollapsedErr   error

	deleteFolderCalls []deleteFolderCall
	deleteFolderErr   error

	reorderFoldersCalls [][]string

	createCalls []session.CreateRequest
	createErr   error
	createHint  string

	deleteCalls []string
	deleteErr   error

	openCalls []string
	openErr   error
	openHint  string

	freshCalls [][2]string
	freshErr   error
	freshHint  string

	killCalls []string

	tagCalls []tagCall
	tagErr   error

	sessionAgentCalls []sessionAgentCall
	sessionAgentErr   error

	renameCalls []renameCall
	renameErr   error

	archiveCalls []archiveCall
	archiveErr   error

	addProjectCalls   []projectCall
	addProjectErr     error
	addProjectWarning string
	initProjectCalls  []projectCall
	initProjectErr    error
	plainCalls        []projectCall
	plainErr          error

	updateProjectCalls []projectCall
	updateProjectErr   error

	removeProjectCalls []string
	removeProjectErr   error

	setThemeCalls []setThemeCall
	setThemeErr   error

	setAutoSubmitDefaultCalls []bool
	setAutoSubmitDefaultErr   error

	setSortRecentFirstCalls []bool
	setSortRecentFirstErr   error

	setAutoTmuxCalls []bool
	setAutoTmuxErr   error

	setCompactDetailCalls []bool
	setCompactDetailErr   error

	// statusMu guards worktreeStatusCalls/prStatusCalls: the core fans its
	// per-id status calls out concurrently, so appends to these from
	// WorktreeStatus/PRStatus need a lock.
	statusMu sync.Mutex

	// worktreeStatus, keyed by session id, backs WorktreeStatus. A missing
	// entry means "unknown" (ok=false) rather than "clean".
	worktreeStatus      map[string]gitStatusInfo
	worktreeStatusCalls []string
	// worktreeStatusDelay, when set, makes WorktreeStatus sleep before
	// answering — for timing a concurrent fan-out against a sequential one.
	worktreeStatusDelay time.Duration

	// changeSummary, keyed by session id, backs ChangeSummary. A missing
	// entry means "unknown" (ok=false).
	changeSummary      map[string]changeSummary
	changeSummaryCalls []string

	// prStatus, keyed by session id, backs PRStatus. A missing entry means
	// "unknown" (ok=false), mirroring worktreeStatus.
	prStatus      map[string]prstatus.Info
	prStatusCalls []string
	// prStatusDelay mirrors worktreeStatusDelay, for PRStatus.
	prStatusDelay time.Duration

	// tmuxAlive backs TmuxStates; nil (the zero value) reads as "nothing
	// alive", same as the map[string]bool{} every other test relies on.
	tmuxAlive map[string]bool

	// cfg backs ConfigSnapshot, and is actually mutated by the project/theme
	// mutators below (mirroring what the real App does) — tests that
	// exercise one of those flows and then check cfg-derived state
	// (m.projects, m.cfg.Theme, ...) after the resulting Msg lands in
	// Update() must seed this from whatever *config.Config they passed to
	// New(), e.g. `be.cfg = *cfg`.
	cfg config.Config
}

func (f *fakeBackend) CheckTmux() ([]string, error) {
	return f.tmuxMismatches, f.tmuxCheckErr
}

type setThemeCall struct{ theme, appearance string }

type tagCall struct{ id, ticket, pr string }
type sessionAgentCall struct {
	id, agent string
	dangerous bool
}
type renameCall struct{ id, newName string }
type archiveCall struct {
	id       string
	archived bool
}
type projectCall struct {
	name string
	p    config.Project
}

type reorderSessionsCall struct {
	ids []string
}

type moveProjectCall struct {
	name  string
	delta int
}

type createFolderCall struct {
	name string
}

type setSessionFolderCall struct {
	id, folder string
}

type renameFolderCall struct {
	oldName, newName string
}

type setFolderCollapsedCall struct {
	name      string
	collapsed bool
}

type deleteFolderCall struct {
	name string
}

func (f *fakeBackend) OpenCodeModelCatalog() config.OpenCodeModelCatalog {
	return f.openCodeModelCatalog
}

func (f *fakeBackend) OpenCodeOptions(project string) (config.OpenCodeOptions, error) {
	return config.OpenCodeOptions{Models: []string{project + "/test"}, DefaultModel: project + "/test", Variants: map[string][]string{project + "/test": {"low", "high"}}, Agents: []config.OpenCodeAgent{{ID: "build", Name: "Build"}, {ID: "review", Name: "Review", Model: project + "/test"}}}, nil
}
func (f *fakeBackend) SuggestedProject() (string, string) { return "", "" }

func (f *fakeBackend) CreateSession(req session.CreateRequest) (session.Session, string, error) {
	f.createCalls = append(f.createCalls, req)
	if f.createErr != nil {
		return session.Session{}, "", f.createErr
	}
	label := req.Name
	if label == "" {
		label = req.Branch
	}
	s := session.Session{
		ID: session.MakeID(req.Project, label), Project: req.Project, Name: label,
		Agent: req.Agent, Dangerous: req.Dangerous != nil && *req.Dangerous,
		Ticket: req.Ticket, PR: req.PR, Prompt: req.Prompt,
	}
	f.sessions = append(f.sessions, s)
	return s, f.createHint, nil
}
func (f *fakeBackend) OpenSession(id string) (string, error) {
	f.openCalls = append(f.openCalls, id)
	return f.openHint, f.openErr
}
func (f *fakeBackend) EnsureTmux(id string) (string, error) { return "", nil }
func (f *fakeBackend) StartFresh(id, agent string) (string, error) {
	f.freshCalls = append(f.freshCalls, [2]string{id, agent})
	return f.freshHint, f.freshErr
}
func (f *fakeBackend) DeleteSession(id string) (string, error) {
	f.deleteCalls = append(f.deleteCalls, id)
	if f.deleteErr == nil {
		for i, s := range f.sessions {
			if s.ID == id {
				f.sessions = append(f.sessions[:i:i], f.sessions[i+1:]...)
				break
			}
		}
	}
	return "", f.deleteErr
}
func (f *fakeBackend) WorktreeStatus(id string) (dirty, unpushed, ok bool) {
	if f.worktreeStatusDelay > 0 {
		time.Sleep(f.worktreeStatusDelay)
	}
	f.statusMu.Lock()
	f.worktreeStatusCalls = append(f.worktreeStatusCalls, id)
	f.statusMu.Unlock()
	st, present := f.worktreeStatus[id]
	if !present {
		return false, false, false
	}
	return st.dirty, st.unpushed, st.ok
}
func (f *fakeBackend) Diff(string) (gitwt.Patch, bool, error) { return gitwt.Patch{}, false, nil }
func (f *fakeBackend) ReadBaseFile(string, string, string) ([]byte, string, bool, error) {
	return nil, "", false, nil
}
func (f *fakeBackend) ChangeSummary(id string) (filesChanged, unpushedCommits int, ok bool) {
	// The batch dialog calls this from several goroutines at once.
	f.statusMu.Lock()
	defer f.statusMu.Unlock()
	f.changeSummaryCalls = append(f.changeSummaryCalls, id)
	st, present := f.changeSummary[id]
	if !present {
		return 0, 0, false
	}
	return st.filesChanged, st.unpushedCommits, st.ok
}
func (f *fakeBackend) PRStatus(id string) (prstatus.Info, bool) {
	if f.prStatusDelay > 0 {
		time.Sleep(f.prStatusDelay)
	}
	f.statusMu.Lock()
	f.prStatusCalls = append(f.prStatusCalls, id)
	f.statusMu.Unlock()
	st, present := f.prStatus[id]
	return st, present
}
func (f *fakeBackend) Capture([]string) map[string]string { return nil }
func (f *fakeBackend) Review(string) (string, error)      { return "", nil }
func (f *fakeBackend) SelectWindow(string, int) error     { return nil }

func (f *fakeBackend) KillTmux(id string) error {
	f.killCalls = append(f.killCalls, id)
	return nil
}

// SetSessionStatusTitle is no longer part of tui.Backend — the core keeps
// tmux window titles in step now — but it is part of sessionview.Core, and
// seedViews drives the real derivation through this fake.
func (f *fakeBackend) SetSessionStatusTitle(id string, st watcher.State) error { return nil }

// seedViews drives one snapshot into m exactly as the core would, by
// running the real derivation (sessionview.Once) against this fake backend.
// states is keyed by worktree path, like the raw watcher output it stands
// in for; tmux liveness, git/PR status and the rest come from the fake.
// putView seeds one session's derived state directly, for tests that care
// how a state renders rather than how it was derived. Sessions with no view
// read as parked, matching the real model before its first snapshot.
func putView(m *Model, id string, v sessionview.View) {
	v.ID = id
	if v.Label == "" {
		v.Label = sessionview.Label(v.State)
	}
	if v.Quip == "" {
		v.Quip = sessionview.Quip(id, v.State)
	}
	m.views[id] = v
	m.refreshSessions()
}

func seedViews(m *Model, be sessionview.Core, states map[string]watcher.State) {
	m.Update(StatusTickMsg{Snap: sessionview.Once(be, "", states)})
}
func (f *fakeBackend) SetSessionTags(id, ticket, pr string) (session.Session, error) {
	f.tagCalls = append(f.tagCalls, tagCall{id, ticket, pr})
	if f.tagErr != nil {
		return session.Session{}, f.tagErr
	}
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Ticket, f.sessions[i].PR = ticket, pr
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Ticket: ticket, PR: pr}, nil
}
func (f *fakeBackend) SetSessionPrompt(id, prompt string) (session.Session, error) {
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Prompt = prompt
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Prompt: prompt}, nil
}
func (f *fakeBackend) SetSessionAgent(id, agent string, dangerous bool) (session.Session, error) {
	f.sessionAgentCalls = append(f.sessionAgentCalls, sessionAgentCall{id, agent, dangerous})
	if f.sessionAgentErr != nil {
		return session.Session{}, f.sessionAgentErr
	}
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Agent = agent
			f.sessions[i].Dangerous = dangerous
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Agent: agent, Dangerous: dangerous}, nil
}
func (f *fakeBackend) RenameSession(id, newName string) (session.Session, error) {
	f.renameCalls = append(f.renameCalls, renameCall{id, newName})
	if f.renameErr != nil {
		return session.Session{}, f.renameErr
	}
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Name = newName
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Name: newName}, nil
}
func (f *fakeBackend) SetSessionArchived(id string, archived bool) (session.Session, error) {
	f.archiveCalls = append(f.archiveCalls, archiveCall{id, archived})
	if f.archiveErr != nil {
		return session.Session{}, f.archiveErr
	}
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Archived = archived
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Archived: archived}, nil
}
func (f *fakeBackend) SetSessionPinned(id string, pinned bool) (session.Session, error) {
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Pinned = pinned
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Pinned: pinned}, nil
}
func (f *fakeBackend) SetSessionProtected(id string, protected bool) (session.Session, error) {
	for i, s := range f.sessions {
		if s.ID == id {
			f.sessions[i].Protected = protected
			return f.sessions[i], nil
		}
	}
	return session.Session{ID: id, Protected: protected}, nil
}
func (f *fakeBackend) ReorderSessions(ids []string) error {
	f.reorderSessionsCalls = append(f.reorderSessionsCalls, reorderSessionsCall{ids: ids})
	return f.reorderSessionsErr
}
func (f *fakeBackend) MoveProject(name string, delta int) error {
	f.moveProjectCalls = append(f.moveProjectCalls, moveProjectCall{name: name, delta: delta})
	if f.moveProjectErr != nil {
		return f.moveProjectErr
	}
	order := f.cfg.OrderedProjectNames()
	idx := indexOfProject(order, name)
	if idx < 0 {
		return nil
	}
	j := idx + delta
	if j < 0 || j >= len(order) {
		return nil
	}
	order[idx], order[j] = order[j], order[idx]
	f.cfg.Order = order
	return nil
}
func (f *fakeBackend) TmuxStates() map[string]watcher.State {
	f.tmuxAliveCalls.Add(1)
	states := make(map[string]watcher.State)
	for id, alive := range f.tmuxAlive {
		if alive {
			states[id] = watcher.Unknown
		}
	}
	return states
}

func (f *fakeBackend) Sessions() []session.Session {
	f.sessionsCalls.Add(1)
	return f.sessions
}

// The folder fakes mutate f.cfg the way AddProject does, so ConfigSnapshot
// answers with the mutation applied — the real backend's folder state lives
// in config, and a fake that only records the call can't catch a Model that
// forgets to apply the returned snapshot.
func (f *fakeBackend) CreateFolder(name string) error {
	f.createFolderCalls = append(f.createFolderCalls, createFolderCall{name: name})
	if f.createFolderErr != nil {
		return f.createFolderErr
	}
	f.setFolderMeta(name, config.FolderMeta{})
	return nil
}

// setFolderMeta writes one folder's metadata into f.cfg's global folder
// table, allocating it on first use.
func (f *fakeBackend) setFolderMeta(name string, meta config.FolderMeta) {
	if f.cfg.Folders == nil {
		f.cfg.Folders = map[string]config.FolderMeta{}
	}
	f.cfg.Folders[name] = meta
}

// ReorderFolders records the order it is handed; nothing in the TUI calls
// it (the TUI stays project-first), it exists to satisfy Backend.
func (f *fakeBackend) ReorderFolders(names []string) error {
	f.reorderFoldersCalls = append(f.reorderFoldersCalls, names)
	return nil
}
func (f *fakeBackend) SetSessionFolder(id, folder string) (session.Session, error) {
	f.setSessionFolderCalls = append(f.setSessionFolderCalls, setSessionFolderCall{id: id, folder: folder})
	if f.setSessionFolderErr == nil && folder != "" {
		if _, exists := f.cfg.Folders[folder]; !exists {
			f.setFolderMeta(folder, config.FolderMeta{})
		}
	}
	for i := range f.sessions {
		if f.sessions[i].ID == id {
			f.sessions[i].Folder = folder
			return f.sessions[i], f.setSessionFolderErr
		}
	}
	return session.Session{ID: id, Folder: folder}, f.setSessionFolderErr
}
func (f *fakeBackend) RenameFolder(oldName, newName string) error {
	f.renameFolderCalls = append(f.renameFolderCalls, renameFolderCall{oldName: oldName, newName: newName})
	if f.renameFolderErr != nil {
		return f.renameFolderErr
	}
	if meta, ok := f.cfg.Folders[oldName]; ok {
		delete(f.cfg.Folders, oldName)
		f.setFolderMeta(newName, meta)
	}
	// Members are retagged in every project, the way App.RenameFolder does
	// it now that the namespace is global.
	for i := range f.sessions {
		if f.sessions[i].Folder == oldName {
			f.sessions[i].Folder = newName
		}
	}
	return nil
}
func (f *fakeBackend) SetFolderCollapsed(name string, collapsed bool) error {
	f.setFolderCollapsedCalls = append(f.setFolderCollapsedCalls, setFolderCollapsedCall{name: name, collapsed: collapsed})
	if f.setFolderCollapsedErr != nil {
		return f.setFolderCollapsedErr
	}
	meta := f.cfg.Folders[name]
	meta.Collapsed = collapsed
	f.setFolderMeta(name, meta)
	return nil
}

func (f *fakeBackend) SetProjectCollapsed(project string, collapsed bool) error {
	if f.cfg.Projects != nil {
		p := f.cfg.Projects[project]
		p.Collapsed = collapsed
		f.cfg.Projects[project] = p
	}
	return nil
}

func (f *fakeBackend) DeleteFolder(name string) error {
	f.deleteFolderCalls = append(f.deleteFolderCalls, deleteFolderCall{name: name})
	if f.deleteFolderErr != nil {
		return f.deleteFolderErr
	}
	delete(f.cfg.Folders, name)
	// Un-parents members in every project, not just one — the blast radius
	// the delete dialog's count has to speak for.
	for i := range f.sessions {
		if f.sessions[i].Folder == name {
			f.sessions[i].Folder = ""
		}
	}
	return f.deleteFolderErr
}
func (f *fakeBackend) ConfigSnapshot() config.Config { return f.cfg.Clone() }
func (f *fakeBackend) AddProject(name string, p config.Project) (string, error) {
	f.addProjectCalls = append(f.addProjectCalls, projectCall{name, p})
	if f.addProjectErr != nil {
		return f.addProjectWarning, f.addProjectErr
	}
	if f.cfg.Projects == nil {
		f.cfg.Projects = map[string]config.Project{}
	}
	f.cfg.Projects[name] = p
	return "", nil
}
func (f *fakeBackend) InitProjectAndAdd(name string, p config.Project) error {
	f.initProjectCalls = append(f.initProjectCalls, projectCall{name, p})
	if f.initProjectErr != nil {
		return f.initProjectErr
	}
	if f.cfg.Projects == nil {
		f.cfg.Projects = map[string]config.Project{}
	}
	f.cfg.Projects[name] = p
	return nil
}
func (f *fakeBackend) AddPlainProject(name string, p config.Project) error {
	f.plainCalls = append(f.plainCalls, projectCall{name, p})
	if f.plainErr != nil {
		return f.plainErr
	}
	if f.cfg.Projects == nil {
		f.cfg.Projects = map[string]config.Project{}
	}
	f.cfg.Projects[name] = p
	return nil
}
func (f *fakeBackend) UpdateProject(name string, p config.Project) error {
	f.updateProjectCalls = append(f.updateProjectCalls, projectCall{name, p})
	if f.updateProjectErr != nil {
		return f.updateProjectErr
	}
	if f.cfg.Projects == nil {
		f.cfg.Projects = map[string]config.Project{}
	}
	f.cfg.Projects[name] = p
	return nil
}
func (f *fakeBackend) RemoveProject(name string) error {
	f.removeProjectCalls = append(f.removeProjectCalls, name)
	if f.removeProjectErr != nil {
		return f.removeProjectErr
	}
	delete(f.cfg.Projects, name)
	return nil
}

func (f *fakeBackend) SetTheme(theme, appearance string) error {
	f.setThemeCalls = append(f.setThemeCalls, setThemeCall{theme, appearance})
	if f.setThemeErr != nil {
		return f.setThemeErr
	}
	f.cfg.Theme = theme
	f.cfg.Appearance = appearance
	return nil
}

func (f *fakeBackend) SetAutoSubmitDefault(autoSubmit bool) error {
	f.setAutoSubmitDefaultCalls = append(f.setAutoSubmitDefaultCalls, autoSubmit)
	if f.setAutoSubmitDefaultErr != nil {
		return f.setAutoSubmitDefaultErr
	}
	f.cfg.AutoSubmitDefault = autoSubmit
	return nil
}

func (f *fakeBackend) SetSortRecentFirst(recentFirst bool) error {
	f.setSortRecentFirstCalls = append(f.setSortRecentFirstCalls, recentFirst)
	return f.setSortRecentFirstErr
}

func (f *fakeBackend) SetAutoTmux(autoTmux bool) error {
	f.setAutoTmuxCalls = append(f.setAutoTmuxCalls, autoTmux)
	return f.setAutoTmuxErr
}

func (f *fakeBackend) SetTerminalPane(bool) error { return nil }

func (f *fakeBackend) SetModelExcluded(agent, id string, excluded bool) error {
	f.setModelExcludedCalls = append(f.setModelExcludedCalls, setModelExcludedCall{agent, id, excluded})
	return nil
}

func (f *fakeBackend) SetAgentExcluded(agent string, excluded bool) error {
	f.cfg.SetAgentExcluded(agent, excluded)
	return nil
}

type setModelExcludedCall struct {
	agent, id string
	excluded  bool
}

func (f *fakeBackend) SetCompactDetail(compact bool) error {
	f.setCompactDetailCalls = append(f.setCompactDetailCalls, compact)
	return f.setCompactDetailErr
}

// TestLinkHitsResolveClicks renders a full frame and asserts that clicking
// on the printed ticket/PR icon glyphs resolves to the session's URLs, and
// that clicking one column outside the icon range does not.
func TestLinkHitsResolveClicks(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:one", Project: "demo", Name: "one", Ticket: "https://ticket.example/1", PR: "https://pr.example/1"},
	}}
	statusCh := make(chan sessionview.Snapshot)
	m := New(cfg, be, testAgentOptions, statusCh, func() {})
	m.width, m.height = 80, 24

	frame := m.View()
	lines := strings.Split(frame, "\n")

	findCol := func(icon string) (line, col int) {
		for li, l := range lines {
			if idx := strings.Index(l, icon); idx >= 0 {
				return li, lipgloss.Width(l[:idx])
			}
		}
		t.Fatalf("icon %q not found in rendered frame:\n%s", icon, frame)
		return -1, -1
	}

	ticketLine, ticketCol := findCol(iconTicket)
	prLine, prCol := findCol(iconPR)

	if got, _ := m.linkAt(ticketCol, ticketLine); got != be.sessions[0].Ticket {
		t.Errorf("click on ticket icon at (%d,%d) = %q, want %q", ticketCol, ticketLine, got, be.sessions[0].Ticket)
	}
	if got, _ := m.linkAt(prCol, prLine); got != be.sessions[0].PR {
		t.Errorf("click on pr icon at (%d,%d) = %q, want %q", prCol, prLine, got, be.sessions[0].PR)
	}
	if got, _ := m.linkAt(ticketCol-1, ticketLine); got != "" {
		t.Errorf("click one column left of ticket icon resolved to %q, want empty", got)
	}
}

func TestTruncatedDetailURLsRemainClickable(t *testing.T) {
	ticketURL := "https://tickets.example.com/org/project/issues/12345"
	prURL := "https://github.com/org/project/pull/67890"
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{sessions: []session.Session{
		{
			ID:      "demo:one",
			Project: "demo",
			Name:    "one",
			Ticket:  ticketURL,
			PR:      prURL,
		},
	}}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24

	frame := m.View()
	lines := strings.Split(frame, "\n")

	assertLink := func(visibleTail, wantURL string) {
		t.Helper()
		for line, rendered := range lines {
			if idx := strings.Index(rendered, visibleTail); idx >= 0 {
				col := lipgloss.Width(rendered[:idx])
				if got, _ := m.linkAt(col, line); got != wantURL {
					t.Fatalf("click on detail URL tail %q at (%d,%d) = %q, want %q\n%s", visibleTail, col, line, got, wantURL, frame)
				}
				return
			}
		}
		t.Fatalf("detail URL tail %q not found:\n%s", visibleTail, frame)
	}

	assertLink("issues/12345", ticketURL)
	assertLink("pull/67890", prURL)
}

func TestClippedDetailURLsDoNotLeaveClickTargets(t *testing.T) {
	m := newTestModel(&fakeBackend{sessions: []session.Session{
		{
			ID:      "demo:one",
			Project: "demo",
			Name:    "one",
			Ticket:  "https://tickets.example/123",
			PR:      "https://github.com/example/repo/pull/456",
		},
	}})

	// No "DETAIL" title text, but its 2-row gap is still reserved (to stay
	// aligned with the list pane's "SESSIONS" title next to it): blank,
	// blank, project, status, name, agent, ticket, pr — height 6 cuts off
	// before either link row, height 8 fits both.
	_, clippedHits := m.renderDetail(36, 6)
	if len(clippedHits) != 0 {
		t.Fatalf("clipped detail returned link hits: %+v", clippedHits)
	}

	_, visibleHits := m.renderDetail(36, 8)
	if len(visibleHits) != 2 {
		t.Fatalf("visible detail returned %d link hits, want 2: %+v", len(visibleHits), visibleHits)
	}
}

// TestLinkClickOverSSHCopiesInsteadOfOpening asserts that clicking a
// ticket/PR icon while browser.Remote() is true copies the URL to the
// clipboard (via OSC 52) instead of shelling out to `open` — since `open`
// would launch a browser on the remote machine rather than the user's own,
// and moomux's mouse tracking means the terminal never gets a chance to
// handle the tap as a link itself. The copy happens synchronously inside
// Update() rather than via a returned tea.Cmd: a Cmd runs in its own
// goroutine concurrently with bubbletea's render loop, and both writing to
// os.Stdout at once can interleave and corrupt the OSC 52 escape sequence
// before the terminal ever sees a well-formed one.
func TestLinkClickOverSSHCopiesInsteadOfOpening(t *testing.T) {
	t.Setenv("SSH_TTY", "/dev/ttys001")

	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:one", Project: "demo", Name: "one", Ticket: "https://ticket.example/1"},
	}}
	statusCh := make(chan sessionview.Snapshot)
	m := New(cfg, be, testAgentOptions, statusCh, func() {})
	m.width, m.height = 80, 24
	m.View() // populate m.linkHits

	var hit resolvedLinkHit
	for _, h := range m.linkHits {
		if h.url == be.sessions[0].Ticket {
			hit = h
		}
	}
	updated, cmd := m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: hit.x0, Y: hit.y})
	m2 := updated.(*Model)

	if cmd != nil {
		t.Errorf("expected no async command for the copy path, got one")
	}
	if m2.flashKind != "info" || m2.flash != "copied "+be.sessions[0].Ticket {
		t.Errorf("flash = (%q, %q), want (\"info\", %q)", m2.flashKind, m2.flash, "copied "+be.sessions[0].Ticket)
	}
}

// TestSessionRowClickSelectsWithoutOpening asserts that a left click
// anywhere on a session's row (not just its ticket/PR icons) moves the
// cursor to that session but does NOT open/attach it — a stray click used to
// launch a tmux attach unexpectedly, which is disruptive enough that
// tap-to-open was removed in favor of tap-to-select only.
func TestSessionRowClickSelectsWithoutOpening(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{
		sessions: []session.Session{
			{ID: "demo:one", Project: "demo", Name: "one"},
			{ID: "demo:two", Project: "demo", Name: "two"},
		},
		openHint: "run: tmux attach -t moomux-two",
	}
	statusCh := make(chan sessionview.Snapshot)
	m := New(cfg, be, testAgentOptions, statusCh, func() {})
	m.width, m.height = 80, 24
	m.mode = ModeList // exercising the plain-list click path, not multi-view's
	m.View()          // populate m.rowHits

	var hit resolvedRowHit
	for _, h := range m.rowHits {
		if h.sessionID == "demo:two" {
			hit = h
		}
	}
	if hit.sessionID == "" {
		t.Fatalf("no row hit found for demo:two, hits: %+v", m.rowHits)
	}

	run(m, tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: hit.x0, Y: hit.y})

	if m.cursor != 1 {
		t.Errorf("cursor = %d, want 1 (demo:two)", m.cursor)
	}
	if len(be.openCalls) != 0 {
		t.Errorf("openCalls = %v, want none (row click no longer opens)", be.openCalls)
	}
}

// TestSessionRowClickOutsideListDoesNotSelect asserts that a click landing
// outside every row's coordinates (e.g. on the border or an empty area) is a
// no-op rather than resolving to whichever row happens to be nearest.
func TestSessionRowClickOutsideListDoesNotSelect(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:one", Project: "demo", Name: "one"},
	}}
	statusCh := make(chan sessionview.Snapshot)
	m := New(cfg, be, testAgentOptions, statusCh, func() {})
	m.width, m.height = 80, 24
	m.View()

	if id, ok := m.sessionRowAt(-1, -1); ok {
		t.Errorf("sessionRowAt(-1,-1) = (%q, true), want ok=false", id)
	}

	run(m, tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: -1, Y: -1})
	if len(be.openCalls) != 0 {
		t.Errorf("openCalls = %v, want none", be.openCalls)
	}
}

// TestMouseWheelIsNoop asserts that mouse wheel events are ignored entirely.
// Moshi (the mobile SSH client) forwards a two-finger swipe as a wheel
// event indistinguishable from a desktop mouse wheel, and swipe-to-scroll
// on the session list read as broken/surprising on mobile — so wheel
// events don't move the cursor or anything else, on any client.
func TestMouseWheelIsNoop(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:one", Project: "demo", Name: "one"},
		{ID: "demo:two", Project: "demo", Name: "two"},
	}}
	m := newTestModel(be)

	run(m, tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	if m.cursor != 0 {
		t.Fatalf("after wheel down: cursor = %d, want 0 (unchanged)", m.cursor)
	}

	run(m, tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	if m.cursor != 0 {
		t.Fatalf("after wheel up: cursor = %d, want 0 (unchanged)", m.cursor)
	}
}

// TestRemoteLinksToggleOverridesAutoDetection covers the R toggle: for
// transports browser.Remote() has no signal for (e.g. mosh without Moshi's
// MOSHI_CLIENT env var), a user needs to be able to force copy mode from
// inside the running session.
func TestRemoteLinksToggleOverridesAutoDetection(t *testing.T) {
	// Sandbox against the developer's own remote-session signals (e.g. this
	// suite may itself run inside Moshi/SSH) so the "no signal" assertion
	// below isn't at the mercy of ambient env vars.
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{}
	statusCh := make(chan sessionview.Snapshot)
	m := New(cfg, be, testAgentOptions, statusCh, func() {})

	// No SSH env set and not forced: isRemote() says false.
	if m.isRemote() {
		t.Errorf("with no SSH env and forceCopyLinks off: isRemote() = true, want false")
	}

	// Toggle on: forces isRemote() to true even with no SSH env.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("R")})
	m = updated.(*Model)
	if !m.forceCopyLinks || !m.isRemote() {
		t.Errorf("after one R press: forceCopyLinks = %v, isRemote() = %v, want true/true", m.forceCopyLinks, m.isRemote())
	}

	// Toggle off again: falls back to auto-detection.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("R")})
	m = updated.(*Model)
	if m.forceCopyLinks || m.isRemote() {
		t.Errorf("after two R presses: forceCopyLinks = %v, isRemote() = %v, want false/false", m.forceCopyLinks, m.isRemote())
	}
}

// TestTmuxRowClickAlwaysCopies asserts a click on the detail panel's tmux
// row copies the "tmux attach" command to the clipboard even when not
// remote — unlike ticket/PR rows it isn't a URL, so browser.Open would
// reject it outright, and opening a browser wouldn't make sense either way.
func TestTmuxRowClickAlwaysCopies(t *testing.T) {
	// See TestRemoteLinksToggleOverridesAutoDetection for why these are
	// cleared: this test needs a genuinely local (non-remote) environment.
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/tmp/demo"}}}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:one", Project: "demo", Name: "one", TmuxSession: "moomux-one"},
	}}
	statusCh := make(chan sessionview.Snapshot)
	m := New(cfg, be, testAgentOptions, statusCh, func() {})
	m.width, m.height = 80, 24
	m.View() // populate m.linkHits

	if m.isRemote() {
		t.Fatalf("expected local (non-remote) environment for this test")
	}

	wantURL := "tmux attach -t moomux-one"
	var hit resolvedLinkHit
	for _, h := range m.linkHits {
		if h.url == wantURL {
			hit = h
		}
	}
	if hit.url == "" {
		t.Fatalf("no link hit found for tmux command %q, hits: %+v", wantURL, m.linkHits)
	}

	updated, cmd := m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: hit.x0, Y: hit.y})
	m2 := updated.(*Model)

	if cmd != nil {
		t.Errorf("expected no async command for the copy path, got one")
	}
	if m2.flashKind != "info" || m2.flash != "copied "+wantURL {
		t.Errorf("flash = (%q, %q), want (\"info\", %q)", m2.flashKind, m2.flash, "copied "+wantURL)
	}
}
