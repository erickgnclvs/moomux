package tui

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/browser"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/watcher"
	"github.com/erickgnclvs/moomux/internal/whatsnew"
)

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// One backend read per pass — see allSessions.
	m.invalidateSessions()
	switch msg := msg.(type) {
	case TmuxConfigCheckedMsg:
		m.tmuxConfigWarning = msg.Incomplete
		return m, nil
	case promptClipboardMsg:
		return m, m.applyPromptClipboard(msg)
	case modelFilterCatalogMsg:
		if msg.request == m.modelFilterRequest && m.mode == ModePickerFilter && !m.filterAgents {
			selected := m.selectedPickerFilterRow()
			m.modelFilterCatalog = msg.catalog
			m.restorePickerFilterRow(selected)
		}
		return m, nil
	case openCodeOptionsMsg:
		if msg.err != nil {
			delete(m.openCodeDiscoveries, msg.key)
		} else {
			m.openCodeDiscoveries[msg.key] = openCodeDiscovery{options: msg.options, loadedAt: time.Now()}
		}
		if m.mode == ModeNewForm && m.openCodeCatalog.loading && m.openCodeCatalog.key == msg.key {
			m.openCodeCatalog.loading = false
			m.openCodeCatalog.loaded = msg.err == nil
			m.openCodeCatalog.err = msg.err
			if msg.err == nil {
				m.openCodeCatalog.OpenCodeOptions = msg.options
			}
		}
		return m, nil
	case UpdateCheckedMsg:
		if msg.Err != nil || msg.Version == "" {
			m.updating = false
			m.busy = false
			if msg.Err != nil {
				return m.flashError(fmt.Errorf("update check failed: %w", msg.Err))
			}
			m.setFlash("info", "already up to date")
			return m, nil
		}
		m.UpdateVersion = msg.Version
		if m.UpdateSteps != "" {
			m.updating = false
			m.busy = false
			m.setFlash("info", m.updateStepsText())
			return m, nil
		}
		m.setFlash("info", "updating to v"+m.UpdateVersion+"…")
		return m, runUpdateCmd()

	case UpdateAppliedMsg:
		m.updating = false
		m.busy = false
		if msg.Err != nil {
			return m.flashError(msg.Err)
		}
		// main() checks Relaunch once p.Run() returns and execs the
		// freshly-installed binary; can't exec here directly since bubbletea
		// still owns the terminal (raw mode, alt screen) at this point.
		// A prompt being typed would be lost to the exec: keep it as a
		// draft, and hold the quit while a create is still in flight.
		if m.mode == ModeNewForm {
			m.saveNewSessionDraft()
		}
		m.relaunchPending = true
		return m, m.maybeRelaunch()

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resizeFormInputs()
		// Re-reveal the focused control after the usable viewport changes,
		// including when a mobile keyboard opens or closes.
		m.overlayFocus = -1
		return m, nil

	case StatusTickMsg:
		// A Snapshot is absolute state, so a real one replaces rather than
		// merges: the core already folded every watcher's paths together,
		// joined them with tmux liveness, ordered the session list, and
		// pruned sessions that no longer exist.
		//
		// The exception is the error-only snapshot ipc.Client.Run emits when
		// the connection drops (nil Views and Sessions) — that exists to
		// flash the error once, and taking it literally would grey out every
		// dot, drop every git badge and PR status, and reorder the list, as
		// if the core had told us all that. Keep rendering the last real
		// answer instead; the flash is what says it's stale.
		// Both the config and the agent table below can change the lists
		// an open form indexes into, so its choices are kept by value.
		sel := m.captureFormSelection()
		editAgent := m.agentNames()[m.sessionForm.agentIdx]
		filterRow := m.selectedPickerFilterRow()
		m.applyStreamedCfg(msg.Snap)
		mergedNote := ""
		if msg.Snap.Views != nil {
			mergedNote = newlyMergedFlash(m.views, msg.Snap.Views, msg.Snap.Sessions)
			m.views = msg.Snap.Views
			m.usage = msg.Snap.Usage
			m.codexUsage = msg.Snap.CodexUsage
			m.antigravityUsage = msg.Snap.AntigravityUsage
			m.usageSetup = msg.Snap.UsageSetup
			if u := msg.Snap.UpdateAvailable; u != nil {
				m.UpdateVersion = u.Latest
			}
		}
		if msg.Snap.Sessions != nil {
			m.snapSessions = msg.Snap.Sessions
			m.snapOrder = make(map[string]int, len(msg.Snap.Sessions))
			for i, s := range msg.Snap.Sessions {
				m.snapOrder[s.ID] = i
			}
		}
		if msg.Snap.Agents != nil {
			m.agentOptions = msg.Snap.Agents
		}
		m.restoreFormSelection(sel)
		m.sessionForm.agentIdx = m.agentNameIndex(editAgent)
		if m.mode == ModePickerFilter {
			m.restorePickerFilterRow(filterRow)
		}
		m.maybeShowWhatsNew(msg.Snap.WhatsNew)
		m.invalidateSessions()
		// Re-filter the visible list out of the new snapshot's list right
		// away. Deferring it would leave the list on the previous snapshot
		// until something unrelated happened to call refreshSessions(), at
		// which point a session another front end moved or pinned appears
		// to jump position out of nowhere.
		m.refreshSessions()
		if mergedNote != "" {
			m.setFlash("info", mergedNote)
		}
		if msg.Snap.Err != "" {
			// Surface once rather than re-flashing on every subsequent tick
			// while the same failure persists.
			warning := "status scan warning: " + msg.Snap.Err
			if m.flash != warning {
				m.setFlash("error", warning)
			}
		}
		return m, listenStatus(m.statusCh)

	case BatchSummaryMsg:
		m.handleBatchSummary(msg)
		return m, nil

	case BatchDeletedMsg:
		m.handleBatchDeleted(msg)
		return m, nil

	case ChangeSummaryMsg:
		// The delete dialog's own check resolved. Routine git status rides
		// the view stream; this only ever answers the dialog. Guarded on the
		// mode — confirmChecking isn't cleared when the dialog is cancelled,
		// so keying off it alone would let a late result write confirmGit
		// for a dialog that's already closed.
		if m.mode == ModeConfirmDelete && m.batchIDs == nil && m.confirmID == msg.ID {
			sum := msg.Summary
			m.confirmSummary = sum
			m.confirmGit = gitStatusInfo{dirty: sum.filesChanged > 0, unpushed: sum.unpushedCommits > 0, ok: sum.ok}
			m.confirmChecking = false
		}
		return m, nil

	case StatusChannelClosedMsg:
		m.setFlash("error", "status watcher stopped")
		return m, nil

	case TmuxKilledMsg:
		// Parking changes the session's state, and the core's next snapshot
		// is what shows it, so ask for one now rather than at the next tick.
		m.setFlash("info", "parked")
		m.sessionsChanged()
		m.refreshSessions()
		return m, nil

	case InfoMsg:
		if m.busy || len(m.creating) > 0 {
			return m, tickFlash()
		}
		dur := infoFlashDuration
		if m.flashKind == "error" {
			dur = errorFlashDuration
		}
		// Upgrade steps are commands to copy: they stay until a key. So does
		// "pasting…" until the read ends, since Ctrl+V does nothing until then.
		sticky := m.showingUpdateSteps() || (m.promptPastePending && m.flash == "pasting…")
		if !sticky && !m.flashTime.IsZero() && time.Since(m.flashTime) > dur {
			m.flash = ""
			m.flashKind = ""
		}
		return m, tickFlash()

	case ErrorMsg:
		m.busy = false
		m.setError(msg.Err)
		return m, nil

	case CreateFailedMsg:
		m.applyCfg(msg.Cfg)
		m.doneCreating(msg.Form.prompt)
		m.failedCreates = append(m.failedCreates, msg)
		if m.relaunchPending && len(m.creating) == 0 {
			return m, m.maybeRelaunch()
		}
		if m.mode == ModeNewForm {
			// Mid-way through the next session's form: leave it be.
			return m.flashError(fmt.Errorf("a session create failed (n reopens it): %w", msg.Err))
		}
		m.flash, m.flashKind = "", ""
		return m, m.openNewSessionForm()

	case SessionCreatedMsg:
		m.applyCfg(msg.Cfg)
		m.doneCreating(msg.Prompt)
		m.clearNewSessionDraftOf(msg.Prompt)
		text := "created " + msg.Session.Name
		if msg.Hint != "" {
			text += " — " + msg.Hint
		}
		m.setFlash("info", text)
		// A brand-new session is never archived — land on the active view so
		// it's actually visible, regardless of which view was showing before.
		m.sessionsChanged()
		m.showArchived = false
		for i, name := range m.projects {
			if name == msg.Session.Project {
				m.activeProj = i
				break
			}
		}
		m.refreshSessions()
		// Multi-view only shows projects with something to display (see
		// multiViewEligibleProjects); pin the new session's project so it's
		// selected there too, the same as picking it from the project picker.
		m.multiPinned = msg.Session.Project
		if idx := indexOfProject(m.multiViewEligibleProjects(), msg.Session.Project); idx >= 0 {
			m.multiFocus = idx
			m.ensureMultiFocusVisible()
		}
		return m, m.maybeRelaunch()

	case SessionDeletedMsg:
		delete(m.deleting, msg.ID) // a failed delete: the row comes back
		if msg.Err != nil {
			m.sessionsChanged()
			m.refreshSessions()
			m.setError(msg.Err)
			return m, nil
		}
		text := "deleted"
		if msg.Hint != "" {
			text += " — " + msg.Hint
		}
		m.setFlash("info", text)
		m.sessionsChanged()
		if m.cursorOn(msg.ID) {
			m.refreshSessionsFocusing(msg.NextID)
		} else {
			m.refreshSessionsAndSync() // the user moved on; leave the cursor be
		}
		return m, nil

	case SessionArchivedMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		if msg.Archived {
			m.setFlash("info", "archived")
		} else {
			m.setFlash("info", "restored")
		}
		m.sessionsChanged()
		if m.cursorOn(msg.ID) {
			m.refreshSessionsFocusing(msg.NextID)
		} else {
			m.refreshSessionsAndSync()
		}
		return m, nil

	case SessionPinnedMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		if msg.Pinned {
			m.setFlash("info", "pinned")
		} else {
			m.setFlash("info", "unpinned")
		}
		m.sessionsChanged()
		if m.cursorOn(msg.ID) {
			m.refreshSessionsFocusing(msg.ID)
		} else {
			m.refreshSessionsAndSync()
		}
		return m, nil

	case SessionTaggedMsg:
		m.setFlash("info", "tagged "+msg.Session.Name)
		m.sessionsChanged()
		m.refreshSessionsAndSync()
		return m, nil

	case SessionAgentUpdatedMsg:
		m.busy = false
		if msg.Err != nil {
			if m.mode != ModeEditSession {
				// The user closed the form while the update was in flight;
				// don't snap it back open.
				m.setError(msg.Err)
				return m, nil
			}
			m.sessionForm.err = msg.Err.Error()
			return m, nil
		}
		m.sessionsChanged()
		m.refreshSessions()
		m.focusSession(msg.Session.ID)
		if m.mode == ModeEditSession { // not an overlay the user has since opened
			m.mode = m.sessionDialogReturn
		}
		m.setFlash("info", "updated session "+msg.Session.Name)
		return m, nil

	case SessionsReorderedMsg:
		m.reorderInFlight = false
		if msg.Err != nil {
			m.reorderDirty = false
			m.reorderPending = nil
			m.setError(msg.Err)
			// moveSelected applied the move optimistically (see
			// applyOrderLocally) so the persist doesn't visibly stall the
			// cursor; a failure has to undo that local guess. Dropping the
			// cached list is what does it — the guess was written into the
			// cache, so re-deriving from the cache would just reproduce it.
			// refreshSessions' own selectedID-preserving logic (it
			// re-anchors on whatever m.sessions[m.cursor] is right now,
			// still the session that was being moved) then re-syncs both
			// m.sessions and m.cursor back to the backend's actual —
			// unchanged, since the write failed — order.
			m.sessionsChanged()
			// snapOrder carries the local guess too (see
			// applyOrderLocally), so dropping the snapshot alone would
			// re-apply the move that just failed to persist. Clearing it
			// costs the core's pinned-first grouping until the next snapshot
			// lands a couple of seconds later — a fair price on an error
			// path that is already showing the user a failure.
			m.snapOrder = nil
			m.refreshSessions()
			return m, nil
		}
		if m.reorderDirty {
			// Another move happened locally while this persist was in
			// flight; fire the deferred one now, carrying the latest order
			// computed rather than a stale snapshot.
			m.reorderDirty = false
			ids := m.reorderPending
			m.reorderPending = nil
			return m, m.dispatchReorder(ids)
		}
		return m, nil

	case SessionFolderSetMsg:
		m.applyFolderChange(msg.Cfg)
		switch {
		case msg.Session.Folder == "":
			m.setFlash("info", "moved "+msg.Session.Name+" out of its folder")
		case m.cfg.Folders[msg.Session.Folder].Collapsed:
			// It just disappeared from the list; say where it went rather
			// than leaving that looking like a delete.
			m.setFlash("info", "filed "+msg.Session.Name+" under "+msg.Session.Folder+" (collapsed — z or click to open)")
		default:
			m.setFlash("info", "filed "+msg.Session.Name+" under "+msg.Session.Folder)
		}
		return m, nil

	case FolderRenamedMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		m.applyFolderChange(msg.Cfg)
		m.setFlash("info", "renamed folder to "+msg.NewName)
		return m, nil

	case FolderCollapsedSetMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		m.applyFolderChange(msg.Cfg)
		if msg.FocusID != "" {
			m.focusSession(msg.FocusID)
			m.refreshSessionsAndSync()
		}
		return m, nil

	case FolderDeletedMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		m.folderCursor = 0
		m.applyFolderChange(msg.Cfg)
		m.setFlash("info", "deleted folder "+msg.Name)
		return m, nil

	case FolderCreatedMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		m.applyFolderChange(msg.Cfg)
		m.setFlash("info", "created folder "+msg.Name)
		// Land the overlay cursor on the folder just created — only
		// possible after applyFolderChange, since the name isn't in m.cfg
		// (which currentFolders reads) until the snapshot lands.
		for i, n := range m.currentFolders() {
			if n == msg.Name {
				m.folderCursor = i
			}
		}
		return m, nil

	case SessionOpenedMsg:
		// Opening a session bumps its LastOpened, which can sort it to a new
		// position under the recently-opened sort — follow it there instead
		// of leaving the cursor on the old index.
		follow := m.cursorOn(msg.ID)
		m.sessionsChanged()
		m.refreshSessions()
		if follow {
			m.focusSession(msg.ID)
		}
		text := "opened " + msg.ID
		if msg.Fresh {
			text = "started fresh in " + msg.ID
		}
		if msg.Hint != "" {
			text += " — " + msg.Hint
		}
		m.setFlash("info", text)
		return m, nil

	case ProjectAddedMsg:
		m.applyCfg(msg.Cfg)
		switch msg.Kind {
		case "add":
			if msg.Err == nil {
				m.activateProject(msg.Name)
				m.setFlash("info", "added project "+msg.Name)
				return m, m.finishProjectAdded(msg.Name)
			}
			if errors.Is(msg.Err, gitwt.ErrNotGitRepo) {
				m.pending = pendingProject{name: msg.Name, p: msg.Project, warning: msg.Warning}
				m.mode = ModeProjectInitChoice
				m.resetOverlayViewport()
				return m, nil
			}
			m.projForm.err = msg.Err.Error()
			return m, nil
		case "init", "plain":
			// Both are answers to the init-choice dialog, so a failure sends
			// the user back to the form rather than the "add" case's retry
			// into that dialog.
			if msg.Err != nil {
				m.mode = ModeNewProject
				m.projForm.err = msg.Err.Error()
				return m, nil
			}
			m.activateProject(msg.Name)
			if msg.Kind == "init" {
				m.setFlash("info", "initialized git repo + added "+msg.Name)
			} else {
				m.setFlash("info", "added plain (non-git) project "+msg.Name)
			}
			return m, m.finishProjectAdded(msg.Name)
		}
		return m, nil

	case ProjectMovedMsg:
		if msg.Err != nil {
			m.setError(msg.Err)
			return m, nil
		}
		m.applyCfg(msg.Cfg)
		// Re-anchor by name rather than index on both cursors: the active
		// project (which may not be the one that just moved, when the
		// reorder came from the picker) and, while the picker is open, its
		// own highlight following the project it just reordered.
		var activeName string
		if m.activeProj < len(m.projects) {
			activeName = m.projects[m.activeProj]
		}
		m.refreshProjects()
		if i := indexOfProject(m.projects, activeName); i >= 0 {
			m.activeProj = i
		}
		if m.mode == ModeProjectPicker {
			if i := indexOfProject(m.projects, msg.Name); i >= 0 {
				m.pickerCursor = i
			}
		}
		if m.mode == ModeMultiView {
			if i := indexOfProject(m.multiViewEligibleProjects(), msg.Name); i >= 0 {
				m.multiFocus = i
			}
		}
		return m, nil

	case ProjectUpdatedMsg:
		m.busy = false
		if msg.Err != nil {
			if m.mode != ModeEditProject {
				m.setError(msg.Err)
				return m, nil
			}
			m.projForm.err = msg.Err.Error()
			return m, nil
		}
		m.applyCfg(msg.Cfg)
		m.activateProject(msg.Name)
		if m.mode == ModeEditProject {
			m.mode = m.projectDialogReturn
		}
		m.setFlash("info", "updated project "+msg.Name)
		return m, nil

	case ProjectRemovedMsg:
		if msg.Err != nil {
			m.mode = m.projectDialogReturn
			m.setFlash("error", msg.Err.Error())
			return m, nil
		}
		m.applyCfg(msg.Cfg)
		m.refreshProjects()
		m.cursor = 0
		m.sessionsChanged()
		m.refreshSessions()
		m.mode = m.projectDialogReturn
		m.setFlash("info", "removed project "+msg.Name)
		return m, nil

	case ThemeSetMsg:
		m.applyCfg(msg.Cfg)
		m.setFlash("info", "theme saved: "+msg.Theme+" / "+appearanceLabel(msg.Appearance))
		return m, nil

	case LinkOpenedMsg:
		m.setFlash("info", "opened "+msg.URL)
		return m, nil

	case tea.MouseMsg:
		// ModeMultiView's multi-panel layout records its own link/row hits
		// (see renderMultiView) in the same m.linkHits/m.rowHits consulted
		// below, so it's a clickable surface exactly like ModeList — this
		// only excludes modes with an overlay on top (forms, dialogs),
		// where a click should go to the overlay's viewport instead.
		if m.mode != ModeList && m.mode != ModeMultiView {
			var cmd tea.Cmd
			m.overlayViewport, cmd = m.overlayViewport.Update(msg)
			return m, cmd
		}
		return m.handleListMouse(msg)

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			// Quit from anywhere — the per-mode handlers ignore unmatched
			// keys, so without this ctrl+c is swallowed inside every form
			// and dialog. ("q" stays mode-specific: it's typeable text in
			// the form inputs.)
			if m.mode == ModeNewForm {
				m.saveNewSessionDraft()
			}
			m.cancelPoll()
			return m, tea.Quit
		}
		if m.showingUpdateSteps() {
			m.flash = ""
		}
		if m.mode != ModeList && m.mode != ModeHelp && m.mode != ModeMultiView && isOverlayScrollKey(msg) && !m.typingInOverlay(msg) {
			var cmd tea.Cmd
			m.overlayViewport, cmd = m.overlayViewport.Update(msg)
			return m, cmd
		}
		switch m.mode {
		case ModeNewForm:
			return m.updateNewForm(msg)
		case ModeConfirmDelete:
			return m.updateConfirm(msg)
		case ModeNewProject:
			return m.updateNewProject(msg)
		case ModeConfirmDeleteProject:
			return m.updateConfirmDeleteProject(msg)
		case ModeProjectInitChoice:
			return m.updateProjectInitChoice(msg)
		case ModeTagForm:
			return m.updateTagForm(msg)
		case ModeFolderForm:
			return m.updateFolderForm(msg)
		case ModeFolders:
			return m.updateFolders(msg)
		case ModeConfirmDeleteFolder:
			return m.updateConfirmDeleteFolder(msg)
		case ModeHelp:
			return m.updateHelp(msg)
		case ModeWhatsNew:
			return m.updateWhatsNew(msg)
		case ModeEditSession:
			return m.updateEditSession(msg)
		case ModeStartFresh:
			return m.updateStartFresh(msg)
		case ModeEditProject:
			return m.updateEditProject(msg)
		case ModeProjectPicker:
			return m.updateProjectPicker(msg)
		case ModeThemePicker:
			return m.updateThemePicker(msg)
		case ModePickerFilter:
			return m.updatePickerFilter(msg)
		case ModeMultiView:
			return m.updateMultiView(msg)
		case ModeSearch:
			return m.updateSearch(msg)
		case ModeSettings:
			return m.updateSettings(msg)
		default:
			return m.updateList(msg)
		}
	}
	return m, nil
}

// typingInOverlay reports whether msg is a ctrl+u/ctrl+d meant for a text
// field (delete-to-start / delete-char). pgup/pgdown still scroll everywhere.
func (m *Model) typingInOverlay(msg tea.KeyMsg) bool {
	if k := msg.String(); k != "ctrl+u" && k != "ctrl+d" {
		return false
	}
	switch m.mode {
	case ModeNewForm, ModeNewProject, ModeEditProject, ModeTagForm, ModeFolderForm,
		ModeEditSession, ModeSearch, ModePickerFilter:
		return true
	case ModeSettings:
		return m.settingsInput.Focused()
	}
	return false
}

func isOverlayScrollKey(msg tea.KeyMsg) bool {
	switch msg.String() {
	case "pgup", "pgdown", "ctrl+u", "ctrl+d":
		return true
	default:
		return false
	}
}

func (m *Model) resetOverlayViewport() {
	m.overlayViewport.GotoTop()
	m.overlayMode = ModeList
	m.overlayFocus = -1
}

// openNewSessionForm opens the new-session dialog, pre-selecting the
// project it was opened from and the last agent used. With more than one
// project, focus still starts on the project selector so it's easy to see
// and change, it just isn't forced to an empty choice.
// openNewSessionForm opens the new-session form: blank, or — when a create
// failed while another form was open — as that failed one was submitted.
func (m *Model) openNewSessionForm() tea.Cmd {
	if len(m.failedCreates) > 0 {
		failed := m.failedCreates[0]
		m.failedCreates = m.failedCreates[1:]
		m.setNewForm(failed.Form)
		m.newFormErr = failed.Err.Error()
		return m.loadOrPrefetchOpenCodeOptions()
	}
	draft := m.loadNewSessionDraft()
	if slices.Contains(m.creating, draft) {
		// Saved by a submit that's still being created, not left unsent.
		draft = ""
	}
	f := newFormState{
		projIdx:    m.activeProj,
		focus:      newFormPromptFocus, // start below the project picker
		autoSubmit: m.cfg.AutoSubmitDefault,
		// The agent the last session was created with — global, not per
		// project. Model and thinking start on "default": those are never
		// remembered.
		selection: formSelection{agent: m.lastVisibleAgent()},
		prompt:    draft,
	}
	if len(m.projects) > 1 {
		f.focus = newFormProjFocus
	}
	m.setNewForm(f)
	return m.loadOrPrefetchOpenCodeOptions()
}

// newFormState is everything the new-session form holds, so a submitted form
// can be put back exactly as it was if its create fails.
type newFormState struct {
	projIdx, focus                               int
	selection                                    formSelection
	catalog                                      openCodeCatalog
	name, branch, baseBranch, ticket, pr, prompt string
	background, autoSubmit                       bool
}

func (m *Model) newFormSnapshot() newFormState {
	return newFormState{
		projIdx: m.newFormProjIdx, focus: m.newFormFocus,
		selection: m.captureFormSelection(), catalog: m.openCodeCatalog,
		name: m.nameInput.Value(), branch: m.branchInput.Value(), baseBranch: m.baseBranchInput.Value(),
		ticket: m.ticketInput.Value(), pr: m.prInput.Value(), prompt: m.promptInput.Value(),
		background: m.newFormOpenInBackground, autoSubmit: m.newFormAutoSubmit,
	}
}

// setNewForm opens the new-session form holding f.
func (m *Model) setNewForm(f newFormState) {
	// A failed create reopens the form from wherever the user is now; don't
	// drop them out of multi-view.
	m.sessionDialogReturn = ModeList
	if m.mode == ModeMultiView {
		m.sessionDialogReturn = ModeMultiView
	}
	m.mode = ModeNewForm
	m.newFormGeneration++
	// A read still running belongs to the old form; its result is dropped,
	// so its "pasting…" would never clear.
	m.promptPastePending = false
	if m.flash == "pasting…" {
		m.flash = ""
	}
	m.newFormErr = ""
	m.newFormProjIdx = f.projIdx
	m.newFormFocus = f.focus
	m.newFormExtraModel = ""
	m.openCodeCatalog = f.catalog
	m.openCodeCatalog.loading = false
	m.restoreFormSelection(f.selection)
	m.nameInput.SetValue(f.name)
	m.branchInput.SetValue(f.branch)
	m.baseBranchInput.SetValue(f.baseBranch)
	m.ticketInput.SetValue(f.ticket)
	m.prInput.SetValue(f.pr)
	m.promptInput.SetValue(f.prompt)
	m.newFormOpenInBackground, m.newFormAutoSubmit = f.background, f.autoSubmit
	m.newFormBlurAll()
	m.newFormFocusInput()
	m.resetOverlayViewport()
	m.resizeFormInputs()
}

// doneCreating drops one in-flight create with this first prompt.
func (m *Model) doneCreating(prompt string) {
	if i := slices.Index(m.creating, prompt); i >= 0 {
		m.creating = slices.Delete(m.creating, i, i+1)
	}
}

func (m *Model) updateList(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Any key but a second park press disarms the park confirm.
	parkArmed := m.parkArmed
	m.parkArmed = ""
	switch {
	case key.Matches(msg, m.keys.Quit):
		m.cancelPoll()
		return m, tea.Quit
	case key.Matches(msg, m.keys.Help):
		m.mode = ModeHelp
		m.sessionDialogReturn = ModeList
		m.resetOverlayViewport()
		return m, nil
	case key.Matches(msg, m.keys.Up):
		// m.sessions is already in display order (visibleList builds it
		// from the same rows the list renders), so the neighbour on screen
		// is the neighbouring index — no folder-aware walk needed here.
		if n := len(m.sessions); n > 0 {
			m.cursor = (m.cursor - 1 + n) % n
		}
	case key.Matches(msg, m.keys.Down):
		if n := len(m.sessions); n > 0 {
			m.cursor = (m.cursor + 1) % n
		}
	case key.Matches(msg, m.keys.MoveUp):
		return m.moveSelected(-1)
	case key.Matches(msg, m.keys.MoveDown):
		return m.moveSelected(1)
	case key.Matches(msg, m.keys.MoveProjLeft):
		if len(m.projects) > 0 && m.activeProj > 0 {
			return m, m.moveProjectCmd(m.projects[m.activeProj], -1)
		}
	case key.Matches(msg, m.keys.MoveProjRight):
		if len(m.projects) > 0 && m.activeProj < len(m.projects)-1 {
			return m, m.moveProjectCmd(m.projects[m.activeProj], 1)
		}
	case key.Matches(msg, m.keys.Tab), key.Matches(msg, m.keys.NextProject):
		m.switchProject(1)
		return m, m.prefetchOpenCodeOptions()
	case key.Matches(msg, m.keys.ShiftTab), key.Matches(msg, m.keys.PrevProject):
		m.switchProject(-1)
		return m, m.prefetchOpenCodeOptions()
	case key.Matches(msg, m.keys.NextProjectAll):
		if len(m.projects) > 0 {
			m.activeProj = (m.activeProj + 1) % len(m.projects)
			m.cursor = 0
			m.refreshSessions()
		}
		return m, m.prefetchOpenCodeOptions()
	case key.Matches(msg, m.keys.PrevProjectAll):
		if len(m.projects) > 0 {
			m.activeProj = (m.activeProj - 1 + len(m.projects)) % len(m.projects)
			m.cursor = 0
			m.refreshSessions()
		}
		return m, m.prefetchOpenCodeOptions()
	case key.Matches(msg, m.keys.Refresh):
		m.refreshSessions()
		m.nudge()
		return m, nil
	case key.Matches(msg, m.keys.RemoteLinks):
		m.forceCopyLinks = !m.forceCopyLinks
		state := "auto"
		if m.forceCopyLinks {
			state = "forced on"
		}
		m.setFlash("info", "ticket/PR links copy instead of open: "+state)
		return m, nil
	case key.Matches(msg, m.keys.Kill):
		if len(m.creating) > 0 {
			return m.flashError(fmt.Errorf("still creating a session — wait for it to finish"))
		}
		if len(m.sessions) > 0 {
			id := m.sessions[m.cursor].ID
			if m.viewFor(id).State == watcher.Working && parkArmed != id {
				m.parkArmed = id
				m.setFlash("error", m.sessions[m.cursor].Name+" is working — press x again to park it")
				return m, nil
			}
			m.setFlash("info", "parking "+m.sessions[m.cursor].Name+"…")
			return m, func() tea.Msg {
				if err := m.backend.KillTmux(id); err != nil {
					return ErrorMsg{Err: err}
				}
				return TmuxKilledMsg{ID: id}
			}
		}
	case key.Matches(msg, m.keys.DiffTool):
		if len(m.sessions) > 0 {
			if err := m.launchDiffTool(m.sessions[m.cursor]); err != nil {
				return m.flashError(err)
			}
			m.setFlash("info", "diff tool launched")
		}
		return m, nil
	case key.Matches(msg, m.keys.New):
		// No wait for a create already in flight: they overlap. The one
		// part that can't — two terminal opens racing iTerm2's "current
		// window" — is serialized where it happens (terminalBackend.open).
		if len(m.projects) == 0 {
			return m.flashError(fmt.Errorf("no projects configured — press / then n to add one"))
		}
		return m, m.openNewSessionForm()
	case key.Matches(msg, m.keys.Delete):
		if len(m.creating) > 0 {
			return m.flashError(fmt.Errorf("still creating a session — wait for it to finish"))
		}
		if len(m.marked) > 0 {
			return m.openBatchDelete()
		}
		if len(m.sessions) > 0 {
			if s := m.sessions[m.cursor]; s.Protected {
				return m.flashError(fmt.Errorf("%s is protected — turn it off with e (edit session) to delete it", s.Name))
			}
			id := m.sessions[m.cursor].ID
			// Opens instantly on the last snapshot's status so the dialog
			// never visibly pauses, then fires a check of its own —
			// confirmChecking drives a small loading note until
			// ChangeSummaryMsg lands. Worth the extra call even though the snapshot carries a
			// status: this is the guard before a destructive action, and the
			// streamed one can be up to a minute old (see
			// sessionview.gitStaleAfter).
			m.confirmID = id
			m.confirmGit = m.gitStatusOf(id)
			m.confirmSummary = changeSummary{}
			m.confirmAck = false
			m.confirmChecking = true
			m.mode = ModeConfirmDelete
			m.sessionDialogReturn = ModeList
			// Without this the dialog inherits the previous overlay's scroll
			// offset and can open with the "what you're deleting" text
			// scrolled off-screen, leaving only "y to confirm" visible.
			m.resetOverlayViewport()
			return m, fetchChangeSummaryCmd(m.backend, id)
		}
	case key.Matches(msg, m.keys.Mark):
		m.toggleMark()
	case key.Matches(msg, m.keys.MarkFinished):
		m.markFinished()
	case key.Matches(msg, m.keys.Cancel):
		if len(m.marked) > 0 {
			m.marked = nil
			m.setFlash("info", "marks cleared")
		}
	case key.Matches(msg, m.keys.Archive):
		if len(m.creating) > 0 {
			return m.flashError(fmt.Errorf("still creating a session — wait for it to finish"))
		}
		if len(m.sessions) > 0 {
			id := m.sessions[m.cursor].ID
			nextID := m.neighborSessionID()
			archive := !m.showArchived
			return m, func() tea.Msg {
				_, err := m.backend.SetSessionArchived(id, archive)
				return SessionArchivedMsg{ID: id, Archived: archive, NextID: nextID, Err: err}
			}
		}
	case key.Matches(msg, m.keys.Pin):
		if len(m.sessions) > 0 {
			s := m.sessions[m.cursor]
			return m, func() tea.Msg {
				_, err := m.backend.SetSessionPinned(s.ID, !s.Pinned)
				return SessionPinnedMsg{ID: s.ID, Pinned: !s.Pinned, Err: err}
			}
		}
	case key.Matches(msg, m.keys.ShowArchived):
		m.showArchived = !m.showArchived
		m.cursor = 0
		m.refreshSessions()
	case key.Matches(msg, m.keys.Tag):
		if len(m.sessions) > 0 {
			s := m.sessions[m.cursor]
			m.mode = ModeTagForm
			m.sessionDialogReturn = ModeList
			m.tagForm = newTagForm(s.Ticket, s.PR)
			m.tagForm.id = s.ID
			m.resetOverlayViewport()
			m.resizeFormInputs()
		}
	case key.Matches(msg, m.keys.AssignFolder):
		if len(m.sessions) > 0 {
			s := m.sessions[m.cursor]
			m.mode = ModeFolderForm
			m.sessionDialogReturn = ModeList
			m.folderFormKind = "assign"
			m.folderFormSessionID = s.ID
			m.folderForm = newFolderForm("folder name (blank = none)", s.Folder)
			m.resetOverlayViewport()
			m.resizeFormInputs()
		}
	case key.Matches(msg, m.keys.ToggleFolder):
		if len(m.sessions) > 0 && m.cursor < len(m.sessions) {
			s := m.sessions[m.cursor]
			if s.Folder == "" {
				m.setFlash("info", "not in a folder — g files it into one")
				return m, nil
			}
			collapsed := !m.cfg.Folders[s.Folder].Collapsed
			return m, m.setFolderCollapsedCmd(s.Folder, collapsed, "")
		}
	case key.Matches(msg, m.keys.Folders):
		m.folderCursor = 0
		m.mode = ModeFolders
		m.sessionDialogReturn = ModeList
		m.resetOverlayViewport()
	case key.Matches(msg, m.keys.EditSession):
		if len(m.sessions) > 0 {
			s := m.sessions[m.cursor]
			m.mode = ModeEditSession
			m.sessionDialogReturn = ModeList
			m.resetOverlayViewport()
			m.sessionForm = newSessionForm(s.ID, s.Project, s.Name, m.agentNameIndex(s.AgentName()), s.Dangerous, s.Protected)
			m.resizeFormInputs()
		}
	case key.Matches(msg, m.keys.ProjectPicker):
		// No zero-projects guard: the picker is now the only way to add a
		// project (main list's P/E were removed), so it has to stay reachable
		// even with none yet — its own empty-state hint covers that ("press
		// n to add one").
		m.pickerCursor = m.activeProj
		m.mode = ModeProjectPicker
		m.sessionDialogReturn = ModeList
		m.resetOverlayViewport()
		return m, nil
	case key.Matches(msg, m.keys.Settings):
		m.openSettings()
		return m, nil
	case key.Matches(msg, m.keys.Search):
		m.searchInput.SetValue("")
		m.searchInput.Focus()
		m.searchCursor = 0
		m.refreshSearchResults()
		m.mode = ModeSearch
		m.sessionDialogReturn = ModeList
		m.resetOverlayViewport()
		return m, nil
	case key.Matches(msg, m.keys.Open):
		if len(m.sessions) > 0 {
			return m, m.openSessionCmd(m.sessions[m.cursor].ID)
		}
	case key.Matches(msg, m.keys.StartFresh):
		if len(m.sessions) > 0 {
			return m.openStartFresh(m.sessions[m.cursor])
		}
	case key.Matches(msg, m.keys.Update):
		if m.updating {
			return m, nil
		}
		// The background poll only runs hourly, so nothing cached doesn't
		// mean up to date — ask GitHub now; UpdateCheckedMsg takes it from
		// there.
		if m.UpdateVersion == "" {
			m.updating = true
			m.busy = true
			m.setFlash("info", "checking for updates…")
			return m, recheckUpdateCmd(m.Version)
		}
		if m.UpdateSteps != "" {
			m.setFlash("info", m.updateStepsText())
			return m, nil
		}
		m.updating = true
		m.busy = true
		m.setFlash("info", "updating to v"+m.UpdateVersion+"…")
		return m, runUpdateCmd()
	}
	return m, nil
}

// DebUpdateSteps is u's text for a .deb install, which can't update itself:
// apt needs root. The file is named in full: a glob matches nothing outside
// the download directory, and old and new packages both inside it.
// daemon-reload picks up a changed unit file; try-restart restarts the user
// core only if it's running, so the new TUI doesn't connect to the old
// binary. arch is dpkg's name, which for the released amd64 and arm64 is
// also Go's. updateStepsText fills in {version}. The backslash keeps the
// apt command whole at 40 columns, where it would wrap mid-path.
func DebUpdateSteps(arch string) string {
	deb := "moomux_{version}_" + arch + ".deb"
	return "Get " + deb + ", then:\nsudo apt install \\\n  ./" + deb + "\nsystemctl --user daemon-reload\nsystemctl --user try-restart moomux"
}

// updateStepsText is UpdateSteps for the version on offer.
func (m *Model) updateStepsText() string {
	return strings.ReplaceAll(m.UpdateSteps, "{version}", m.UpdateVersion)
}

// showingUpdateSteps reports whether the flash is u's upgrade steps.
func (m *Model) showingUpdateSteps() bool {
	return m.UpdateSteps != "" && m.flash == m.updateStepsText()
}

// SourceUpdateSteps is u's text for any other install (a release archive,
// go install, make install), which Homebrew doesn't manage. Both texts stay
// within the flash's three lines at 40 columns.
const SourceUpdateSteps = "Not a Homebrew install. Update it\nthe way you installed it: release\narchive, go install, or make install"

// switchProject moves the active project by delta, skipping empty ones —
// shared by Tab/Shift-Tab and the [/] and H/L alternates.
func (m *Model) switchProject(delta int) {
	if len(m.projects) == 0 {
		return
	}
	m.activeProj = m.nextNonEmptyProject(delta)
	m.cursor = 0
	m.refreshSessions()
}

// handleListMouse handles a mouse event against the current list/detail
// view — ModeList, ModeMultiView's single-project fallback, or ModeMultiView's
// real multi-panel grid (see renderListView/renderMultiView). In the
// single-project-fallback case any cursor movement is folded back into the
// focused project's own multi-view panel state before returning:
// renderMultiView's enterSingleProjectContext resyncs m.cursor from that
// state on every render, so without this a click would just get
// silently overwritten on the next frame. Ticket/PR icon clicks (via
// m.linkAt) work identically in all three cases — copy-vs-open over SSH
// (m.isRemote) isn't mode-specific, so mobile clients see the same behavior
// whether one panel or several are visible.
//
// A tap on a session row itself no longer opens/attaches it — a stray click
// used to launch a tmux attach unexpectedly, which is disruptive enough that
// it's not worth the tap-to-open convenience. In ModeList it just moves the
// cursor there; in ModeMultiView it does the multi-panel equivalent: pick
// that row's project (m.multiFocus) the same way Tab would. A click that
// lands elsewhere in a panel — the detail pane, an empty list, the title
// line — still picks that project via m.panelHits, just without moving its
// cursor, so anywhere in a project's square is how you pick which one to
// act on.
func (m *Model) handleListMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	var proj string
	var hasFocus bool
	if m.mode == ModeMultiView {
		proj, hasFocus = m.focusedMultiProject()
	}
	sync := func() {
		if hasFocus {
			m.leaveSingleProjectContext(proj)
		}
	}

	if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
		if url, copyOnly := m.linkAt(msg.X, msg.Y); url != "" {
			if copyOnly || m.isRemote() {
				// Over SSH, `open` launches a browser on the remote
				// machine, not the phone/laptop the user is actually
				// looking at — and moomux's mouse tracking means the
				// terminal never gets a chance to handle the tap as a
				// link itself. Copy the URL instead: OSC 52 isn't tied
				// to mouse mode, so it reaches the client's clipboard
				// regardless.
				//
				// This runs synchronously (not as a tea.Cmd) because a
				// Cmd executes in its own goroutine, concurrently with
				// bubbletea's render loop — both writing to os.Stdout at
				// once can interleave and corrupt the escape sequence
				// before the terminal ever sees a well-formed one.
				if err := browser.Copy(url); err != nil {
					m.setError(err)
					sync()
					return m, nil
				}
				m.setFlash("info", "copied "+url)
				sync()
				return m, nil
			}
			sync()
			return m, func() tea.Msg {
				if err := browser.Open(url); err != nil {
					return ErrorMsg{Err: err}
				}
				return LinkOpenedMsg{URL: url}
			}
		}
		// Not a ticket/PR icon — a tap on the row selects it (and, in
		// ModeMultiView, picks that row's project as the focused panel).
		if folder, ok := m.folderHeaderAt(msg.X, msg.Y); ok {
			collapsed := !m.cfg.Folders[folder].Collapsed
			return m, m.setFolderCollapsedCmd(folder, collapsed, "")
		}
		if id, ok := m.sessionRowAt(msg.X, msg.Y); ok {
			if m.mode == ModeMultiView {
				if p, ok := m.projectForSession(id); ok {
					m.focusMultiProject(p)
					for i, s := range m.multiViewSessionsFor(p) {
						if s.ID == id {
							m.multiCursors[p] = i
							break
						}
					}
				}
			} else {
				m.focusSession(id)
			}
		} else if m.mode == ModeMultiView {
			// Missed every row (e.g. the detail pane, an empty list, the
			// title line) but still landed inside a panel — pick that
			// project without touching its cursor.
			if p, ok := m.panelAt(msg.X, msg.Y); ok {
				m.focusMultiProject(p)
			}
		}
	}
	sync()
	return m, nil
}

// sessionIDs snapshots sessions' IDs in order.
func sessionIDs(sessions []session.Session) []string {
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

// moveSelected moves the selected session one step (-1 up, +1 down) and
// persists the result.
//
// The move itself is sessionview.Reorder's: it works in blocks, so a loose
// session hops a whole folder rather than landing between two of its
// members (where the next render would only pull it back out — a keypress
// that did nothing but write to disk), and a session inside a folder
// rearranges among its siblings without escaping. Reorder answers with the
// project's *entire* session order, hidden and archived rows included,
// which is what App.ReorderSessions needs: Store.Reorder numbers what it is
// handed 1..N, so anything left out keeps a stale Order that then
// interleaves with the renumbered ones.
func (m *Model) moveSelected(delta int) (tea.Model, tea.Cmd) {
	if m.cfg.SortRecentFirst {
		m.setFlash("info", "manual reorder is off while sorting by most-recently-opened (change in settings, s)")
		return m, nil
	}
	if m.cursor >= len(m.sessions) || len(m.projects) == 0 {
		return m, nil
	}
	proj := m.projects[m.activeProj]
	all := m.allSessions()
	rows := sessionview.BuildRows(all, m.cfg.Folders, proj)
	filtered := make(map[string]bool, len(all))
	for _, s := range all {
		if s.Archived != m.showArchived {
			filtered[s.ID] = true
		}
	}
	sel := m.sessions[m.cursor]
	ids, ok := sessionview.Reorder(rows, sel.ID, delta, func(id string) bool { return filtered[id] })
	if !ok {
		if sel.Folder != "" {
			m.setFlash("info", "already at the "+edgeWord(delta)+" of "+sel.Folder+" — g moves it out of the folder")
		}
		return m, nil
	}
	// Apply locally before the persist round-trips, so holding the key
	// sends each repeat against already-correct state instead of racing a
	// stale snapshot — see dispatchReorder.
	m.applyOrderLocally(ids)
	m.refreshSessionsAndSync()
	m.focusSession(sel.ID)
	return m, m.dispatchReorder(ids)
}

// edgeWord names the end of a folder a member just failed to move past.
func edgeWord(delta int) string {
	if delta < 0 {
		return "top"
	}
	return "bottom"
}

// applyOrderLocally rewrites the cached session list so ids' new relative
// order shows immediately, without waiting for the persist to round-trip
// and a fresh snapshot to arrive. The sessions named in ids keep the set of
// slots they already occupy in the cached list — they may be scattered
// through it, since it holds every project — and are refilled in the new
// order, leaving every other project exactly where it was.
func (m *Model) applyOrderLocally(ids []string) {
	pos := make(map[string]int, len(ids))
	for i, id := range ids {
		pos[id] = i
	}
	// Copy rather than rewrite in place: the cached list can be the very
	// slice the backend returned (nothing promises a copy), and reordering
	// that would edit the store's own answer — the local guess would then
	// survive a failed persist, since there'd be nothing unmutated left to
	// re-read.
	reordered := func(list []session.Session) []session.Session {
		out := append([]session.Session(nil), list...)
		var slots []int
		byID := make(map[string]session.Session, len(ids))
		for i, s := range out {
			if _, ok := pos[s.ID]; ok {
				slots = append(slots, i)
				byID[s.ID] = s
			}
		}
		next := 0
		for _, id := range ids {
			s, ok := byID[id]
			if !ok || next >= len(slots) {
				continue
			}
			out[slots[next]] = s
			next++
		}
		return out
	}
	list := reordered(m.allSessions())
	m.sessCache = list
	m.sessCacheValid = true
	if m.snapSessions != nil {
		m.snapSessions = list
	}
	// The per-Update memo is dropped on the next Update, and with no
	// snapshot in hand the list is re-read from the backend — which has not
	// heard about this move yet. snapOrder is the existing answer to
	// exactly that ("put a backend read back into the order the core last
	// served", see inLastServedOrder), so record the move there too and a
	// key-repeat's second press works from the order the first one left.
	m.snapOrder = make(map[string]int, len(list))
	for i, s := range list {
		m.snapOrder[s.ID] = i
	}
}

// dispatchReorder persists the given full project order via
// ReorderSessions.
//
// Only one persist is ever in flight: a call made while one is already
// running just records the latest order and returns a nil Cmd instead of
// starting a second goroutine. Without that, two nearly-simultaneous moves
// (e.g. holding the key, which sends fast key-repeats) would each fire
// independently; tea.Cmd completions don't arrive in dispatch order, so if
// the *older* move's goroutine happened to finish after the newer one's,
// its stale order would silently overwrite (and so revert) the newer move
// on disk even though the UI kept showing it. The SessionsReorderedMsg
// handler fires the deferred persist once the in-flight one completes, so
// at most one write is ever in flight and completions can't reorder
// relative to dispatch.
func (m *Model) dispatchReorder(ids []string) tea.Cmd {
	if m.reorderInFlight {
		m.reorderDirty = true
		m.reorderPending = ids
		return nil
	}
	m.reorderInFlight = true
	return func() tea.Msg { return SessionsReorderedMsg{Err: m.backend.ReorderSessions(ids)} }
}

// applyFolderChange lands a folder mutation's result: the fresh config
// snapshot (folder names, order and collapse state all live in
// Config.Folders, which m.cfg owns its own copy of) plus a session re-read,
// because membership itself lives on each Session — sessionsChanged is what
// drops the last streamed snapshot so the re-read actually sees the new
// Folder fields instead of the pre-mutation ones.
func (m *Model) applyFolderChange(cfg *config.Config) {
	m.applyCfg(cfg)
	m.sessionsChanged()
	m.refreshSessionsAndSync()
}

// applyCfg lands a config snapshot this front end's own mutation produced.
// It stamps cfgAppliedAt as well as copying, because the snapshot stream
// carries a config too (see applyStreamedCfg): a snapshot built moments
// before the write would otherwise arrive just after it and revert what the
// user just did, for a whole poll interval.
func (m *Model) applyCfg(cfg *config.Config) {
	if cfg == nil {
		return
	}
	*m.cfg = *cfg
	m.cfgAppliedAt = time.Now()
}

// applyStreamedCfg lands the config the core serves on every snapshot, so
// changes made by another front end — a project added in the Mac app, a
// theme switched in a second `moomux ui`, a folder renamed by either — show
// up here instead of waiting for a restart. Skips a snapshot built before
// our own last mutation, which would be reporting the config as it was
// before that write.
func (m *Model) applyStreamedCfg(snap sessionview.Snapshot) {
	if snap.Cfg == nil || snap.PollTime.Before(m.cfgAppliedAt) {
		return
	}
	theme, appearance := m.cfg.Theme, m.cfg.Appearance
	// m.activeProj and m.pickerCursor are indexes into m.projects, and the
	// list we are about to replace may have had a project added or removed
	// anywhere in it. Re-anchor by name, the same way ProjectMovedMsg does:
	// clamping alone (all refreshProjects does) silently moves the user to a
	// different project with no keypress when an earlier one disappears.
	activeName, pickerName := m.projectAt(m.activeProj), m.projectAt(m.pickerCursor)
	*m.cfg = *snap.Cfg
	m.refreshProjects()
	if i := indexOfProject(m.projects, activeName); i >= 0 {
		m.activeProj = i
	}
	if i := indexOfProject(m.projects, pickerName); i >= 0 {
		m.pickerCursor = i
	}
	// Theme is global lipgloss state, not something View re-reads from
	// m.cfg, so it has to be pushed — but only on an actual change.
	if m.cfg.Theme != theme {
		applyTheme(m.cfg.Theme)
	}
	// Appearance, same, with one exception: "" means auto-detect, and
	// applyAppearance resolves that by asking the terminal for its
	// background (OSC 11). Doing that from here would put a query on the tty
	// underneath a running bubbletea program, racing its input reader for
	// the reply. An explicit light/dark needs no query, so push those and
	// leave a remote switch *to* auto for the next start.
	if m.cfg.Appearance != appearance && m.cfg.Appearance != "" {
		applyAppearance(m.cfg.Appearance)
	}
}

// projectAt is m.projects[i] for an index that may be stale or out of range.
func (m *Model) projectAt(i int) string {
	if i < 0 || i >= len(m.projects) {
		return ""
	}
	return m.projects[i]
}

// cfgSnapshotOnSuccess returns a fresh ConfigSnapshot for a mutation Msg's
// Cfg field when err is nil, or nil when the mutation failed (nothing
// changed, so Update() has nothing to apply). Only ever call this from
// inside a tea.Cmd closure, right after the mutation call whose err it's
// given — never from Update()/View() directly.
func (m *Model) cfgSnapshotOnSuccess(err error) *config.Config {
	if err != nil {
		return nil
	}
	snap := m.backend.ConfigSnapshot()
	return &snap
}

// setFolderCollapsedCmd persists a folder's collapse state. focusID, when
// set, is the session the cursor should land on once the change applies —
// used when expanding a folder in order to reach a member inside it.
func (m *Model) setFolderCollapsedCmd(folder string, collapsed bool, focusID string) tea.Cmd {
	return func() tea.Msg {
		err := m.backend.SetFolderCollapsed(folder, collapsed)
		return FolderCollapsedSetMsg{
			Name:      folder,
			Collapsed: collapsed,
			FocusID:   focusID,
			Err:       err,
			Cfg:       m.cfgSnapshotOnSuccess(err),
		}
	}
}

func (m *Model) moveProjectCmd(name string, delta int) tea.Cmd {
	return func() tea.Msg {
		err := m.backend.MoveProject(name, delta)
		return ProjectMovedMsg{Name: name, Err: err, Cfg: m.cfgSnapshotOnSuccess(err)}
	}
}

// openSessionCmd returns a Cmd that opens/attaches the given session, used
// by the Enter/o key binding.
func (m *Model) openSessionCmd(id string) tea.Cmd {
	if i := m.indexOfSession(id); i >= 0 {
		m.setFlash("info", "opening "+m.sessions[i].Name+"…")
	}
	return func() tea.Msg {
		hint, err := m.backend.OpenSession(id)
		if err != nil {
			return ErrorMsg{Err: err}
		}
		return SessionOpenedMsg{ID: id, Hint: hint}
	}
}

// updateHelp handles keys while the help overlay is open. Any of ?, esc, or q
// dismisses it; ctrl+c still quits the app outright.
func (m *Model) updateHelp(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" {
		m.cancelPoll()
		return m, tea.Quit
	}
	switch {
	case key.Matches(msg, m.keys.Help), key.Matches(msg, m.keys.Cancel), key.Matches(msg, m.keys.Quit):
		m.mode = m.sessionDialogReturn
		return m, nil
	}
	var cmd tea.Cmd
	m.overlayViewport, cmd = m.overlayViewport.Update(msg)
	return m, cmd
}

// maybeShowWhatsNew opens the release notes once per upgrade: when the core's
// version differs from the one this machine last saw and has notes since. It
// waits for the main view (never yanks a form from under the user's fingers) and
// marks the version seen as it opens, so quitting with it up doesn't show it
// again. A save failure only means it shows again next launch.
func (m *Model) maybeShowWhatsNew(n *whatsnew.Notes) {
	if m.whatsNewChecked || n == nil || (m.mode != ModeList && m.mode != ModeMultiView) {
		return
	}
	m.whatsNewChecked = true
	if n.Version == m.client.WhatsNewSeen {
		return
	}
	m.whatsNew = whatsnew.After(n.Releases, m.client.WhatsNewSeen, n.Version)
	m.client.WhatsNewSeen = n.Version
	if err := config.SaveClient(m.clientPath, m.client); err != nil {
		slog.Warn("save client config", "path", m.clientPath, "err", err)
	}
	if len(m.whatsNew) > 0 {
		m.sessionDialogReturn = m.mode
		m.mode = ModeWhatsNew
		m.resetOverlayViewport()
	}
}

func (m *Model) updateWhatsNew(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.String() == "enter", key.Matches(msg, m.keys.Cancel), key.Matches(msg, m.keys.Quit):
		m.mode = m.sessionDialogReturn
		return m, nil
	}
	var cmd tea.Cmd
	m.overlayViewport, cmd = m.overlayViewport.Update(msg)
	return m, cmd
}

type openCodeCatalog struct {
	config.OpenCodeOptions
	key             openCodeProject
	agentIdx        int
	loading, loaded bool
	err             error
}

type openCodeProject struct {
	project, repo string
}

type openCodeDiscovery struct {
	options  config.OpenCodeOptions
	loadedAt time.Time // zero while the lookup is in flight
}

type openCodeOptionsMsg struct {
	key     openCodeProject
	options config.OpenCodeOptions
	err     error
}

const openCodeOptionsTTL = 2 * time.Minute

func (m *Model) openCodeProjectAt(index int) openCodeProject {
	project := m.projectAt(index)
	return openCodeProject{project: project, repo: m.cfg.Projects[project].Repo}
}

func (m *Model) prefetchOpenCodeOptions() tea.Cmd {
	return m.prefetchOpenCodeOptionsFor(m.activeProj)
}

func (m *Model) prefetchOpenCodeOptionsFor(projIdx int) tea.Cmd {
	if !slices.Contains(m.pickerAgents(""), "opencode") {
		return nil
	}
	_, _, cmd := m.discoverOpenCodeOptions(m.openCodeProjectAt(projIdx))
	return cmd
}

func (m *Model) loadOrPrefetchOpenCodeOptions() tea.Cmd {
	if m.agentNames()[m.newFormAgentIdx] == "opencode" {
		return m.loadOpenCodeOptions()
	}
	return m.prefetchOpenCodeOptionsFor(m.newFormProjIdx)
}

// A form can join prefetch or use its result immediately. Once a form has
// choices, keep them stable for the lifetime of that project selection.
func (m *Model) loadOpenCodeOptions() tea.Cmd {
	key := m.openCodeProjectAt(m.newFormProjIdx)
	if m.agentNames()[m.newFormAgentIdx] != "opencode" || key.project == "" {
		return nil
	}
	if m.openCodeCatalog.key == key && (m.openCodeCatalog.loading || m.openCodeCatalog.loaded) {
		return nil
	}
	opts, loaded, cmd := m.discoverOpenCodeOptions(key)
	m.openCodeCatalog = openCodeCatalog{key: key, OpenCodeOptions: opts, loaded: loaded, loading: !loaded}
	return cmd
}

func (m *Model) discoverOpenCodeOptions(key openCodeProject) (config.OpenCodeOptions, bool, tea.Cmd) {
	if key.project == "" {
		return config.OpenCodeOptions{}, false, nil
	}
	if entry, ok := m.openCodeDiscoveries[key]; ok {
		if entry.loadedAt.IsZero() {
			return config.OpenCodeOptions{}, false, nil
		}
		if time.Since(entry.loadedAt) < openCodeOptionsTTL {
			return entry.options, true, nil
		}
	}
	if m.openCodeDiscoveries == nil {
		m.openCodeDiscoveries = make(map[openCodeProject]openCodeDiscovery)
	}
	m.openCodeDiscoveries[key] = openCodeDiscovery{}
	backend := m.backend
	return config.OpenCodeOptions{}, false, func() tea.Msg {
		opts, err := backend.OpenCodeOptions(key.project)
		return openCodeOptionsMsg{key: key, options: opts, err: err}
	}
}

func (m *Model) updateNewForm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.saveNewSessionDraft()
		m.mode = m.sessionDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.Tab), key.Matches(msg, m.keys.ShiftTab):
		if key.Matches(msg, m.keys.ShiftTab) {
			m.newFormMoveFocus(-1)
		} else {
			m.newFormMoveFocus(1)
		}
		return m, nil
	case key.Matches(msg, m.keys.FormDown), key.Matches(msg, m.keys.FormUp):
		// The prompt field is a multi-line textarea — leave ↑/↓ to it for
		// moving the cursor between lines. But if you're on the first
		// or last line, let it switch fields!
		if m.newFormFocus == newFormPromptFocus {
			atTop := m.promptInput.Line() == 0
			atBottom := m.promptInput.Line() == m.promptInput.LineCount()-1
			if (key.Matches(msg, m.keys.FormUp) && !atTop) || (key.Matches(msg, m.keys.FormDown) && !atBottom) {
				break
			}
		}
		if key.Matches(msg, m.keys.FormUp) {
			m.newFormMoveFocus(-1)
		} else {
			m.newFormMoveFocus(1)
		}
		return m, nil
	case key.Matches(msg, m.keys.Left), key.Matches(msg, m.keys.Right):
		// Only steer the project/agent selectors when one of them is the
		// focused field; otherwise the arrows belong to the text input's
		// cursor.
		if m.newFormFocus == newFormProjFocus {
			old := m.newFormProjIdx
			if len(m.projects) > 0 {
				if m.newFormProjIdx < 0 {
					m.newFormProjIdx = 0
				} else if key.Matches(msg, m.keys.Left) {
					m.newFormProjIdx = (m.newFormProjIdx - 1 + len(m.projects)) % len(m.projects)
				} else {
					m.newFormProjIdx = (m.newFormProjIdx + 1) % len(m.projects)
				}
			}
			if old != m.newFormProjIdx {
				m.openCodeCatalog = openCodeCatalog{}
				if m.agentNames()[m.newFormAgentIdx] == "opencode" {
					m.newFormModelIdx, m.newFormExtraModel, m.newFormThinkingIdx = 0, "", 0
				}
				return m, m.loadOrPrefetchOpenCodeOptions()
			}
			return m, nil
		}
		if m.newFormFocus == newFormAgentFocus {
			agent := m.agentNames()[m.newFormAgentIdx]
			step := 1
			if key.Matches(msg, m.keys.Left) {
				step = -1
			}
			next := m.cycleAgent(agent, step)
			if next == m.newFormAgentIdx {
				return m, nil
			}
			m.newFormAgentIdx = next
			m.newFormModelIdx = 0
			m.newFormExtraModel = ""
			m.openCodeCatalog.agentIdx = 0
			m.newFormThinkingIdx = 0
			return m, m.loadOpenCodeOptions()
		}
		switch m.newFormFocus {
		case newFormModelFocus, newFormOpenCodeAgentFocus, newFormThinkingFocus:
			if cmd := m.loadOpenCodeOptions(); cmd != nil {
				return m, cmd
			}
		}
		if m.newFormFocus == newFormOpenCodeAgentFocus {
			prev := m.newFormThinkingNames()[m.newFormThinkingIdx]
			n := len(m.openCodeCatalog.Agents)
			if n > 0 {
				step := 1
				if key.Matches(msg, m.keys.Left) {
					step = -1
				}
				m.openCodeCatalog.agentIdx = (m.openCodeCatalog.agentIdx + step + n) % n
				m.newFormKeepThinking(prev)
			}
			return m, nil
		}
		if m.newFormFocus == newFormModelFocus {
			agent := m.agentNames()[m.newFormAgentIdx]
			names := m.newFormModelChoices(agent)
			// Each model has its own thinking levels; keep the chosen one
			// where the new model offers it.
			prev := m.newFormThinkingNames()[m.newFormThinkingIdx]
			if key.Matches(msg, m.keys.Left) {
				m.newFormModelIdx = (m.newFormModelIdx - 1 + len(names)) % len(names)
			} else {
				m.newFormModelIdx = (m.newFormModelIdx + 1) % len(names)
			}
			m.newFormKeepThinking(prev)
			return m, nil
		}
		if m.newFormFocus == newFormThinkingFocus {
			names := m.newFormThinkingNames()
			if key.Matches(msg, m.keys.Left) {
				m.newFormThinkingIdx = (m.newFormThinkingIdx - 1 + len(names)) % len(names)
			} else {
				m.newFormThinkingIdx = (m.newFormThinkingIdx + 1) % len(names)
			}
			return m, nil
		}
		if m.newFormFocus == newFormOpenTerminalFocus {
			m.newFormOpenInBackground = !m.newFormOpenInBackground
			return m, nil
		}
		if m.newFormFocus == newFormAutoSubmitFocus {
			m.newFormAutoSubmit = !m.newFormAutoSubmit
			return m, nil
		}
	case key.Matches(msg, m.keys.Enter):
		if m.newFormFocus == newFormPromptFocus {
			// Enter inserts a newline in the multi-line prompt field instead
			// of submitting — tab to another field to submit with Enter.
			break
		}
		if m.newFormProjIdx < 0 || m.newFormProjIdx >= len(m.projects) {
			m.newFormErr = "choose a project — tab to the project row, then ←→"
			return m, nil
		}
		name := m.nameInput.Value()
		branch := m.branchInput.Value()
		baseBranch := m.baseBranchInput.Value()
		ticket := m.ticketInput.Value()
		pr := m.prInput.Value()
		firstPrompt := m.promptInput.Value()
		m.newFormErr = ""
		proj := m.projects[m.newFormProjIdx]
		agent := m.agentNames()[m.newFormAgentIdx]
		_, model := m.newFormAgentModel()
		thinking := m.newFormThinkingNames()[m.newFormThinkingIdx]
		var primary string
		if agent == "opencode" {
			primary = m.openCodeAgent().ID
			if thinking != "default" {
				model = m.openCodeEffortModel() + "#" + thinking
			}
			thinking = ""
		}
		openTerminal := !m.newFormOpenInBackground
		// Saved before the create runs, so the prompt outlives the TUI
		// itself dying mid-create; SessionCreatedMsg clears it.
		m.saveNewSessionDraft()
		m.mode = m.sessionDialogReturn
		label := name
		if label == "" {
			label = branch
		}
		if label == "" {
			// The core names it, after the prompt or at random.
			label = "session"
		}
		m.setFlash("info", "creating "+label+"…")
		m.creating = append(m.creating, firstPrompt)
		form := m.newFormSnapshot()
		autoSubmit := m.newFormAutoSubmit
		// Captured here, on the Update goroutine, rather than read from
		// m.cfg inside the closure below — that closure runs concurrently
		// with Update()/View(), which is the exact race this whole Cfg
		// plumbing exists to avoid (see New()'s doc comment on m.cfg).
		autoSubmitDefault := m.cfg.AutoSubmitDefault
		req := session.CreateRequest{
			Project: proj, Name: name, Agent: agent, OpenCodeAgent: primary, Branch: branch, BaseBranch: baseBranch,
			Ticket: ticket, PR: pr, Model: model, Thinking: thinking,
			Prompt: firstPrompt, AutoSubmit: autoSubmit, OpenTerminal: openTerminal,
		}
		return m, func() tea.Msg {
			var cfgSnap *config.Config
			if autoSubmit != autoSubmitDefault {
				// Best-effort: remembering the new default shouldn't block
				// session creation if the config write fails.
				cfgSnap = m.cfgSnapshotOnSuccess(m.backend.SetAutoSubmitDefault(autoSubmit))
			}
			s, hint, err := m.backend.CreateSession(req)
			if err != nil {
				return CreateFailedMsg{Err: err, Cfg: cfgSnap, Form: form}
			}
			// The core remembered the agent as the next default; pick that up.
			return SessionCreatedMsg{Session: s, Hint: hint, Cfg: m.cfgSnapshotOnSuccess(nil), Prompt: firstPrompt}
		}
	}
	// Any other focus is a selector or toggle row, with no text input to type
	// into.
	var cmd tea.Cmd
	switch m.newFormFocus {
	case newFormNameFocus:
		m.nameInput, cmd = m.nameInput.Update(msg)
	case newFormBranchFocus:
		m.branchInput, cmd = m.branchInput.Update(msg)
	case newFormBaseBranchFocus:
		m.baseBranchInput, cmd = m.baseBranchInput.Update(msg)
	case newFormPromptFocus:
		if key.Matches(msg, m.promptInput.KeyMap.Paste) {
			return m, m.readPromptClipboard()
		}
		m.promptInput, cmd = m.promptInput.Update(msg)
	case newFormTicketFocus:
		m.ticketInput, cmd = m.ticketInput.Update(msg)
	case newFormPRFocus:
		m.prInput, cmd = m.prInput.Update(msg)
	}
	return m, cmd
}

// joinHint combines two non-empty hint strings for display; either may be
// empty.
// newFormMoveFocus blurs the currently focused field and shifts focus by
// delta rows through newFormFields (wrapping), then focuses whatever field
// lands there.
func (m *Model) newFormMoveFocus(delta int) {
	m.newFormBlurAll()
	fields := m.newFormFields()
	pos := slices.Index(fields, m.newFormFocus)
	m.newFormFocus = fields[(pos+delta+len(fields))%len(fields)]
	m.newFormFocusInput()
}

func (m *Model) newFormBlurAll() {
	m.nameInput.Blur()
	m.branchInput.Blur()
	m.baseBranchInput.Blur()
	m.ticketInput.Blur()
	m.prInput.Blur()
	m.promptInput.Blur()
}

// newFormFocusInput focuses the text input at the current focus, if any — the
// selector and toggle rows have nothing to focus.
func (m *Model) newFormFocusInput() {
	switch m.newFormFocus {
	case newFormNameFocus:
		m.nameInput.Focus()
	case newFormBranchFocus:
		m.branchInput.Focus()
	case newFormBaseBranchFocus:
		m.baseBranchInput.Focus()
	case newFormPromptFocus:
		m.promptInput.Focus()
	case newFormTicketFocus:
		m.ticketInput.Focus()
	case newFormPRFocus:
		m.prInput.Focus()
	}
}

func (m *Model) updateConfirm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.batchIDs != nil {
		return m.updateBatchConfirm(msg)
	}
	switch {
	case key.Matches(msg, m.keys.Confirm):
		if len(m.sessions) == 0 {
			m.mode = m.sessionDialogReturn
			return m, nil
		}
		if m.confirmChecking {
			// The fresh check hasn't resolved yet — acting on whatever's
			// cached (possibly nothing, possibly stale) would defeat the
			// point of checking at all. Ignore y until ChangeSummaryMsg lands.
			return m, nil
		}
		if m.confirmGit.ok && (m.confirmGit.dirty || m.confirmGit.unpushed) && !m.confirmAck {
			// First y on a dirty/unpushed worktree only acknowledges the
			// warning; a second y is required to actually delete.
			m.confirmAck = true
			return m, nil
		}
		id := m.confirmID
		i := m.indexOfSession(id)
		if i < 0 {
			m.mode = m.sessionDialogReturn
			return m, nil
		}
		nextID := m.neighborOf(i)
		m.mode = m.sessionDialogReturn
		// Hide the row and say so, as the batch path does: the delete takes
		// a while and the row would otherwise stay selectable.
		if m.deleting == nil {
			m.deleting = map[string]bool{}
		}
		m.deleting[id] = true
		m.setFlash("info", "deleting…")
		m.invalidateSessions()
		m.refreshSessions()
		return m, func() tea.Msg {
			hint, err := m.backend.DeleteSession(id)
			return SessionDeletedMsg{ID: id, NextID: nextID, Hint: hint, Err: err}
		}
	case key.Matches(msg, m.keys.No), key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
	}
	return m, nil
}

// cycleFormFocus blurs the currently focused textinput (if any), advances
// *focus by one step (forward or backward) with wraparound over total
// fields, then focuses the newly selected textinput (if any). *focus may
// land on an index >= len(inputs) to represent a non-textinput field (e.g.
// an agent selector); such indices are simply skipped for Blur/Focus.
func cycleFormFocus(inputs []textinput.Model, focus *int, total int, forward bool) {
	if *focus < len(inputs) {
		inputs[*focus].Blur()
	}
	if forward {
		*focus = (*focus + 1) % total
	} else {
		*focus = (*focus - 1 + total) % total
	}
	if *focus < len(inputs) {
		inputs[*focus].Focus()
	}
}

// adjustProjFormField steers the project form's non-text control at the
// current focus by delta (the emoji selector cycles; the dangerous and
// worktree toggles just flip either way), and reports whether focus was on
// one of them at all — false means ←/→ belongs to a text input's cursor.
// Shared by the add- and edit-project forms, which drive identical controls.
func (m *Model) adjustProjFormField(delta int) bool {
	switch m.projForm.focus {
	case projFormInputCount:
		m.projForm.emojiIdx = cycleProjectEmojiIdx(m.projForm.emojiChoices, m.projForm.emojiIdx, delta)
	case projFormInputCount + 1:
		m.projForm.dangerous = !m.projForm.dangerous
	case projFormInputCount + 2:
		m.projForm.noWorktree = !m.projForm.noWorktree
	default:
		return false
	}
	return true
}

func (m *Model) updateNewProject(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Cancel):
		// projectDialogReturn defaults to ModeList (its zero value), which is
		// also correct for New()'s zero-projects startup case that opens
		// this form directly without going through the picker or main list.
		m.mode = m.projectDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.Tab), key.Matches(msg, m.keys.FormDown):
		m.cycleProjFormFocus(newProjectFocuses, true)
		return m, nil
	case key.Matches(msg, m.keys.ShiftTab), key.Matches(msg, m.keys.FormUp):
		m.cycleProjFormFocus(newProjectFocuses, false)
		return m, nil
	case key.Matches(msg, m.keys.Left):
		if m.adjustProjFormField(-1) {
			return m, nil
		}
	case key.Matches(msg, m.keys.Right):
		if m.adjustProjFormField(1) {
			return m, nil
		}
	case key.Matches(msg, m.keys.Enter):
		name := m.projForm.inputs[0].Value()
		repo := m.projForm.inputs[1].Value()
		base := m.projForm.inputs[2].Value()
		prefix := m.projForm.inputs[3].Value()
		emoji := projectEmojiFieldValue(m.projForm.emojiChoices, m.projForm.emojiIdx)
		// An empty base branch is defaulted by the core (validateProjectLocked
		// in internal/app), which is where it belongs — every client would
		// otherwise need the same literal, and drift the day it changes.
		p := config.Project{Repo: repo, BaseBranch: base, BranchPrefix: prefix, Emoji: emoji, Dangerous: m.projForm.dangerous, NoWorktree: m.projForm.noWorktree}
		return m, func() tea.Msg {
			warning, err := m.backend.AddProject(name, p)
			return ProjectAddedMsg{Kind: "add", Name: name, Project: p, Err: err, Warning: warning, Cfg: m.cfgSnapshotOnSuccess(err)}
		}
	}
	if m.projForm.focus < projFormInputCount {
		var cmd tea.Cmd
		m.projForm.inputs[m.projForm.focus], cmd = m.projForm.inputs[m.projForm.focus].Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *Model) updateEditSession(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.busy {
		// A background op is in flight (possibly a session create started
		// before this overlay opened); still let the user close the form
		// instead of being stuck in an unresponsive modal.
		if key.Matches(msg, m.keys.Cancel) {
			m.mode = m.sessionDialogReturn
		}
		return m, nil
	}
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
	case key.Matches(msg, m.keys.Tab), key.Matches(msg, m.keys.ShiftTab),
		key.Matches(msg, m.keys.FormDown), key.Matches(msg, m.keys.FormUp):
		forward := !(key.Matches(msg, m.keys.ShiftTab) || key.Matches(msg, m.keys.FormUp))
		m.sessionForm.nameInput.Blur()
		if forward {
			m.sessionForm.focus = (m.sessionForm.focus + 1) % sessionFormFocusCount
		} else {
			m.sessionForm.focus = (m.sessionForm.focus + sessionFormFocusCount - 1) % sessionFormFocusCount
		}
		if m.sessionForm.focus == sessionFormNameFocus {
			m.sessionForm.nameInput.Focus()
		}
	case key.Matches(msg, m.keys.Left), key.Matches(msg, m.keys.Right):
		switch m.sessionForm.focus {
		case sessionFormAgentFocus:
			agent := m.agentNames()[m.sessionForm.agentIdx]
			if key.Matches(msg, m.keys.Left) {
				m.sessionForm.agentIdx = m.cycleAgent(agent, -1)
			} else {
				m.sessionForm.agentIdx = m.cycleAgent(agent, 1)
			}
		case sessionFormDangerousFocus:
			m.sessionForm.dangerous = !m.sessionForm.dangerous
		case sessionFormProtectedFocus:
			m.sessionForm.protected = !m.sessionForm.protected
		case sessionFormNameFocus:
			var cmd tea.Cmd
			m.sessionForm.nameInput, cmd = m.sessionForm.nameInput.Update(msg)
			return m, cmd
		}
	case key.Matches(msg, m.keys.Enter):
		id := m.sessionForm.id
		newName := m.sessionForm.nameInput.Value()
		agent := m.agentNames()[m.sessionForm.agentIdx]
		dangerous := m.sessionForm.dangerous
		protected := m.sessionForm.protected
		m.busy = true
		m.sessionForm.err = ""
		return m, func() tea.Msg {
			if _, err := m.backend.RenameSession(id, newName); err != nil {
				return SessionAgentUpdatedMsg{Err: err}
			}
			if _, err := m.backend.SetSessionAgent(id, agent, dangerous); err != nil {
				return SessionAgentUpdatedMsg{Err: err}
			}
			s, err := m.backend.SetSessionProtected(id, protected)
			return SessionAgentUpdatedMsg{Session: s, Err: err}
		}
	default:
		if m.sessionForm.focus == sessionFormNameFocus {
			var cmd tea.Cmd
			m.sessionForm.nameInput, cmd = m.sessionForm.nameInput.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

// newProjectFocuses is the rendered and tab order of the add-project form,
// the same as the macOS app's project sheet: where it lives, then what runs
// there, then the rarely-touched settings. Values are projForm.focus field
// ids — see projFormInputCount.
var newProjectFocuses = []int{
	1, 0, 2, // repo, name, base branch
	projFormInputCount + 1,                        // dangerous
	3, projFormInputCount + 2, projFormInputCount, // branch prefix, worktrees, emoji
}

// editProjectFocuses is newProjectFocuses less the name, which can't be
// changed, and for a plain project less everything about branches.
func editProjectFocuses(p config.Project) []int {
	if p.IsPlain() {
		return []int{1, projFormInputCount + 1, projFormInputCount}
	}
	return slices.DeleteFunc(slices.Clone(newProjectFocuses), func(f int) bool { return f == 0 })
}

func (m *Model) cycleEditProjectFocus(forward bool) {
	m.cycleProjFormFocus(editProjectFocuses(m.cfg.Projects[m.editProjectName]), forward)
}

// cycleProjFormFocus moves the project form's focus one step through
// focuses, blurring and focusing text inputs on the way.
func (m *Model) cycleProjFormFocus(focuses []int, forward bool) {
	current := 0
	for i, focus := range focuses {
		if focus == m.projForm.focus {
			current = i
			break
		}
	}
	if m.projForm.focus < len(m.projForm.inputs) {
		m.projForm.inputs[m.projForm.focus].Blur()
	}
	if forward {
		current = (current + 1) % len(focuses)
	} else {
		current = (current - 1 + len(focuses)) % len(focuses)
	}
	m.projForm.focus = focuses[current]
	if m.projForm.focus < len(m.projForm.inputs) {
		m.projForm.inputs[m.projForm.focus].Focus()
	}
}

func (m *Model) updateEditProject(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.busy {
		if key.Matches(msg, m.keys.Cancel) {
			m.mode = m.projectDialogReturn
		}
		return m, nil
	}
	project := m.cfg.Projects[m.editProjectName]
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.projectDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.Tab), key.Matches(msg, m.keys.FormDown):
		m.cycleEditProjectFocus(true)
		return m, nil
	case key.Matches(msg, m.keys.ShiftTab), key.Matches(msg, m.keys.FormUp):
		m.cycleEditProjectFocus(false)
		return m, nil
	case key.Matches(msg, m.keys.Left):
		if m.adjustProjFormField(-1) {
			return m, nil
		}
	case key.Matches(msg, m.keys.Right):
		if m.adjustProjFormField(1) {
			return m, nil
		}
	case key.Matches(msg, m.keys.Enter):
		project.Repo = m.projForm.inputs[1].Value()
		project.Emoji = projectEmojiFieldValue(m.projForm.emojiChoices, m.projForm.emojiIdx)
		project.Dangerous = m.projForm.dangerous
		if !project.IsPlain() {
			project.BaseBranch = m.projForm.inputs[2].Value()
			project.BranchPrefix = m.projForm.inputs[3].Value()
			project.NoWorktree = m.projForm.noWorktree
		}
		name := m.editProjectName
		m.busy = true
		m.projForm.err = ""
		return m, func() tea.Msg {
			err := m.backend.UpdateProject(name, project)
			return ProjectUpdatedMsg{Name: name, Err: err, Cfg: m.cfgSnapshotOnSuccess(err)}
		}
	}
	if m.projForm.focus < len(m.projForm.inputs) {
		var cmd tea.Cmd
		m.projForm.inputs[m.projForm.focus], cmd = m.projForm.inputs[m.projForm.focus].Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *Model) updateTagForm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.Tab), key.Matches(msg, m.keys.FormDown), key.Matches(msg, m.keys.ShiftTab), key.Matches(msg, m.keys.FormUp):
		forward := !(key.Matches(msg, m.keys.ShiftTab) || key.Matches(msg, m.keys.FormUp))
		cycleFormFocus(m.tagForm.inputs, &m.tagForm.focus, len(m.tagForm.inputs), forward)
		return m, nil
	case key.Matches(msg, m.keys.Enter):
		id := m.tagForm.id
		if m.indexOfSession(id) < 0 {
			m.mode = m.sessionDialogReturn
			return m, nil
		}
		ticket := m.tagForm.inputs[0].Value()
		pr := m.tagForm.inputs[1].Value()
		m.mode = m.sessionDialogReturn
		return m, func() tea.Msg {
			s, err := m.backend.SetSessionTags(id, ticket, pr)
			if err != nil {
				return ErrorMsg{Err: err}
			}
			return SessionTaggedMsg{Session: s}
		}
	}
	var cmd tea.Cmd
	m.tagForm.inputs[m.tagForm.focus], cmd = m.tagForm.inputs[m.tagForm.focus].Update(msg)
	return m, cmd
}

// indexOfProject returns name's index in m.projects, or -1 if it's not
// there (e.g. removed, or never added).
func indexOfProject(projects []string, name string) int {
	for i, n := range projects {
		if n == name {
			return i
		}
	}
	return -1
}

func (m *Model) activateProject(name string) {
	m.refreshProjects()
	if i := indexOfProject(m.projects, name); i >= 0 {
		m.activeProj = i
	}
	m.cursor = 0
	m.refreshSessions()
}

// finishProjectAdded is the shared tail of every successful ProjectAddedMsg
// branch (add/init/plain). Adding a project from the main list still funnels
// into creating its first session, but adding one from the picker returns to
// the picker — with the cursor following the project just added — rather
// than yanking the user into an unrelated dialog they didn't ask for.
func (m *Model) finishProjectAdded(name string) tea.Cmd {
	if m.projectDialogReturn == ModeProjectPicker {
		if i := indexOfProject(m.projects, name); i >= 0 {
			m.pickerCursor = i
		}
		m.mode = ModeProjectPicker
		m.resetOverlayViewport()
		return nil
	}
	return m.openNewSessionForm()
}

func (m *Model) updateProjectInitChoice(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, m.keys.Cancel) {
		m.mode = ModeNewProject
		return m, nil
	}
	switch msg.String() {
	case "i":
		name := m.pending.name
		p := m.pending.p
		return m, func() tea.Msg {
			err := m.backend.InitProjectAndAdd(name, p)
			return ProjectAddedMsg{Kind: "init", Name: name, Project: p, Err: err, Cfg: m.cfgSnapshotOnSuccess(err)}
		}
	case "s":
		name := m.pending.name
		p := m.pending.p
		return m, func() tea.Msg {
			err := m.backend.AddPlainProject(name, p)
			return ProjectAddedMsg{Kind: "plain", Name: name, Project: p, Err: err, Cfg: m.cfgSnapshotOnSuccess(err)}
		}
	case "esc", "b":
		m.mode = ModeNewProject
		return m, nil
	}
	return m, nil
}

func (m *Model) updateConfirmDeleteProject(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y":
		if len(m.projects) == 0 {
			m.mode = m.projectDialogReturn
			return m, nil
		}
		name := m.projects[m.activeProj]
		m.mode = m.projectDialogReturn
		return m, func() tea.Msg {
			err := m.backend.RemoveProject(name)
			return ProjectRemovedMsg{Name: name, Err: err, Cfg: m.cfgSnapshotOnSuccess(err)}
		}
	case "n", "esc":
		m.mode = m.projectDialogReturn
	}
	return m, nil
}

// updateSearch handles keys while ModeSearch is open: typing narrows
// m.searchResults live (via refreshSearchResults), FormUp/FormDown (arrow-
// only — j/k must stay literal text here, unlike updateProjectPicker's
// cursor list) move the selection, enter jumps to the selected session and
// closes the dialog, esc backs out to wherever search was opened from.
func (m *Model) updateSearch(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.FormUp):
		if len(m.searchResults) > 0 {
			m.searchCursor = (m.searchCursor - 1 + len(m.searchResults)) % len(m.searchResults)
		}
		return m, nil
	case key.Matches(msg, m.keys.FormDown):
		if len(m.searchResults) > 0 {
			m.searchCursor = (m.searchCursor + 1) % len(m.searchResults)
		}
		return m, nil
	case key.Matches(msg, m.keys.Enter):
		if len(m.searchResults) == 0 || m.searchCursor >= len(m.searchResults) {
			return m, nil
		}
		s := m.searchResults[m.searchCursor]
		if idx := indexOfProject(m.projects, s.Project); idx >= 0 {
			m.activeProj = idx
		}
		// The target session only appears once m.showArchived matches its
		// own Archived state — refreshSessions filters on that equality.
		m.showArchived = s.Archived
		m.refreshSessions()
		// A session inside a collapsed folder isn't in the list to focus:
		// expand its folder and land on it, rather than leaving the cursor
		// on whatever was selected before and acting on that instead.
		expand := tea.Cmd(nil)
		if !m.focusSession(s.ID) && s.Folder != "" {
			expand = m.setFolderCollapsedCmd(s.Folder, false, s.ID)
		}
		// Return to wherever search was opened from. If that's MultiView,
		// fold the newly-focused session into that project's own panel
		// state (m.multiCursors) and move panel focus (m.multiFocus) to it
		// — the same bookkeeping delegateToList does around updateList —
		// so the jump lands on the right panel/row instead of leaving the
		// previously-focused panel still highlighted.
		m.mode = m.sessionDialogReturn
		if m.mode == ModeMultiView {
			m.leaveSingleProjectContext(s.Project)
			if pi := indexOfProject(m.multiViewEligibleProjects(), s.Project); pi >= 0 {
				m.multiFocus = pi
				m.ensureMultiFocusVisible()
			}
		}
		return m, expand
	}
	var cmd tea.Cmd
	m.searchInput, cmd = m.searchInput.Update(msg)
	m.refreshSearchResults()
	return m, cmd
}

// updateProjectPicker handles keys while ModeProjectPicker is open: ↑↓/jk
// move the cursor, enter/o jumps to the highlighted project and closes the
// dialog, esc backs out without changing the active project.
func (m *Model) updateProjectPicker(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.Up):
		if len(m.projects) > 0 {
			m.pickerCursor = (m.pickerCursor - 1 + len(m.projects)) % len(m.projects)
		}
	case key.Matches(msg, m.keys.Down):
		if len(m.projects) > 0 {
			m.pickerCursor = (m.pickerCursor + 1) % len(m.projects)
		}
	// Reorder with the same up/down chords the session list uses (shift+↑↓ /
	// KJ) rather than MoveProjLeft/Right — this list is vertical, like the
	// session list, not the header's horizontal tabs.
	case key.Matches(msg, m.keys.MoveUp):
		if len(m.projects) > 0 && m.pickerCursor > 0 {
			return m, m.moveProjectCmd(m.projects[m.pickerCursor], -1)
		}
	case key.Matches(msg, m.keys.MoveDown):
		if len(m.projects) > 0 && m.pickerCursor < len(m.projects)-1 {
			return m, m.moveProjectCmd(m.projects[m.pickerCursor], 1)
		}
	// d rather than the main list's D (capitalized there to stay distinct
	// from the session-level d shown on the same screen) — the picker only
	// ever lists projects, so there's no session-level d to collide with.
	// e has no main-list equivalent at all anymore; edit only happens here.
	case key.Matches(msg, m.keys.Delete):
		if len(m.projects) > 0 {
			proj := m.projects[m.pickerCursor]
			if n := m.projectSessionCountFor(proj); n > 0 {
				return m.flashError(fmt.Errorf("%s has %d session(s) (incl. archived) — delete them first", proj, n))
			}
			// ModeConfirmDeleteProject acts on m.activeProj, so land on the
			// highlighted project first — the same "jump to it" step Open
			// does, just followed immediately by the confirm dialog instead
			// of returning to the list. Route through activateProject (not a
			// bare m.activeProj assignment) so m.sessions/m.cursor stay in
			// sync too — otherwise canceling back out of the confirm dialog
			// leaves the header pointing at this project while the session
			// list still shows the previous one's sessions.
			m.activateProject(proj)
			m.projectDialogReturn = ModeProjectPicker
			m.mode = ModeConfirmDeleteProject
			m.resetOverlayViewport()
		}
		return m, nil
	case key.Matches(msg, m.keys.EditSession):
		// m.busy stays true (not reset) if a previous edit's save is still
		// in flight when its Cancel is pressed — see updateEditProject's own
		// busy guard — so without this check a second edit opened here could
		// have its state clobbered when that first ProjectUpdatedMsg lands.
		if len(m.projects) > 0 && !m.busy {
			name := m.projects[m.pickerCursor]
			m.editProjectName = name
			m.projForm = m.editProjectForm(name, m.cfg.Projects[name])
			m.activateProject(name) // keeps m.sessions/m.cursor in sync — see the delete case above
			m.projectDialogReturn = ModeProjectPicker
			m.mode = ModeEditProject
			m.resetOverlayViewport()
			m.resizeFormInputs()
		}
		return m, nil
	case key.Matches(msg, m.keys.New):
		// No len(m.projects)==0 guard: this is now the only way to add a
		// project at all (past the zero-projects startup flow), so it must
		// work from the picker's own empty state too — see its "press n to
		// add one" hint.
		m.projectDialogReturn = ModeProjectPicker
		m.mode = ModeNewProject
		m.projForm = m.newProjectForm()
		m.resetOverlayViewport()
		m.resizeFormInputs()
		return m, nil
	case key.Matches(msg, m.keys.Open):
		if len(m.projects) > 0 {
			m.activeProj = m.pickerCursor
			m.cursor = 0
			m.refreshSessions()
			// Multi-view only shows projects with something to display (see
			// multiViewEligibleProjects) — pin this one so picking it
			// actually lands on it instead of returning to whatever was
			// focused before, or nothing at all if it has no sessions yet.
			proj := m.projects[m.activeProj]
			m.multiPinned = proj
			if idx := indexOfProject(m.multiViewEligibleProjects(), proj); idx >= 0 {
				m.multiFocus = idx
				m.ensureMultiFocusVisible()
			}
		}
		m.mode = m.sessionDialogReturn
		return m, m.prefetchOpenCodeOptions()
	}
	return m, nil
}

// openThemePicker opens ModeThemePicker, seeding the cursor and live-preview
// appearance from the persisted config so Esc has something to revert to.
// Only reachable from the settings screen's Theme row, so it always returns
// to ModeSettings rather than ModeList — it deliberately leaves
// sessionDialogReturn untouched, since ModeSettings itself still needs that
// value for its own Esc handling.
func (m *Model) openThemePicker() tea.Cmd {
	m.themeCursor = themeIndex(m.cfg.Theme)
	m.previewAppearance = m.cfg.Appearance
	m.mode = ModeThemePicker
	m.resetOverlayViewport()
	return nil
}

// openSettings opens ModeSettings at its first row. Like the other dialogs,
// it records where Esc should return to via sessionDialogReturn — delegateToList
// bumps this to ModeMultiView when opened from there (see its switch).
func (m *Model) openSettings() {
	m.settingsCursor = 0
	m.settingsEditing = false
	m.mode = ModeSettings
	m.sessionDialogReturn = ModeList
	m.resetOverlayViewport()
}

// updateSettings handles keys while ModeSettings is open. Up/down move the
// cursor; enter (or left/right, for the boolean rows) applies the row's
// change immediately — same as the O key it replaces for sort mode. The
// theme row is the exception: enter drills into ModeThemePicker instead of
// toggling anything itself, since a theme is a choice among many, not a
// boolean.
func (m *Model) updateSettings(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.settingsEditing {
		switch {
		case key.Matches(msg, m.keys.Cancel):
			m.settingsEditing = false
			return m, nil
		case key.Matches(msg, m.keys.Enter):
			value := strings.TrimSpace(m.settingsInput.Value())
			m.settingsEditing = false
			m.client.DiffTool = value
			if err := config.SaveClient(m.clientPath, m.client); err != nil {
				return m.flashError(err)
			}
			if value == "" {
				m.setFlash("info", "diff tool: not set")
			} else {
				m.setFlash("info", "diff tool: "+value)
			}
			return m, nil
		}
		var cmd tea.Cmd
		m.settingsInput, cmd = m.settingsInput.Update(msg)
		return m, cmd
	}
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
		return m, nil
	case key.Matches(msg, m.keys.Up):
		m.settingsCursor = (m.settingsCursor - 1 + len(settingsRows)) % len(settingsRows)
		return m, nil
	case key.Matches(msg, m.keys.Down):
		m.settingsCursor = (m.settingsCursor + 1) % len(settingsRows)
		return m, nil
	case key.Matches(msg, m.keys.Enter):
		return m.applySettingsRow(m.settingsCursor)
	case key.Matches(msg, m.keys.Left), key.Matches(msg, m.keys.Right):
		if settingsRows[m.settingsCursor].kind == settingsRowToggle {
			return m.applySettingsRow(m.settingsCursor)
		}
		return m, nil
	}
	return m, nil
}

// applySettingsRow applies row i's action: toggling a boolean setting and
// persisting it through the backend (errors aren't surfaced — same as the O
// key this replaces, config saves have no user-visible failure mode worth a
// dialog), or — for the theme row — drilling into ModeThemePicker.
//
// row.set(m.cfg, ...) writes m.cfg directly rather than going through a
// Msg's Cfg field like every other config mutation (see cfgSnapshotOnSuccess)
// — safe only because row.persist below runs synchronously, still on the
// Update() goroutine, unlike every other backend mutator which runs inside a
// tea.Cmd closure on its own goroutine. If SetSortRecentFirst/SetAutoTmux/
// SetCompactDetail/SetAutoSubmitDefault's blocking socket round trip
// (ipc.Client.mut) is ever moved into a Cmd to stop it freezing the UI over a
// slow connection, this direct write becomes racy too and needs the same
// Msg.Cfg treatment as the rest.
//
// It does still have to stamp cfgAppliedAt, because the snapshot stream
// writes m.cfg as well now (see applyStreamedCfg). row.persist is a blocking
// socket round trip on the attached path, and the core keeps emitting while
// it runs — so without the stamp a snapshot built before the toggle arrives
// just after it and flips the setting straight back.
func (m *Model) applySettingsRow(i int) (tea.Model, tea.Cmd) {
	row := settingsRows[i]
	switch row.kind {
	case settingsRowInfo:
		return m, nil
	case settingsRowDrill:
		return m, row.open(m)
	case settingsRowText:
		m.settingsInput = textinput.New()
		m.settingsInput.CharLimit = 256
		m.settingsInput.Placeholder = "diffier"
		m.settingsInput.SetValue(m.client.DiffTool)
		m.settingsInput.CursorEnd()
		m.settingsInput.Focus()
		m.settingsInput.Width = settingsInputWidth(m.overlayWidth(formHintWidth))
		m.settingsEditing = true
		return m, textinput.Blink
	}
	prev := row.get(m.cfg)
	next := !prev
	row.set(m.cfg, next)
	// A core that refuses the write (an older `moomux serve` that doesn't
	// know the method yet) must not leave the row showing a value nothing
	// saved — the next streamed snapshot would silently flip it back.
	if err := row.persist(m.backend, next); err != nil {
		row.set(m.cfg, prev)
		return m.flashError(fmt.Errorf("%s: %w", row.label, err))
	}
	m.setFlash("info", row.flash(next))
	// After persist, not before: any snapshot built while that round trip
	// was in flight predates this write and must not be allowed to land.
	m.cfgAppliedAt = time.Now()
	if row.refreshSessions {
		m.refreshSessions()
	}
	return m, nil
}

// updateThemePicker handles keys while ModeThemePicker is open. Up/down and
// 'a' apply their choice immediately (live preview); enter persists it, esc
// reverts to the config's last-saved theme/appearance.
func (m *Model) updateThemePicker(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Cancel):
		applyTheme(m.cfg.Theme)
		applyAppearance(m.cfg.Appearance)
		m.mode = ModeSettings
		return m, nil
	case key.Matches(msg, m.keys.Up):
		m.themeCursor = (m.themeCursor - 1 + len(themeNames)) % len(themeNames)
		applyTheme(themeNames[m.themeCursor])
		return m, nil
	case key.Matches(msg, m.keys.Down):
		m.themeCursor = (m.themeCursor + 1) % len(themeNames)
		applyTheme(themeNames[m.themeCursor])
		return m, nil
	case msg.String() == "a":
		m.previewAppearance = nextAppearance(m.previewAppearance)
		applyAppearance(m.previewAppearance)
		return m, nil
	case key.Matches(msg, m.keys.Enter):
		theme := themeNames[m.themeCursor]
		appearance := m.previewAppearance
		m.mode = ModeSettings
		return m, func() tea.Msg {
			if err := m.backend.SetTheme(theme, appearance); err != nil {
				return ErrorMsg{Err: err}
			}
			snap := m.backend.ConfigSnapshot()
			return ThemeSetMsg{Theme: theme, Appearance: appearance, Cfg: &snap}
		}
	}
	return m, nil
}

func (m *Model) flashError(err error) (tea.Model, tea.Cmd) {
	m.setError(err)
	return m, nil
}

// maybeRelaunch quits for the relaunch once the upgrade has landed and no
// create is still in flight.
func (m *Model) maybeRelaunch() tea.Cmd {
	if !m.relaunchPending || len(m.creating) > 0 {
		return nil
	}
	m.Relaunch = true
	return tea.Quit
}
