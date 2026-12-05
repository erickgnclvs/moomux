package tui

import (
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
)

// StatusTickMsg carries one snapshot of derived per-session state from the
// core. It replaces the model's views wholesale — a Snapshot is absolute
// state, not a delta.
type StatusTickMsg struct{ Snap sessionview.Snapshot }

type TmuxConfigCheckedMsg struct{ Incomplete bool }

// ChangeSummaryMsg carries the delete dialog's fresh check for one session,
// computed by fetchChangeSummaryCmd. Routine git status arrives on
// StatusTickMsg instead. ID guards
// against a stale result landing after the dialog moved on to another
// session (or closed).
type ChangeSummaryMsg struct {
	ID      string
	Summary changeSummary
}

// StatusChannelClosedMsg is delivered when the status watcher channel is
// closed. It is terminal: no attempt is made to restart the watcher.
type StatusChannelClosedMsg struct{}

type ErrorMsg struct{ Err error }

// CreateFailedMsg reports a failed session creation. Unlike ErrorMsg it
// reopens the new-session form with everything still typed in it — the first
// prompt can be several paragraphs of work, and dropping back to the list
// with only a flash message threw it away.
type CreateFailedMsg struct {
	Err error
	// Cfg, when set, is the backend's post-mutation config snapshot for
	// Update() to apply via *m.cfg = *Cfg — set only when the failed create
	// still persisted a new auto-submit default before failing; nil
	// otherwise.
	Cfg *config.Config
	// Form is the form as it was submitted. By the time the failure lands
	// the form may have been reopened for another session, so its fields
	// can't be trusted to still hold this one.
	Form newFormState
}

// UpdateCheckedMsg is delivered by recheckUpdateCmd, the on-demand check
// behind pressing u. Unlike the background check (Snapshot.UpdateAvailable) it always arrives: Version is
// empty when already current, Err is set when GitHub couldn't be reached.
type UpdateCheckedMsg struct {
	Version string
	Err     error
}

// UpdateAppliedMsg is delivered by runUpdateCmd once `brew upgrade moomux`
// finishes. Err is nil on success, in which case the caller quits the
// program so main() can exec the newly-installed binary in place.
type UpdateAppliedMsg struct{ Err error }

type InfoMsg struct {
	When time.Time
}

type SessionOpenedMsg struct {
	ID    string
	Hint  string
	Fresh bool
}
type LinkOpenedMsg struct{ URL string }
type SessionCreatedMsg struct {
	Session session.Session
	Hint    string
	// Cfg, when set, is the backend's post-mutation config snapshot for
	// Update() to apply via *m.cfg = *Cfg — set only when creating this
	// session also persisted a new auto-submit default; nil otherwise.
	Cfg *config.Config
	// Prompt is the first prompt as typed into the form — Session.Prompt is
	// the composed one — so the draft and m.creating can be matched to it.
	Prompt string
}

// SessionDeletedMsg is the result of an async delete. NextID is whichever
// session should take over the selection (the row below ID's, or above if it
// was last), pinned from m.sessions at the moment the delete was confirmed —
// before this arrives, a snapshot can resort the list on its own (another
// front end reorders or pins), so recomputing "the neighbor" only once
// this message lands would inherit that resort instead of the order the user
// actually saw when they confirmed the delete.
type SessionDeletedMsg struct {
	Err    error // the delete failed; the session is still there
	ID     string
	NextID string
	Hint   string
}

// SessionPinnedMsg is the result of an async pin/unpin toggle.
type SessionPinnedMsg struct {
	ID     string
	Pinned bool
	Err    error
}

// SessionArchivedMsg is the result of an async archive/restore toggle.
// Archived reflects the state applied (true = archived, false = restored).
// NextID mirrors SessionDeletedMsg's — pinned before the toggle fires, for
// the same reason.
type SessionArchivedMsg struct {
	ID       string
	Archived bool
	NextID   string
	Err      error
}
type SessionTaggedMsg struct{ Session session.Session }
type SessionAgentUpdatedMsg struct {
	Session session.Session
	Err     error
}
type TmuxKilledMsg struct{ ID string }

// SessionsReorderedMsg is the result of an async ReorderSessions call fired
// by dispatchReorder. Err is set if the persist failed, in which case
// Update() reverts the optimistic local reorder by re-syncing m.sessions
// from the (unchanged) backend.
type SessionsReorderedMsg struct {
	Err error
}

// Every folder mutation lives in config (Config.Folders — one flat global
// namespace, not per project), so each of these
// carries a fresh Cfg snapshot for Update() to apply via *m.cfg = *Cfg, the
// same as ProjectAddedMsg and friends — m.cfg is the model's own clone, so
// without it the write lands on disk and the list keeps rendering the old
// folder state. Nil means the mutation failed; see cfgSnapshotOnSuccess.

// SessionFolderSetMsg is the result of an async SetSessionFolder call, which
// also creates the folder on its first use — hence the Cfg snapshot.
type SessionFolderSetMsg struct {
	Session session.Session
	Cfg     *config.Config
}

// FolderCreatedMsg is the result of an async CreateFolder call.
type FolderCreatedMsg struct {
	Name string
	Err  error
	Cfg  *config.Config
}

// FolderRenamedMsg is the result of an async RenameFolder call.
type FolderRenamedMsg struct {
	OldName, NewName string
	Err              error
	Cfg              *config.Config
}

// FolderCollapsedSetMsg is the result of an async SetFolderCollapsed call.
// FocusID, when set, is the session the cursor should land on afterwards —
// how a jump into a collapsed folder (search) opens it and selects its
// target in one step.
type FolderCollapsedSetMsg struct {
	Name      string
	Collapsed bool
	FocusID   string
	Err       error
	Cfg       *config.Config
}

// FolderDeletedMsg is the result of an async DeleteFolder call.
type FolderDeletedMsg struct {
	Name string
	Err  error
	Cfg  *config.Config
}

// ProjectAddedMsg is the result of an async project-add flow. Kind
// distinguishes which backend call produced it ("add" for AddProject,
// "init" for InitProjectAndAdd, "plain" for AddPlainProject) since each
// flow reacts to errors differently in Update(). Cfg, like every other
// mutation Msg's Cfg field below, is the backend's post-mutation config
// snapshot for Update() to apply via *m.cfg = *Cfg; nil means the mutation
// failed and m.cfg should be left alone.
type ProjectAddedMsg struct {
	Kind    string
	Name    string
	Project config.Project
	Err     error
	// Warning accompanies a gitwt.ErrNotGitRepo Err: the core's note about
	// the path, shown in the init-choice dialog. Empty otherwise.
	Warning string
	Cfg     *config.Config
}

type ProjectRemovedMsg struct {
	Name string
	Err  error
	Cfg  *config.Config
}

// ProjectMovedMsg is the result of an async reorder (MoveProject) call.
// Update() re-syncs m.projects and re-anchors activeProj on Name once this
// arrives; Err is set if the persisted reorder failed.
type ProjectMovedMsg struct {
	Name string
	Err  error
	Cfg  *config.Config
}

type ProjectUpdatedMsg struct {
	Name string
	Err  error
	Cfg  *config.Config
}

// ThemeSetMsg is the result of an async SetTheme persist call.
type ThemeSetMsg struct {
	Theme      string
	Appearance string
	Cfg        *config.Config
}
