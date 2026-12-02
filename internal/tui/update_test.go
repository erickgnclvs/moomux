package tui

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

func keyRune(r string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(r)} }
func typeText(m *Model, s string) { m.Update(keyRune(s)) }

// tabTo tabs the new-session form forward until field focus has it, so a test
// names the field it wants rather than counting how many tabs away it is.
func tabTo(t *testing.T, m *Model, focus int) {
	t.Helper()
	for range newFormFieldCount {
		if m.newFormFocus == focus {
			return
		}
		press(m, tea.KeyTab)
	}
	t.Fatalf("field %d is not in the new-session form's tab cycle", focus)
}
func press(m *Model, k tea.KeyType) (tea.Model, tea.Cmd) { return m.Update(tea.KeyMsg{Type: k}) }

// run executes a key press and, if it produced a command, feeds the resulting
// message back into Update — the synchronous equivalent of the Bubble Tea loop.
func run(m *Model, msg tea.Msg) {
	_, cmd := m.Update(msg)
	drainCmd(m, cmd)
}

// pressDelete opens the delete-confirmation dialog and drains its batched
// git-status + change-summary fetches (see the Delete key handler in
// update.go) — plain run/drainCmd only executes the first of a tea.Batch's
// commands, leaving confirmGit/confirmSummary unresolved.
func pressDelete(m *Model) {
	_, cmd := m.Update(keyRune("d"))
	drainAll(m, cmd)
}

func TestNewSessionFormFlow(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	if m.mode != ModeNewForm {
		t.Fatalf("mode = %v", m.mode)
	}
	if v := m.View(); !strings.Contains(v, "New session") && !strings.Contains(v, "session name") {
		t.Fatalf("new form view missing form copy:\n%s", v)
	}

	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	press(m, tea.KeyLeft) // cursor movement in the name input, NOT the agent selector
	typeText(m, "X")      // lands before the final rune, proving the cursor moved
	if got := m.nameInput.Value(); got != "myfeaXt" {
		t.Fatalf("left arrow did not move the text cursor: name = %q", got)
	}
	m.nameInput.SetValue("myfeat")
	m.nameInput.CursorEnd()
	tabTo(t, m, newFormAgentFocus)
	press(m, tea.KeyRight) // claude -> codex
	if m.agentNames()[m.newFormAgentIdx] != "codex" {
		t.Fatalf("agent = %q", m.agentNames()[m.newFormAgentIdx])
	}
	press(m, tea.KeyLeft)     // back to claude
	press(m, tea.KeyShiftTab) // agent -> PR
	press(m, tea.KeyShiftTab) // PR -> ticket
	typeText(m, "https://t/1")
	press(m, tea.KeyShiftTab) // ticket -> base branch
	press(m, tea.KeyShiftTab) // -> branch again
	if m.newFormFocus != newFormBranchFocus {
		t.Fatalf("focus = %d", m.newFormFocus)
	}

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 {
		t.Fatalf("createCalls = %v", be.createCalls)
	}
	got := be.createCalls[0]
	if got.Project != "demo" || got.Name != "myfeat" || got.Agent != "claude" || got.Ticket != "https://t/1" {
		t.Fatalf("createCall = %+v", got)
	}
	if m.mode != ModeList || !strings.Contains(m.flash, "created myfeat") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

func TestNewSessionFormSendsFirstPrompt(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	tabTo(t, m, newFormPromptFocus)
	typeText(m, "do the thing")
	press(m, tea.KeyTab) // off the prompt, so Enter submits rather than adding a newline

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 {
		t.Fatalf("createCalls = %v", be.createCalls)
	}
	if got := be.createCalls[0]; got.Prompt != "do the thing" {
		t.Fatalf("request carried prompt %q", got.Prompt)
	}
	if be.createCalls[0].AutoSubmit {
		t.Fatalf("auto-submit should default to off: %+v", be.createCalls[0])
	}
}

// TestNewSessionFormAutoSubmitToggle guards the auto-submit checkbox: toggling
// it on with ←→ must flow through to StartFirstPrompt's autoSubmit arg and
// persist as the new sticky default (see
// TestNewSessionFormAutoSubmitDefaultsFromConfigAndOnlyPersistsOnChange), so
// reopening the form must seed the toggle back on from that new default.
func TestNewSessionFormAutoSubmitToggle(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	tabTo(t, m, newFormPromptFocus)
	typeText(m, "do the thing")
	tabTo(t, m, newFormAutoSubmitFocus)
	press(m, tea.KeyRight)
	if !m.newFormAutoSubmit {
		t.Fatal("←→ did not toggle auto-submit on")
	}

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 || !be.createCalls[0].AutoSubmit {
		t.Fatalf("createCalls = %+v, want AutoSubmit=true", be.createCalls)
	}
	if len(be.setAutoSubmitDefaultCalls) != 1 || !be.setAutoSubmitDefaultCalls[0] {
		t.Fatalf("setAutoSubmitDefaultCalls = %v, want [true] since the toggle changed from the form's default", be.setAutoSubmitDefaultCalls)
	}

	m.Update(keyRune("n")) // reopen
	if !m.newFormAutoSubmit {
		t.Fatal("reopened form did not seed auto-submit from the newly-persisted default")
	}
}

// TestNewSessionFormAutoSubmitDefaultsFromConfigAndOnlyPersistsOnChange
// guards the sticky-default behavior: the form seeds its toggle from
// cfg.AutoSubmitDefault (rather than always starting off), and submitting
// without changing the toggle must not re-persist the same value.
func TestNewSessionFormAutoSubmitDefaultsFromConfigAndOnlyPersistsOnChange(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.cfg.AutoSubmitDefault = true

	m.Update(keyRune("n"))
	if !m.newFormAutoSubmit {
		t.Fatal("form did not seed auto-submit from cfg.AutoSubmitDefault")
	}
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	tabTo(t, m, newFormPromptFocus)
	typeText(m, "do the thing")
	press(m, tea.KeyTab) // off the prompt, so Enter submits rather than adding a newline

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 || !be.createCalls[0].AutoSubmit {
		t.Fatalf("createCalls = %+v, want AutoSubmit=true", be.createCalls)
	}
	if len(be.setAutoSubmitDefaultCalls) != 0 {
		t.Fatalf("setAutoSubmitDefaultCalls = %v, want none since the toggle matched the existing default", be.setAutoSubmitDefaultCalls)
	}
}

// TestNewSessionFormPromptSupportsMultilineNavigation guards the prompt
// field's textarea behavior: both Enter and ctrl+j insert a newline while
// this field is focused — the form's global Enter-submits binding only
// applies to every other field — and, once a second line exists, up/down
// move the cursor between lines instead of leaving the field the way they
// do for every other row in the form.
//
// Enter (rather than ctrl+j) is the one a user actually reaches for, and
// terminals without the kitty keyboard protocol can't tell shift+enter apart
// from plain enter, so treating Enter as a global submit while this field is
// focused silently submitted the whole form instead of adding a line.
func TestNewSessionFormPromptSupportsMultilineNavigation(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	tabTo(t, m, newFormPromptFocus)

	typeText(m, "line one")
	press(m, tea.KeyEnter)
	typeText(m, "line two")
	if got := m.promptInput.Value(); got != "line one\nline two" {
		t.Fatalf("promptInput value = %q", got)
	}
	if m.mode != ModeNewForm {
		t.Fatalf("mode = %v, Enter in the prompt field must not submit the form", m.mode)
	}
	if len(be.createCalls) != 0 {
		t.Fatalf("createCalls = %v, Enter in the prompt field must not submit the form", be.createCalls)
	}

	press(m, tea.KeyCtrlJ)
	typeText(m, "line three")
	if got := m.promptInput.Value(); got != "line one\nline two\nline three" {
		t.Fatalf("promptInput value = %q", got)
	}

	press(m, tea.KeyUp)
	if m.newFormFocus != newFormPromptFocus {
		t.Fatalf("up arrow left the prompt field: focus = %d", m.newFormFocus)
	}
	press(m, tea.KeyDown)
	if m.newFormFocus != newFormPromptFocus {
		t.Fatalf("down arrow left the prompt field: focus = %d", m.newFormFocus)
	}

	// Every other field still cycles focus on up/down.
	tabTo(t, m, newFormTicketFocus)
	press(m, tea.KeyDown)
	if m.newFormFocus != newFormPRFocus {
		t.Fatalf("down arrow did not advance focus off the ticket field: focus = %d", m.newFormFocus)
	}
}

// TestNewSessionFormShowsHintWithoutFailingTheCreate guards the degraded-
// but-succeeded path: once the worktree and tmux session exist the session
// is real, so a follow-up step that didn't land (the PR tag, the first
// prompt) comes back as a hint on an otherwise successful create. The UI
// must show the new session and mention the hint, not report a failure.
// Which steps can degrade, and what they say, is the core's — see
// TestCreateSessionDegradesToHint in internal/app.
func TestNewSessionFormShowsHintWithoutFailingTheCreate(t *testing.T) {
	be := &fakeBackend{createHint: "couldn't set PR tag: tag boom"}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeList || !strings.Contains(m.flash, "created myfeat") {
		t.Fatalf("a hint must not be reported as a failed creation: mode=%v flash=%q", m.mode, m.flash)
	}
	if !strings.Contains(m.flash, "tag boom") {
		t.Fatalf("hint should still be surfaced: flash=%q", m.flash)
	}
	if len(m.sessions) != 1 {
		t.Fatalf("session list was not refreshed with the created session: %v", m.sessions)
	}
}

// TestNewSessionFormClearsPRAndPromptOnReopen guards against a PR or first-
// prompt value typed into one session's form silently carrying over and
// getting submitted the next time the form is opened.
func TestNewSessionFormClearsPRAndPromptOnReopen(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	typeText(m, "leftover prompt")
	tabTo(t, m, newFormPRFocus)
	typeText(m, "https://github.com/x/y/pull/2")
	press(m, tea.KeyEsc) // cancel without submitting

	m.Update(keyRune("n")) // reopen
	if v := m.prInput.Value(); v != "" {
		t.Fatalf("prInput carried over stale value %q into the reopened form", v)
	}
	if v := m.promptInput.Value(); v != "" {
		t.Fatalf("promptInput carried over stale value %q into the reopened form", v)
	}
}

func TestNewSessionFormAppendsTicketAndPRToFirstPrompt(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	tabTo(t, m, newFormPromptFocus)
	typeText(m, "do the thing")
	tabTo(t, m, newFormTicketFocus)
	typeText(m, "https://ticket.example/1")
	tabTo(t, m, newFormPRFocus)
	typeText(m, "https://github.com/x/y/pull/2")

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	// The form's job is to hand the core a complete request; composing the
	// prompt out of it (and attaching the PR tag) is the core's — see
	// TestFirstPromptComposition in internal/app.
	got := be.createCalls[0]
	if got.Prompt != "do the thing" || got.Ticket != "https://ticket.example/1" ||
		got.PR != "https://github.com/x/y/pull/2" {
		t.Fatalf("createCall = %+v", got)
	}
}

// Creates overlap: n reopens the form while an earlier create is still in
// flight, rather than refusing with "wait for it to finish". The reopened
// form is blank — the draft on disk is the in-flight create's prompt, not
// one left unsent.
func TestNewSessionCreatesOverlap(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.draftPath = filepath.Join(t.TempDir(), "draft.txt")

	m.Update(keyRune("n"))
	m.promptInput.SetValue("first task")
	tabTo(t, m, newFormNameFocus)
	typeText(m, "one")
	_, first := press(m, tea.KeyEnter)
	firstMsg := first() // the result isn't fed back: still in flight

	m.Update(keyRune("n"))
	if m.mode != ModeNewForm {
		t.Fatalf("n while a create is in flight: mode = %v, want the form (flash %q)", m.mode, m.flash)
	}
	if got := m.promptInput.Value(); got != "" {
		t.Fatalf("second form prefilled with the in-flight create's prompt %q", got)
	}
	tabTo(t, m, newFormNameFocus)
	typeText(m, "two")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 2 || be.createCalls[1].Name != "two" {
		t.Fatalf("createCalls = %+v, want a second create for two", be.createCalls)
	}

	m.Update(firstMsg)
	if len(m.creating) != 0 {
		t.Fatalf("creating = %q after both landed, want none", m.creating)
	}
}

// A create that fails while the next session's form is open must not
// clobber that form, and must not lose its own: n brings it back as it was
// submitted, error and all.
func TestNewSessionFailureWaitsForOpenForm(t *testing.T) {
	be := &fakeBackend{createErr: errors.New("boom")}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	m.promptInput.SetValue("first task")
	tabTo(t, m, newFormNameFocus)
	typeText(m, "one")
	_, first := press(m, tea.KeyEnter)
	failed := first()

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "two")
	m.Update(failed)
	if m.mode != ModeNewForm || m.nameInput.Value() != "two" {
		t.Fatalf("failure clobbered the open form: mode=%v name=%q", m.mode, m.nameInput.Value())
	}
	if m.flashKind != "error" || !strings.Contains(m.flash, "boom") {
		t.Fatalf("flash = %q (%s), want the failure named", m.flash, m.flashKind)
	}

	press(m, tea.KeyEsc)
	m.Update(keyRune("n"))
	if m.nameInput.Value() != "one" || m.promptInput.Value() != "first task" || !strings.Contains(m.newFormErr, "boom") {
		t.Fatalf("reopened form: name=%q prompt=%q err=%q, want the failed one back",
			m.nameInput.Value(), m.promptInput.Value(), m.newFormErr)
	}
	press(m, tea.KeyEsc)
	m.Update(keyRune("n"))
	if m.nameInput.Value() != "" || m.newFormErr != "" {
		t.Fatalf("failure reopened twice: name=%q err=%q", m.nameInput.Value(), m.newFormErr)
	}
}

// A create landing must clear only its own draft: by then the draft may be
// another form's prompt, left there by Esc.
func TestNewSessionCreatedKeepsAnotherFormsDraft(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.draftPath = filepath.Join(t.TempDir(), "draft.txt")

	m.Update(keyRune("n"))
	m.promptInput.SetValue("first task")
	tabTo(t, m, newFormNameFocus)
	_, first := press(m, tea.KeyEnter)
	created := first()

	m.Update(keyRune("n"))
	m.promptInput.SetValue("half-written second")
	press(m, tea.KeyEsc)
	m.Update(created)

	m.Update(keyRune("n"))
	if got := m.promptInput.Value(); got != "half-written second" {
		t.Fatalf("prompt = %q, want the cancelled form's draft kept", got)
	}
}

// An entirely blank form still submits: naming the session is the core's
// (a random session-<hex> when there's no branch or prompt to go on), so the
// form doesn't keep a second copy of a "name required" rule.
func TestNewSessionFormEmptySubmitCreates(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus) // off the prompt, where Enter is a newline
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 || be.createCalls[0].Name != "" || be.createCalls[0].Prompt != "" {
		t.Fatalf("createCalls = %+v, want one request with an empty name", be.createCalls)
	}
}

func TestNewSessionFormDefaultsToActiveProjectWithMultipleProjects(t *testing.T) {
	be := &fakeBackend{}
	m := newMultiProjectTestModel(be) // projects: alpha, beta; active = alpha
	m.Update(keyRune("n"))
	if m.projects[m.newFormProjIdx] != "alpha" {
		t.Fatalf("projIdx = %d, want alpha preselected", m.newFormProjIdx)
	}
	if m.newFormFocus != newFormProjFocus {
		t.Fatalf("focus = %d, want to start on the project selector", m.newFormFocus)
	}

	press(m, tea.KeyRight)
	if m.projects[m.newFormProjIdx] != "beta" {
		t.Fatalf("projIdx = %d, want beta after switching", m.newFormProjIdx)
	}
	tabTo(t, m, newFormNameFocus)
	typeText(m, "myfeat")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 || be.createCalls[0].Project != "beta" {
		t.Fatalf("createCalls = %v", be.createCalls)
	}
}

func TestNewSessionFormDefaultsProjectWithSingleProject(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be) // single project: demo
	m.Update(keyRune("n"))
	if m.newFormProjIdx != 0 {
		t.Fatalf("projIdx = %d, want 0 with a single project", m.newFormProjIdx)
	}
}

// A failed create keeps the form open with everything still typed in it —
// the first prompt is often long, and re-typing it is the real cost of a
// failure that's usually a one-character fix in the branch field.
func TestNewSessionCreateErrorKeepsForm(t *testing.T) {
	be := &fakeBackend{createErr: errors.New("boom")}
	m := newTestModel(be)
	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "x")
	m.promptInput.SetValue("a very long first prompt")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeNewForm {
		t.Fatalf("mode = %v, want the form to stay open", m.mode)
	}
	if !strings.Contains(m.newFormErr, "boom") {
		t.Fatalf("newFormErr = %q", m.newFormErr)
	}
	if m.nameInput.Value() != "x" || m.promptInput.Value() != "a very long first prompt" {
		t.Fatalf("inputs cleared: name=%q prompt=%q", m.nameInput.Value(), m.promptInput.Value())
	}
}

// The prompt survives every way off the form other than success: Esc, a
// failed create, the TUI quitting mid-create. Only a create that succeeds
// lets it go.
func TestNewSessionPromptDraftSurvivesUntilCreated(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.draftPath = filepath.Join(t.TempDir(), "draft.txt")

	m.Update(keyRune("n"))
	m.promptInput.SetValue("a very long first prompt")
	press(m, tea.KeyEsc)
	m.Update(keyRune("n"))
	if got := m.promptInput.Value(); got != "a very long first prompt" {
		t.Fatalf("after Esc and reopen, prompt = %q", got)
	}

	// A second model reading the same file stands in for a restarted TUI.
	be.createErr = errors.New("boom")
	tabTo(t, m, newFormNameFocus)
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	again := newTestModel(&fakeBackend{})
	again.draftPath = m.draftPath
	again.Update(keyRune("n"))
	if got := again.promptInput.Value(); got != "a very long first prompt" {
		t.Fatalf("after a failed create, a fresh TUI's prompt = %q", got)
	}

	be.createErr = nil
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 2 {
		t.Fatalf("createCalls = %+v", be.createCalls)
	}
	m.Update(keyRune("n"))
	if got := m.promptInput.Value(); got != "" {
		t.Fatalf("after a successful create, prompt = %q, want empty", got)
	}
}

// A blank name and branch with a prompt submits: the core names the session
// after the prompt.
func TestNewSessionBlankNameWithPromptSubmits(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus) // off the prompt, where Enter is a newline
	m.promptInput.SetValue("add dark mode")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 || be.createCalls[0].Name != "" || be.createCalls[0].Prompt != "add dark mode" {
		t.Fatalf("createCalls = %+v", be.createCalls)
	}
}

// The dangerous toggle is the project's to set, as on the macOS app: the
// form never shows it, and the request leaves it nil so the core applies the
// project's own setting.
func TestNewSessionDangerousIsTheProjects(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(keyRune("n"))
	if strings.Contains(m.View(), "dangerous:") {
		t.Fatalf("dangerous toggle shown:\n%s", m.View())
	}
	tabTo(t, m, newFormNameFocus)
	typeText(m, "a")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.createCalls) != 1 || be.createCalls[0].Dangerous != nil {
		t.Fatalf("createCalls = %+v, want Dangerous nil", be.createCalls)
	}
}

func TestNewSessionNoProjectsFlashesError(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{}}
	be := &fakeBackend{}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24
	m.mode = ModeList // New() opens the project form when no projects exist
	m.Update(keyRune("n"))
	if m.flashKind != "error" || !strings.Contains(m.flash, "no projects") {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}
}

func TestConfirmDeleteFlow(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)

	pressDelete(m)
	if m.mode != ModeConfirmDelete {
		t.Fatalf("mode = %v", m.mode)
	}
	if v := m.View(); !strings.Contains(strings.ToLower(v), "delete") {
		t.Fatalf("confirm view:\n%s", v)
	}

	// 'n' backs out without deleting
	m.Update(keyRune("n"))
	if m.mode != ModeList || len(be.deleteCalls) != 0 {
		t.Fatalf("mode=%v deletes=%v", m.mode, be.deleteCalls)
	}

	pressDelete(m)
	run(m, keyRune("y"))
	if len(be.deleteCalls) != 1 || be.deleteCalls[0] != "demo:a" {
		t.Fatalf("deleteCalls = %v", be.deleteCalls)
	}
	if !strings.Contains(m.flash, "deleted") {
		t.Fatalf("flash = %q", m.flash)
	}
}

// TestBusyBlocksDeleteConfirm guards against pressing delete while a new
// session create is still in flight (m.creating): opening ModeConfirmDelete
// mid-create would let the delete fire concurrently with the create.
func TestBusyBlocksDeleteConfirm(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)
	m.creating = []string{""}

	pressDelete(m)
	if m.mode != ModeList {
		t.Fatalf("delete opened confirm dialog while busy: mode = %v", m.mode)
	}
	if m.flashKind != "error" || !strings.Contains(m.flash, "still creating") {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}
}

// TestBusyBlocksKillAndArchive guards against killing or archiving a session
// while a new session create is still in flight (m.creating) — same race as
// TestBusyBlocksDeleteConfirm, for the two other mutating keys in the same
// switch.
func TestBusyBlocksKillAndArchive(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)
	m.creating = []string{""}

	_, cmd := m.Update(keyRune("x"))
	if cmd != nil {
		t.Fatalf("kill fired while busy")
	}
	if m.flashKind != "error" || !strings.Contains(m.flash, "still creating") {
		t.Fatalf("kill flash = %q (%s)", m.flash, m.flashKind)
	}

	m.flash, m.flashKind = "", ""
	_, cmd = m.Update(keyRune("a"))
	if cmd != nil {
		t.Fatalf("archive fired while busy")
	}
	if m.flashKind != "error" || !strings.Contains(m.flash, "still creating") {
		t.Fatalf("archive flash = %q (%s)", m.flash, m.flashKind)
	}
}

// TestDeleteCursorSurvivesTmuxAliveRaceInBetween is the regression test for
// the reported "delete moves selection past the item right below it" bug:
// killing the deleted session's tmux pane can flip some unrelated session's
// tmux-alive state and resort the list before SessionDeletedMsg itself
// arrives — recomputing "the neighbor" only once that message lands would
// inherit that resort instead of the order the user actually saw when they
// pressed y, landing on the wrong row (here, one row further than expected).
func TestDeleteCursorSurvivesTmuxAliveRaceInBetween(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "a", Project: "demo", Name: "a"},
		{ID: "b", Project: "demo", Name: "b"},
		{ID: "c", Project: "demo", Name: "c"},
		{ID: "d", Project: "demo", Name: "d"},
	}}
	m := newTestModel(be)
	m.cursor = 1 // b selected

	pressDelete(m)
	_, cmd := m.Update(keyRune("y"))
	if cmd == nil {
		t.Fatal("expected a delete command")
	}

	// An intervening snapshot lands before the delete's own message: c's
	// tmux pane happens to end right as b's does, resorting the list (and,
	// under the old cursor-index fallback, shifting where "next" would land)
	// before SessionDeletedMsg is even processed.
	putView(m, "c", sessionview.View{State: watcher.Working})

	msg := cmd()
	m.Update(msg)

	if m.cursor < 0 || m.cursor >= len(m.sessions) {
		t.Fatalf("cursor out of range: %d (sessions=%v)", m.cursor, m.sessions)
	}
	if got := m.sessions[m.cursor].ID; got != "c" {
		t.Fatalf("selected session after delete = %q, want %q (b's neighbor when confirmed)", got, "c")
	}
}

// TestConfirmDeleteShowsChangeSummary guards the delete dialog's warning
// line surfacing actual counts (files changed, commits unpushed) once the
// on-demand fetch resolves, rather than just the generic
// "uncommitted changes, unpushed commits" wording.
func TestConfirmDeleteShowsChangeSummary(t *testing.T) {
	be := &fakeBackend{
		sessions:       []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}},
		worktreeStatus: map[string]gitStatusInfo{"demo:a": {dirty: true, unpushed: true, ok: true}},
		changeSummary:  map[string]changeSummary{"demo:a": {filesChanged: 3, unpushedCommits: 2, ok: true}},
	}
	m := newTestModel(be)

	pressDelete(m)
	if len(be.changeSummaryCalls) != 1 || be.changeSummaryCalls[0] != "demo:a" {
		t.Fatalf("expected one ChangeSummary call for demo:a, got %v", be.changeSummaryCalls)
	}
	v := m.View()
	if !strings.Contains(v, "3 files changed") || !strings.Contains(v, "2 commits unpushed") {
		t.Fatalf("confirm view missing change summary:\n%s", v)
	}
}

// TestConfirmDeleteOpensInstantlyThenUpdatesFromLiveCheck guards the whole
// point of caching: the dialog must render immediately on whatever's already
// in m.gitStatus (even nothing), not block on a fresh check — but it also
// kicks off that check in the background, shows a "checking" note while it's
// in flight, and updates the warning for real once it resolves. y is ignored
// until then, since acting on stale/missing info would defeat the point of
// checking at all.
//
// The check is ChangeSummary, which is local git only. WorktreeStatus also
// runs a `git fetch` (2-4s measured on real worktrees) the dialog spent
// waiting on, and must not be called here.
func TestConfirmDeleteOpensInstantlyThenUpdatesFromLiveCheck(t *testing.T) {
	be := &fakeBackend{
		sessions:      []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}},
		changeSummary: map[string]changeSummary{"demo:a": {filesChanged: 1, unpushedCommits: 1, ok: true}},
	}
	m := newTestModel(be)
	// Stale/absent cache on open: the dialog must not show a warning yet
	// (nothing cached), only the "checking" note, and must not have called
	// the backend synchronously.
	_, cmd := m.Update(keyRune("d"))
	if len(be.changeSummaryCalls) != 0 {
		t.Fatalf("opening the delete dialog must not check git synchronously (it would pause the dialog), got calls = %v", be.changeSummaryCalls)
	}
	if v := m.View(); strings.Contains(v, "uncommitted changes") || !strings.Contains(v, "checking") {
		t.Fatalf("confirm view before the check resolves:\n%s", v)
	}
	// y must not act on the not-yet-resolved check.
	m.Update(keyRune("y"))
	if len(be.deleteCalls) != 0 || m.mode != ModeConfirmDelete {
		t.Fatalf("y while checking: deleteCalls=%v mode=%v, want no-op", be.deleteCalls, m.mode)
	}

	// The background check resolves.
	drainAll(m, cmd)
	if len(be.worktreeStatusCalls) != 0 {
		t.Fatalf("the delete dialog must not call WorktreeStatus (it fetches), got %v", be.worktreeStatusCalls)
	}
	if v := m.View(); !strings.Contains(v, "1 file changed") || !strings.Contains(v, "1 commit unpushed") || strings.Contains(v, "checking") {
		t.Fatalf("confirm view after the check resolves:\n%s", v)
	}

	// First y only acknowledges the now-resolved warning — no delete yet.
	m.Update(keyRune("y"))
	if len(be.deleteCalls) != 0 || m.mode != ModeConfirmDelete {
		t.Fatalf("first y: deleteCalls=%v mode=%v, want no delete yet", be.deleteCalls, m.mode)
	}

	// Second y actually deletes.
	run(m, keyRune("y"))
	if len(be.deleteCalls) != 1 || be.deleteCalls[0] != "demo:a" {
		t.Fatalf("deleteCalls = %v", be.deleteCalls)
	}
}

// drainAll recursively runs cmd, feeding each resulting message back into
// Update — including unwrapping tea.BatchMsg, which plain drainCmd/run leave
// unexecuted (tea.Batch's Cmd yields a BatchMsg of further Cmds, not a final
// message). Only safe when the model's statusCh is already closed: otherwise
// the listenStatus cmd bundled into StatusTickMsg's batch blocks forever on
// an empty, open channel.
func drainAll(m *Model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if msg == nil {
		return
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			drainAll(m, c)
		}
		return
	}
	_, next := m.Update(msg)
	drainAll(m, next)
}

func TestConfirmDeleteErrorFlashes(t *testing.T) {
	be := &fakeBackend{
		sessions:  []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}},
		deleteErr: errors.New("worktree busy"),
	}
	m := newTestModel(be)
	pressDelete(m)
	run(m, keyRune("y"))
	if m.flashKind != "error" || !strings.Contains(m.flash, "worktree busy") {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}
}

func TestTagFormFlow(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", Project: "demo", Name: "a", Ticket: "old-ticket", PR: "old-pr"},
	}}
	m := newTestModel(be)
	putView(m, "demo:a", sessionview.View{Prompt: "old agent prompt"})

	m.Update(keyRune("t"))
	if m.mode != ModeTagForm {
		t.Fatalf("mode = %v", m.mode)
	}
	if m.tagForm.inputs[0].Value() != "old-ticket" || m.tagForm.inputs[1].Value() != "old-pr" {
		t.Fatalf("tag form not prefilled: %q %q", m.tagForm.inputs[0].Value(), m.tagForm.inputs[1].Value())
	}
	if v := m.View(); !strings.Contains(strings.ToLower(v), "ticket") {
		t.Fatalf("tag view:\n%s", v)
	}

	m.tagForm.inputs[0].SetValue("https://t/9")
	press(m, tea.KeyTab) // -> PR field
	if m.tagForm.focus != 1 {
		t.Fatalf("focus = %d", m.tagForm.focus)
	}
	m.tagForm.inputs[1].SetValue("https://pr/9")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.tagCalls) != 1 || be.tagCalls[0] != (tagCall{"demo:a", "https://t/9", "https://pr/9"}) {
		t.Fatalf("tagCalls = %v", be.tagCalls)
	}
	if m.mode != ModeList || !strings.Contains(m.flash, "tagged") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}

	// esc cancels
	m.Update(keyRune("t"))
	press(m, tea.KeyEsc)
	if m.mode != ModeList {
		t.Fatalf("mode = %v", m.mode)
	}
}

func TestNewProjectFlow(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(slashKey())
	m.Update(keyRune("n"))
	if m.mode != ModeNewProject {
		t.Fatalf("mode = %v", m.mode)
	}
	if v := m.View(); !strings.Contains(strings.ToLower(v), "repo") {
		t.Fatalf("project form view:\n%s", v)
	}

	m.projForm.inputs[0].SetValue("newproj")
	m.projForm.inputs[1].SetValue("/tmp/newproj")
	m.projForm.inputs[2].SetValue("") // base defaults to main
	m.projForm.inputs[3].SetValue("me")

	// walk focus to the worktree toggle
	m.projForm.focus = projFormInputCount + 2
	press(m, tea.KeyLeft) // toggle no-worktree on
	if !m.projForm.noWorktree {
		t.Fatal("noWorktree not toggled")
	}
	if v := m.View(); v == "" {
		t.Fatal("empty view with selector focused")
	}

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.addProjectCalls) != 1 {
		t.Fatalf("addProjectCalls = %v", be.addProjectCalls)
	}
	got := be.addProjectCalls[0]
	// BaseBranch is left empty: the form doesn't default it, the core does
	// (validateProjectLocked in internal/app), so every front end gets the
	// same answer instead of each carrying the literal.
	want := config.Project{Repo: "/tmp/newproj", BranchPrefix: "me", NoWorktree: true}
	if got.name != "newproj" || !reflect.DeepEqual(got.p, want) {
		t.Fatalf("call = %+v", got)
	}
	if m.mode != ModeProjectPicker || !strings.Contains(m.flash, "added project newproj") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

// TestNewProjectEmojiSelectorDefaultsToAutoAndCycles guards the emoji
// picker's index<->value mapping: index 0 ("auto") must store an empty
// Emoji so callers fall back to the deterministic pick, and cycling right
// must select the next palette glyph.
func TestNewProjectEmojiSelectorDefaultsToAutoAndCycles(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("n"))
	m.projForm.inputs[0].SetValue("newproj")
	m.projForm.inputs[1].SetValue("/tmp/newproj")

	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if got := be.addProjectCalls[0].p.Emoji; got != "" {
		t.Fatalf("default emoji = %q, want empty (auto)", got)
	}

	be.addProjectCalls = nil
	m.mode = ModeList
	m.Update(slashKey())
	m.Update(keyRune("n"))
	m.projForm.inputs[0].SetValue("newproj2")
	m.projForm.inputs[1].SetValue("/tmp/newproj2")
	m.projForm.focus = projFormInputCount
	press(m, tea.KeyRight) // cycle off "auto" to the first palette glyph
	if m.projForm.emojiIdx != 1 {
		t.Fatalf("emojiIdx = %d, want 1", m.projForm.emojiIdx)
	}
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	want := projectEmojiChoices[1]
	if got := be.addProjectCalls[0].p.Emoji; got != want {
		t.Fatalf("emoji = %q, want %q", got, want)
	}
}

func TestEditSessionFlow(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", Project: "demo", Name: "a", Agent: "codex"},
	}}
	m := newTestModel(be)

	m.Update(keyRune("e"))
	if m.mode != ModeEditSession {
		t.Fatalf("mode = %v", m.mode)
	}
	if got := m.agentNames()[m.sessionForm.agentIdx]; got != "codex" {
		t.Fatalf("prefilled agent = %q", got)
	}
	if view := m.View(); !strings.Contains(view, "Edit session") ||
		!strings.Contains(view, "demo") || !strings.Contains(view, "a") {
		t.Fatalf("edit session view:\n%s", view)
	}

	press(m, tea.KeyTab)   // name -> agent
	press(m, tea.KeyTab)   // agent -> dangerous
	press(m, tea.KeyRight) // dangerous off -> on
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.renameCalls) != 1 || be.renameCalls[0] != (renameCall{"demo:a", "a"}) {
		t.Fatalf("renameCalls = %v", be.renameCalls)
	}
	if len(be.sessionAgentCalls) != 1 ||
		be.sessionAgentCalls[0] != (sessionAgentCall{"demo:a", "codex", true}) {
		t.Fatalf("sessionAgentCalls = %v", be.sessionAgentCalls)
	}
	if m.mode != ModeList || !strings.Contains(m.flash, "updated session a") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

// TestEditSessionFlowRenames covers the name field itself: typing a new name
// and saving must call RenameSession with the edited value, keeping the live
// tmux session's name aligned with what's shown on screen.
func TestEditSessionFlowRenames(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", Project: "demo", Name: "a", Agent: "codex"},
	}}
	m := newTestModel(be)

	m.Update(keyRune("e"))
	if m.sessionForm.focus != sessionFormNameFocus {
		t.Fatalf("initial focus = %d, want sessionFormNameFocus", m.sessionForm.focus)
	}
	for _, r := range "bb" {
		run(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	run(m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(be.renameCalls) != 1 || be.renameCalls[0] != (renameCall{"demo:a", "abb"}) {
		t.Fatalf("renameCalls = %v", be.renameCalls)
	}
	if m.mode != ModeList || !strings.Contains(m.flash, "updated session abb") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

func TestEditSessionSetsProtected(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", Project: "demo", Name: "a", Agent: "claude"},
	}}
	m := newTestModel(be)
	m.Update(keyRune("e"))
	press(m, tea.KeyShiftTab) // wraps from name to protected
	if m.sessionForm.focus != sessionFormProtectedFocus {
		t.Fatalf("focus = %d", m.sessionForm.focus)
	}
	press(m, tea.KeyRight)
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !be.sessions[0].Protected {
		t.Fatal("session not protected after save")
	}
}

func TestEditSessionCancelAndError(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", Project: "demo", Name: "a", Agent: "claude"},
	}}
	m := newTestModel(be)
	m.Update(keyRune("e"))
	press(m, tea.KeyEsc)
	if m.mode != ModeList || len(be.sessionAgentCalls) != 0 {
		t.Fatalf("mode=%v calls=%v", m.mode, be.sessionAgentCalls)
	}

	be.sessionAgentErr = errors.New("disk full")
	m.Update(keyRune("e"))
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeEditSession || !strings.Contains(m.sessionForm.err, "disk full") {
		t.Fatalf("mode=%v err=%q", m.mode, m.sessionForm.err)
	}
}

func TestEditProjectFlow(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{
		"demo": {
			Kind: "git", Repo: "/tmp/demo", BaseBranch: "main",
			BranchPrefix: "old",
		},
	}}
	be := &fakeBackend{}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 100, 32

	m.Update(slashKey())
	m.Update(keyRune("e"))
	if m.mode != ModeEditProject {
		t.Fatalf("mode = %v", m.mode)
	}
	if m.projForm.inputs[1].Value() != "/tmp/demo" ||
		m.projForm.inputs[2].Value() != "main" ||
		m.projForm.inputs[3].Value() != "old" {
		t.Fatalf("project form = %+v", m.projForm)
	}
	if view := m.View(); !strings.Contains(view, "Edit project") ||
		!strings.Contains(view, "demo") {
		t.Fatalf("edit project view:\n%s", view)
	}

	m.projForm.inputs[1].SetValue("/tmp/renamed")
	m.projForm.inputs[2].SetValue("trunk")
	m.projForm.inputs[3].SetValue("alan")
	m.projForm.noWorktree = true
	run(m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(be.updateProjectCalls) != 1 {
		t.Fatalf("updateProjectCalls = %v", be.updateProjectCalls)
	}
	got := be.updateProjectCalls[0]
	if got.name != "demo" || got.p.Kind != "git" || got.p.Repo != "/tmp/renamed" ||
		got.p.BaseBranch != "trunk" || got.p.BranchPrefix != "alan" ||
		!got.p.NoWorktree {
		t.Fatalf("call = %+v", got)
	}
	if m.mode != ModeProjectPicker || !strings.Contains(m.flash, "updated project demo") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

// TestEditProjectArrowsMoveTextCursor guards against the edit-project form's
// left/right arrows being swallowed by the emoji/agent selector logic when
// focus is actually on a text field — they must move the cursor within the
// field, like they do on the new-project form.
func TestEditProjectArrowsMoveTextCursor(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{
		"demo": {Kind: "git", Repo: "/tmp/demo", BaseBranch: "main"},
	}}
	be := &fakeBackend{}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 100, 32

	m.Update(slashKey())
	m.Update(keyRune("e"))
	if m.mode != ModeEditProject {
		t.Fatalf("mode = %v", m.mode)
	}
	m.projForm.focus = 1 // repo text field
	m.projForm.inputs[1].SetValue("/tmp/demo")
	m.projForm.inputs[1].CursorEnd()

	press(m, tea.KeyLeft)
	if got := m.projForm.inputs[1].Position(); got != len("/tmp/demo")-1 {
		t.Fatalf("cursor position after left = %d, want %d", got, len("/tmp/demo")-1)
	}
}

func TestEditProjectCancelAndError(t *testing.T) {
	be := &fakeBackend{updateProjectErr: errors.New("not a git repo")}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("e"))
	press(m, tea.KeyEsc)
	if m.mode != ModeProjectPicker || len(be.updateProjectCalls) != 0 {
		t.Fatalf("mode=%v calls=%v", m.mode, be.updateProjectCalls)
	}

	m.Update(keyRune("e")) // still in the picker after the cancel above
	m.Update(tea.WindowSizeMsg{Width: 50, Height: 12})
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeEditProject || !strings.Contains(m.projForm.err, "not a git repo") {
		t.Fatalf("mode=%v err=%q", m.mode, m.projForm.err)
	}
	if view := m.View(); !strings.Contains(view, "not a git repo") {
		t.Fatalf("keyboard-sized project editor hides save error:\n%s", view)
	}
}

func TestEditPlainProjectShowsNoBranchRows(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{
		"notes": {Kind: "plain", Repo: "/tmp/notes"},
	}}
	be := &fakeBackend{}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24

	m.Update(slashKey())
	m.Update(keyRune("e"))
	view := m.View()
	for _, hidden := range []string{"base branch:", "branch prefix:", "worktrees:"} {
		if strings.Contains(view, hidden) {
			t.Fatalf("plain project editor contains %q:\n%s", hidden, view)
		}
	}
	press(m, tea.KeyTab) // repo -> dangerous: no branch rows in between
	if m.projForm.focus != projFormInputCount+1 {
		t.Fatalf("focus = %d, want dangerous toggle", m.projForm.focus)
	}
	press(m, tea.KeyRight)
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.updateProjectCalls) != 1 {
		t.Fatalf("updateProjectCalls = %v", be.updateProjectCalls)
	}
	got := be.updateProjectCalls[0].p
	if got.Kind != "plain" || got.Repo != "/tmp/notes" || !got.Dangerous {
		t.Fatalf("project = %+v", got)
	}
}

// TestEditProjectPreservesOutOfPaletteEmoji guards against a project whose
// Emoji isn't one of projectEmojiPalette's glyphs (e.g. hand-edited into the
// TOML config) getting silently reset to "" (auto) just by saving the edit
// form after touching an unrelated field.
func TestEditProjectPreservesOutOfPaletteEmoji(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{
		"notes": {Kind: "git", Repo: "/tmp/notes", BaseBranch: "main", Emoji: "😀"},
	}}
	be := &fakeBackend{}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24

	m.Update(slashKey())
	m.Update(keyRune("e"))
	m.projForm.inputs[1].SetValue("/tmp/notes2") // touch an unrelated field
	run(m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(be.updateProjectCalls) != 1 {
		t.Fatalf("updateProjectCalls = %v", be.updateProjectCalls)
	}
	if got := be.updateProjectCalls[0].p.Emoji; got != "😀" {
		t.Fatalf("emoji = %q, want unchanged 😀", got)
	}
}

func TestNewProjectTabCyclesFocus(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("n"))
	order := newProjectFocuses
	if m.projForm.focus != order[0] || !m.projForm.inputs[order[0]].Focused() {
		t.Fatalf("form opened on focus %d, want %d (repo) with its input focused", m.projForm.focus, order[0])
	}
	for i := 1; i < len(order); i++ {
		press(m, tea.KeyTab)
		if m.projForm.focus != order[i] {
			t.Fatalf("after %d tabs focus = %d, want %d", i, m.projForm.focus, order[i])
		}
	}
	press(m, tea.KeyTab) // wraps
	if m.projForm.focus != order[0] {
		t.Fatalf("focus = %d", m.projForm.focus)
	}
	press(m, tea.KeyShiftTab)
	if m.projForm.focus != order[len(order)-1] {
		t.Fatalf("focus = %d", m.projForm.focus)
	}
	press(m, tea.KeyEsc)
	if m.mode != ModeProjectPicker {
		t.Fatalf("mode = %v", m.mode)
	}
}

func TestNewProjectNotGitRepoOffersInit(t *testing.T) {
	be := &fakeBackend{addProjectErr: gitwt.ErrNotGitRepo}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("n"))
	m.projForm.inputs[0].SetValue("newproj")
	m.projForm.inputs[1].SetValue("/tmp/newproj")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeProjectInitChoice {
		t.Fatalf("mode = %v", m.mode)
	}
	if v := m.View(); !strings.Contains(v, "not a git repo") && !strings.Contains(strings.ToLower(v), "init") {
		t.Fatalf("init choice view:\n%s", v)
	}

	// 'i' initializes a git repo there
	run(m, keyRune("i"))
	if len(be.initProjectCalls) != 1 || be.initProjectCalls[0].name != "newproj" {
		t.Fatalf("initProjectCalls = %v", be.initProjectCalls)
	}
	if m.mode != ModeProjectPicker || !strings.Contains(m.flash, "initialized git repo") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

func TestProjectInitChoicePlainAndBack(t *testing.T) {
	be := &fakeBackend{addProjectErr: gitwt.ErrNotGitRepo}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("n"))
	m.projForm.inputs[0].SetValue("plainy")
	m.projForm.inputs[1].SetValue("/tmp/plainy")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})

	// 'b' goes back to the form
	m.Update(keyRune("b"))
	if m.mode != ModeNewProject {
		t.Fatalf("mode = %v", m.mode)
	}

	run(m, tea.KeyMsg{Type: tea.KeyEnter}) // re-trigger init choice
	if m.mode != ModeProjectInitChoice {
		t.Fatalf("mode = %v", m.mode)
	}
	run(m, keyRune("s")) // keep as plain folder
	if len(be.plainCalls) != 1 || be.plainCalls[0].name != "plainy" {
		t.Fatalf("plainCalls = %v", be.plainCalls)
	}
	if m.mode != ModeProjectPicker || !strings.Contains(m.flash, "plain") {
		t.Fatalf("mode=%v flash=%q", m.mode, m.flash)
	}
}

func TestProjectInitChoiceInitErrorReturnsToForm(t *testing.T) {
	be := &fakeBackend{addProjectErr: gitwt.ErrNotGitRepo, initProjectErr: errors.New("mkdir denied")}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("n"))
	m.projForm.inputs[0].SetValue("p")
	m.projForm.inputs[1].SetValue("/tmp/p")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	run(m, keyRune("i"))
	if m.mode != ModeNewProject || !strings.Contains(m.projForm.err, "mkdir denied") {
		t.Fatalf("mode=%v err=%q", m.mode, m.projForm.err)
	}
}

func TestNewProjectPlainAddError(t *testing.T) {
	be := &fakeBackend{addProjectErr: errors.New("name taken")}
	m := newTestModel(be)
	m.Update(slashKey())
	m.Update(keyRune("n"))
	m.projForm.inputs[0].SetValue("dup")
	m.projForm.inputs[1].SetValue("/tmp/dup")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeNewProject || !strings.Contains(m.projForm.err, "name taken") {
		t.Fatalf("mode=%v err=%q", m.mode, m.projForm.err)
	}
	if v := m.View(); !strings.Contains(v, "name taken") {
		t.Fatalf("form error not rendered:\n%s", v)
	}
}

// Removing a project is a project-picker action ("/" then "d") — the main
// list's old "D" shortcut is gone, "D" is the diff tool now.
func openPickerDelete(m *Model) { m.Update(keyRune("/")); m.Update(keyRune("d")) }

func TestConfirmDeleteProjectFlow(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	openPickerDelete(m)
	if m.mode != ModeConfirmDeleteProject {
		t.Fatalf("mode = %v", m.mode)
	}
	if v := m.View(); !strings.Contains(strings.ToLower(v), "remove") && !strings.Contains(strings.ToLower(v), "delete") {
		t.Fatalf("confirm project view:\n%s", v)
	}

	m.Update(keyRune("n"))
	if m.mode != ModeProjectPicker || len(be.removeProjectCalls) != 0 {
		t.Fatalf("mode=%v calls=%v", m.mode, be.removeProjectCalls)
	}

	m.Update(keyRune("d"))
	run(m, keyRune("y"))
	if len(be.removeProjectCalls) != 1 || be.removeProjectCalls[0] != "demo" {
		t.Fatalf("removeProjectCalls = %v", be.removeProjectCalls)
	}
	if !strings.Contains(m.flash, "removed project demo") {
		t.Fatalf("flash = %q", m.flash)
	}
}

func TestConfirmDeleteProjectErrorFlashes(t *testing.T) {
	be := &fakeBackend{removeProjectErr: errors.New("has active sessions")}
	m := newTestModel(be)
	openPickerDelete(m)
	run(m, keyRune("y"))
	if m.flashKind != "error" || !strings.Contains(m.flash, "active sessions") {
		t.Fatalf("mode=%v flash=%q (%s)", m.mode, m.flash, m.flashKind)
	}
}

func TestDeleteProjectWithSessionsIsBlocked(t *testing.T) {
	for _, archived := range []bool{false, true} {
		be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a", Archived: archived}}}
		m := newTestModel(be)
		openPickerDelete(m)
		if m.mode != ModeProjectPicker || m.flashKind != "error" || !strings.Contains(m.flash, "delete them first") {
			t.Fatalf("archived=%v mode=%v flash=%q (%s)", archived, m.mode, m.flash, m.flashKind)
		}
		if len(be.removeProjectCalls) != 0 {
			t.Fatalf("archived=%v removeProjectCalls = %v", archived, be.removeProjectCalls)
		}
	}
}

func TestOpenSessionFlow(t *testing.T) {
	be := &fakeBackend{
		sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}},
		openHint: "run: tmux attach -t moomux-a",
	}
	m := newTestModel(be)
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(be.openCalls) != 1 || be.openCalls[0] != "demo:a" {
		t.Fatalf("openCalls = %v", be.openCalls)
	}
	if !strings.Contains(m.flash, "opened demo:a") || !strings.Contains(m.flash, "tmux attach") {
		t.Fatalf("flash = %q", m.flash)
	}

	be.openErr = errors.New("no terminal")
	run(m, keyRune("o"))
	if m.flashKind != "error" || !strings.Contains(m.flash, "no terminal") {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}
}

func TestKillTmuxFlow(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)
	run(m, keyRune("x"))
	if len(be.killCalls) != 1 || be.killCalls[0] != "demo:a" {
		t.Fatalf("killCalls = %v", be.killCalls)
	}
	if !strings.Contains(m.flash, "parked") {
		t.Fatalf("flash = %q", m.flash)
	}
}

func TestDiffToolFlow(t *testing.T) {
	// A stand-in "diff tool" that records the directory it was handed.
	wt := t.TempDir()
	out := filepath.Join(t.TempDir(), "arg")
	script := filepath.Join(t.TempDir(), "tool.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf %s \"$1\" > "+out+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a", WorktreePath: wt}}}
	m := newTestModel(be)

	// Unconfigured: the shortcut says so instead of launching anything.
	run(m, keyRune("D"))
	if !strings.Contains(m.flash, "no diff tool configured") {
		t.Fatalf("flash = %q", m.flash)
	}

	m.client.DiffTool = "/bin/sh " + script
	run(m, keyRune("D"))
	if !strings.Contains(m.flash, "diff tool launched") {
		t.Fatalf("flash = %q", m.flash)
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if b, err := os.ReadFile(out); err == nil {
			got = b
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if string(got) != wt {
		t.Fatalf("diff tool got %q, want worktree %q", got, wt)
	}
}

func TestArchiveFlow(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", Project: "demo", Name: "a"},
		{ID: "demo:b", Project: "demo", Name: "b", Archived: true},
	}}
	m := newTestModel(be)

	run(m, keyRune("a"))
	if len(be.archiveCalls) != 1 || be.archiveCalls[0] != (archiveCall{"demo:a", true}) {
		t.Fatalf("archiveCalls = %v", be.archiveCalls)
	}
	if !strings.Contains(m.flash, "archived") {
		t.Fatalf("flash = %q", m.flash)
	}

	// 'A' switches to the archived view; 'a' there restores
	m.Update(keyRune("A"))
	if !m.showArchived || len(m.sessions) != 2 {
		t.Fatalf("showArchived=%v sessions=%v", m.showArchived, m.sessions)
	}
	run(m, keyRune("a"))
	if got := be.archiveCalls[len(be.archiveCalls)-1]; got.archived {
		t.Fatalf("expected restore, got %+v", got)
	}
	if !strings.Contains(m.flash, "restored") {
		t.Fatalf("flash = %q", m.flash)
	}
}

func TestArchiveErrorFlashes(t *testing.T) {
	be := &fakeBackend{
		sessions:   []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}},
		archiveErr: errors.New("disk full"),
	}
	m := newTestModel(be)
	run(m, keyRune("a"))
	if m.flashKind != "error" || !strings.Contains(m.flash, "disk full") {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}
}

func TestNavigationAndProjectSwitching(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{
		"alpha": {Repo: "/tmp/alpha"},
		"beta":  {Repo: "/tmp/beta"},
	}}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "alpha:a", Project: "alpha", Name: "a"},
		{ID: "alpha:b", Project: "alpha", Name: "b"},
		{ID: "beta:c", Project: "beta", Name: "c"},
	}}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24
	m.mode = ModeList

	m.Update(keyRune("j"))
	if m.cursor != 1 {
		t.Fatalf("cursor = %d", m.cursor)
	}
	m.Update(keyRune("j")) // wraps
	if m.cursor != 0 {
		t.Fatalf("cursor = %d", m.cursor)
	}
	m.Update(keyRune("k")) // wraps back
	if m.cursor != 1 {
		t.Fatalf("cursor = %d", m.cursor)
	}

	press(m, tea.KeyTab)
	if m.projects[m.activeProj] != "beta" || len(m.sessions) != 1 {
		t.Fatalf("proj=%q sessions=%v", m.projects[m.activeProj], m.sessions)
	}
	press(m, tea.KeyShiftTab)
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("proj=%q", m.projects[m.activeProj])
	}
}

// Cycling skips over projects with no sessions at all, so a repo with many
// freshly-added-but-unused projects doesn't require tabbing through each one.
func TestProjectCyclingSkipsEmptyProjects(t *testing.T) {
	cfg := &config.Config{
		Projects: map[string]config.Project{
			"alpha": {Repo: "/tmp/alpha"},
			"empty": {Repo: "/tmp/empty"},
			"beta":  {Repo: "/tmp/beta"},
		},
		Order: []string{"alpha", "empty", "beta"},
	}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "alpha:a", Project: "alpha", Name: "a"},
		{ID: "beta:c", Project: "beta", Name: "c"},
	}}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24
	m.mode = ModeList

	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("start proj=%q", m.projects[m.activeProj])
	}
	press(m, tea.KeyTab)
	if m.projects[m.activeProj] != "beta" {
		t.Fatalf("after tab: proj=%q, want beta (empty skipped)", m.projects[m.activeProj])
	}
	press(m, tea.KeyShiftTab)
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("after shift+tab: proj=%q, want alpha (empty skipped)", m.projects[m.activeProj])
	}

	// "}" / "{" step one at a time and do land on the empty project — the
	// only way to reach it now that Tab/]/[ skip past it.
	m.Update(keyRune("}"))
	if m.projects[m.activeProj] != "empty" || len(m.sessions) != 0 {
		t.Fatalf("after }}: proj=%q sessions=%v, want empty with no sessions", m.projects[m.activeProj], m.sessions)
	}
	m.Update(keyRune("{"))
	if m.projects[m.activeProj] != "alpha" || len(m.sessions) != 1 || m.sessions[0].ID != "alpha:a" {
		t.Fatalf("after {{: proj=%q sessions=%v, want alpha with its session", m.projects[m.activeProj], m.sessions)
	}
}

// When the active project is the only one with sessions, Tab/shift+tab must
// stay put rather than hopping to an empty neighbor — there's nothing to
// cycle to.
func TestProjectCyclingStaysWhenOnlyActiveHasSessions(t *testing.T) {
	cfg := &config.Config{
		Projects: map[string]config.Project{
			"alpha": {Repo: "/tmp/alpha"},
			"empty": {Repo: "/tmp/empty"},
		},
		Order: []string{"alpha", "empty"},
	}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "alpha:a", Project: "alpha", Name: "a"},
	}}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24

	press(m, tea.KeyTab)
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("after tab: proj=%q, want alpha (only project with sessions)", m.projects[m.activeProj])
	}
	press(m, tea.KeyShiftTab)
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("after shift+tab: proj=%q, want alpha (only project with sessions)", m.projects[m.activeProj])
	}
}

// A project whose only sessions are archived must count as empty while
// viewing the active (non-archived) list, so cycling skips past it instead
// of landing on a screen that renders "no sessions".
func TestProjectCyclingSkipsProjectsWithOnlyArchivedSessions(t *testing.T) {
	cfg := &config.Config{
		Projects: map[string]config.Project{
			"alpha":         {Repo: "/tmp/alpha"},
			"archived-only": {Repo: "/tmp/archived-only"},
			"beta":          {Repo: "/tmp/beta"},
		},
		Order: []string{"alpha", "archived-only", "beta"},
	}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "alpha:a", Project: "alpha", Name: "a"},
		{ID: "archived-only:z", Project: "archived-only", Name: "z", Archived: true},
		{ID: "beta:c", Project: "beta", Name: "c"},
	}}
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24
	m.mode = ModeList

	press(m, tea.KeyTab)
	if m.projects[m.activeProj] != "beta" || len(m.sessions) != 1 {
		t.Fatalf("after tab: proj=%q sessions=%v, want beta (archived-only skipped)", m.projects[m.activeProj], m.sessions)
	}
	press(m, tea.KeyShiftTab)
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("after shift+tab: proj=%q, want alpha (archived-only skipped)", m.projects[m.activeProj])
	}
}

// Mobile/remote terminals often can't send shift+arrow or shift+tab as a single
// keypress, so every chorded action has a plain-letter alternate.
func TestPlainLetterAlternatesForChordedKeys(t *testing.T) {
	cfg := &config.Config{Projects: map[string]config.Project{
		"alpha": {Repo: "/tmp/alpha"},
		"beta":  {Repo: "/tmp/beta"},
	}}
	be := &fakeBackend{sessions: []session.Session{
		{ID: "alpha:a", Project: "alpha", Name: "a"},
		{ID: "alpha:b", Project: "alpha", Name: "b"},
		{ID: "beta:c", Project: "beta", Name: "c"},
	}}
	be.cfg = *cfg
	m := New(cfg, be, testAgentOptions, make(chan sessionview.Snapshot), func() {})
	m.width, m.height = 80, 24
	m.mode = ModeList

	// "]" / "[" switch project like tab / shift+tab.
	m.Update(keyRune("]"))
	if m.projects[m.activeProj] != "beta" || len(m.sessions) != 1 {
		t.Fatalf("after ]: proj=%q sessions=%v", m.projects[m.activeProj], m.sessions)
	}
	m.Update(keyRune("["))
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("after [: proj=%q", m.projects[m.activeProj])
	}

	// "J" / "K" reorder the selected session like shift+↓ / shift+↑.
	run(m, keyRune("J"))
	m.cursor = 1
	run(m, keyRune("K"))
	if len(be.reorderSessionsCalls) != 2 {
		t.Fatalf("reorderSessionsCalls = %+v, want 2 calls", be.reorderSessionsCalls)
	}
	if got := be.reorderSessionsCalls[0].ids; len(got) != 2 || got[0] != "alpha:b" || got[1] != "alpha:a" {
		t.Fatalf("first ReorderSessions call = %v, want [alpha:b alpha:a] (J swapped a below b)", got)
	}
	if got := be.reorderSessionsCalls[1].ids; len(got) != 2 || got[0] != "alpha:a" || got[1] != "alpha:b" {
		t.Fatalf("second ReorderSessions call = %v, want [alpha:a alpha:b] (K swapped a back above b)", got)
	}

	// "L" / "H" reorder the active project like shift+→ / shift+←. The
	// resulting ProjectMovedMsg re-anchors m.activeProj on "alpha" by name
	// (see the ProjectMovedMsg handler), so it stays the active project
	// across both moves without needing to be reselected.
	run(m, keyRune("L"))
	run(m, keyRune("H"))
	wantProj := []moveProjectCall{{name: "alpha", delta: 1}, {name: "alpha", delta: -1}}
	if len(be.moveProjectCalls) != 2 || be.moveProjectCalls[0] != wantProj[0] || be.moveProjectCalls[1] != wantProj[1] {
		t.Fatalf("moveProjectCalls = %+v, want %+v", be.moveProjectCalls, wantProj)
	}
}

// The form fields navigate with tab/shift+tab, so "[" and "]" must stay ordinary
// text input there rather than switching project underneath the form.
func TestBracketsAreTextInputInForms(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	m.Update(keyRune("n"))
	tabTo(t, m, newFormNameFocus)
	typeText(m, "feat[1]")
	run(m, tea.KeyMsg{Type: tea.KeyEnter})

	if len(be.createCalls) != 1 || be.createCalls[0].Name != "feat[1]" {
		t.Fatalf("createCalls = %+v", be.createCalls)
	}
}

// TestRefreshNudgesCore covers the refresh key. The TUI has nothing of its
// own left to refresh — it renders whatever the last snapshot said — so all
// it can do is ask the core for one now instead of at its next tick.
func TestRefreshNudgesCore(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)
	var nudges int
	m.Nudge = func() { nudges++ }

	m.Update(keyRune("r"))
	if nudges != 1 {
		t.Fatalf("refresh sent %d nudges, want 1", nudges)
	}
}

func TestHelpMode(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(keyRune("?"))
	if m.mode != ModeHelp {
		t.Fatalf("mode = %v", m.mode)
	}
	if v := m.View(); !strings.Contains(strings.ToLower(v), "help") && !strings.Contains(v, "?") {
		t.Fatalf("help view:\n%s", v)
	}
	m.Update(keyRune("?"))
	if m.mode != ModeList {
		t.Fatalf("mode = %v", m.mode)
	}
}

func TestQuitReturnsQuitCmd(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	_, cmd := m.Update(keyRune("q"))
	if cmd == nil {
		t.Fatal("expected quit command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("expected tea.QuitMsg")
	}
}

func TestCtrlCQuitsFromEveryOverlay(t *testing.T) {
	for _, mode := range []Mode{
		ModeNewForm, ModeConfirmDelete, ModeNewProject, ModeConfirmDeleteProject,
		ModeProjectInitChoice, ModeTagForm, ModeEditSession, ModeEditProject,
	} {
		m := newTestModel(&fakeBackend{})
		m.mode = mode
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
		if cmd == nil {
			t.Fatalf("mode %v: ctrl+c swallowed", mode)
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Fatalf("mode %v: expected tea.QuitMsg", mode)
		}
	}
}

func TestBusyOverlayStillCancels(t *testing.T) {
	for _, mode := range []Mode{ModeEditSession, ModeEditProject} {
		m := newTestModel(&fakeBackend{})
		m.mode = mode
		m.busy = true
		m.Update(tea.KeyMsg{Type: tea.KeyEsc})
		if m.mode != ModeList {
			t.Fatalf("mode %v: esc did not close busy overlay", mode)
		}
	}
}

func TestWindowSizeMsg(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	if m.width != 120 || m.height != 40 {
		t.Fatalf("size = %dx%d", m.width, m.height)
	}
}

func TestWindowSizePreservesTextInputCursor(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.mode = ModeNewForm
	m.nameInput.SetValue("abcdef")
	m.nameInput.SetCursor(2)

	m.Update(tea.WindowSizeMsg{Width: 50, Height: 12})

	if got := m.nameInput.Position(); got != 2 {
		t.Fatalf("cursor position after resize = %d, want 2", got)
	}
}

func TestStatusMessages(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a", WorktreePath: "/wt/a"}}}
	m := newTestModel(be)

	_, cmd := m.Update(StatusTickMsg{Snap: sessionview.Snapshot{
		Views: map[string]sessionview.View{
			"demo:a": {ID: "demo:a", State: watcher.Working, Prompt: "do the thing"},
		},
		Err: "scan hiccup",
	}})
	if cmd == nil {
		t.Fatal("status tick must re-arm the listener")
	}
	if got := m.viewFor("demo:a"); got.State != watcher.Working || got.Prompt != "do the thing" {
		t.Fatalf("view = %+v", got)
	}
	if !strings.Contains(m.flash, "scan hiccup") || m.flashKind != "error" {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}

	m.Update(StatusChannelClosedMsg{})
	if !strings.Contains(m.flash, "status watcher stopped") {
		t.Fatalf("flash = %q", m.flash)
	}
	if m.flashKind != "error" {
		t.Fatalf("flashKind = %q, want %q", m.flashKind, "error")
	}

	// the session list renders with a live status and prompt
	if v := m.View(); !strings.Contains(v, "a") {
		t.Fatalf("view:\n%s", v)
	}
}

// TestStatusTickReplacesViews is what pruning became: a snapshot is
// absolute state, so applying one drops any view the core no longer sends —
// no client-side bookkeeping to leak entries for deleted sessions.
func TestStatusTickReplacesViews(t *testing.T) {
	be := &fakeBackend{
		sessions: []session.Session{
			{ID: "demo:a", Project: "demo", Name: "a", WorktreePath: "/wt/a"},
			{ID: "demo:removed", Project: "demo", Name: "removed", WorktreePath: "/wt/removed"},
		},
		tmuxAlive: map[string]bool{"demo:a": true, "demo:removed": true},
	}
	m := newTestModel(be)

	seedViews(m, be, map[string]watcher.State{"/wt/a": watcher.Working, "/wt/removed": watcher.Working})
	if _, ok := m.views["demo:removed"]; !ok {
		t.Fatal("setup: expected a view for the session before it was removed")
	}

	be.sessions = []session.Session{{ID: "demo:a", Project: "demo", Name: "a", WorktreePath: "/wt/a"}}
	seedViews(m, be, map[string]watcher.State{"/wt/a": watcher.Done})

	if _, ok := m.views["demo:removed"]; ok {
		t.Fatalf("views = %v, want the deleted session dropped", m.views)
	}
	if got := m.viewFor("demo:a").State; got != watcher.Done {
		t.Fatalf("views[demo:a].State = %v, want still tracked", got)
	}
}

func TestListenStatus(t *testing.T) {
	ch := make(chan sessionview.Snapshot, 1)
	ch <- sessionview.Snapshot{}
	if _, ok := listenStatus(ch)().(StatusTickMsg); !ok {
		t.Fatal("expected StatusTickMsg")
	}
	close(ch)
	if _, ok := listenStatus(ch)().(StatusChannelClosedMsg); !ok {
		t.Fatal("expected StatusChannelClosedMsg")
	}
}

// Creating a session in a non-active project should switch the active
// project to follow it, so the new session is immediately visible.
func TestSessionCreatedSwitchesActiveProject(t *testing.T) {
	be := &fakeBackend{}
	m := newMultiProjectTestModel(be)
	if m.projects[m.activeProj] != "alpha" {
		t.Fatalf("start proj=%q", m.projects[m.activeProj])
	}
	be.sessions = []session.Session{{ID: "beta:a", Project: "beta", Name: "a"}}
	m.Update(SessionCreatedMsg{Session: session.Session{ID: "beta:a", Project: "beta", Name: "a"}})
	if m.projects[m.activeProj] != "beta" {
		t.Fatalf("proj=%q, want beta", m.projects[m.activeProj])
	}
}

func TestSessionMovedErrorFlashes(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(SessionsReorderedMsg{Err: errors.New("reorder failed")})
	if m.flashKind != "error" || !strings.Contains(m.flash, "reorder failed") {
		t.Fatalf("flash = %q (%s)", m.flash, m.flashKind)
	}
	m.Update(ProjectMovedMsg{Name: "demo", Err: errors.New("save failed")})
	if !strings.Contains(m.flash, "save failed") {
		t.Fatalf("flash = %q", m.flash)
	}
}

// TestUpdateKeyOnlyShellsOutWhenNewerVersionKnown covers the "u" hotkey's
// guard logic without ever actually running `brew upgrade` — that shell-out
// itself is exercised by runUpdateCmd's own caller, main(), not a unit test.
// TestUpdateKeyRechecksWhenNothingCached covers a real bug: the background
// poll is hourly, so a release published since the last poll made u claim
// "already up to date" while `brew upgrade` would happily install it.
func TestUpdateKeyRechecksWhenNothingCached(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)

	if _, cmd := m.Update(keyRune("u")); cmd == nil {
		t.Fatalf("expected u to fire a fresh update check")
	}
	if !m.updating {
		t.Fatalf("expected updating=true while the check is in flight")
	}

	// Check finds nothing newer: clears state, says so.
	if _, cmd := m.Update(UpdateCheckedMsg{}); cmd != nil {
		t.Fatalf("expected no cmd when already current")
	}
	if m.updating || !strings.Contains(m.flash, "up to date") {
		t.Fatalf("updating=%v flash=%q, want cleared + up-to-date notice", m.updating, m.flash)
	}

	// Check fails: error surfaced, not a false "up to date".
	m.Update(keyRune("u"))
	m.Update(UpdateCheckedMsg{Err: errors.New("403 rate limited")})
	if m.updating || !strings.Contains(m.flash, "rate limited") {
		t.Fatalf("updating=%v flash=%q, want cleared + error", m.updating, m.flash)
	}

	// Check finds a newer release: goes straight into the brew upgrade.
	m.Update(keyRune("u"))
	if _, cmd := m.Update(UpdateCheckedMsg{Version: "9.9.9"}); cmd == nil {
		t.Fatalf("expected the brew shell-out once a newer version is found")
	}
	if m.UpdateVersion != "9.9.9" || !m.updating {
		t.Fatalf("UpdateVersion=%q updating=%v, want 9.9.9 + in flight", m.UpdateVersion, m.updating)
	}
}

func TestUpdateKeyShellsOutWhenNewerVersionKnown(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	var cmd tea.Cmd

	// A newer version is known: pressing u fires the shell-out and marks
	// updating so a second press doesn't fire it again concurrently.
	m.UpdateVersion = "9.9.9"
	_, cmd = m.Update(keyRune("u"))
	if cmd == nil {
		t.Fatalf("expected a cmd once a newer version is known")
	}
	if !m.updating {
		t.Fatalf("expected updating=true while the shell-out is in flight")
	}
	if _, cmd = m.Update(keyRune("u")); cmd != nil {
		t.Fatalf("expected no second cmd while already updating")
	}
}

func TestDebianPackageUpdateKeyShowsAPTInstructions(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.UpdateSteps = DebUpdateSteps("amd64")
	m.Version = "0.5.3"
	// Nothing cached yet: u still checks, and says so when already current.
	if _, cmd := m.Update(keyRune("u")); cmd == nil {
		t.Fatal("u should recheck for updates on a .deb install")
	}
	m.Update(UpdateCheckedMsg{})
	if !strings.Contains(m.flash, "up to date") {
		t.Fatalf("flash = %q, want up to date", m.flash)
	}
	// A newer release (found now or cached): apt steps, never a self-update.
	m.Update(keyRune("u"))
	if _, cmd := m.Update(UpdateCheckedMsg{Version: "0.5.4"}); cmd != nil || m.updating || m.busy {
		t.Fatal("a found release scheduled an update for a .deb install")
	}
	// The file is named in full: a glob matches nothing outside the
	// download directory, and two versions inside it.
	deb := "moomux_0.5.4_amd64.deb"
	if !strings.Contains(m.flash, "Get "+deb) || !strings.Contains(m.flash, "  ./"+deb) {
		t.Fatalf("missing apt instructions: %q", m.flash)
	}
	// Five lines of commands, none cut by the flash's 3-line cap.
	if got := m.flashLine(40); !strings.Contains(got, "try-restart") {
		t.Fatalf("steps clipped at 40 columns:\n%s", got)
	}
	m.flash = ""
	if _, cmd := m.Update(keyRune("u")); cmd != nil || m.updating || m.busy || !strings.Contains(m.flash, "sudo apt install") {
		t.Fatalf("cached release: cmd=%v flash=%q", cmd != nil, m.flash)
	}
	if !strings.Contains(m.flash, "systemctl --user try-restart moomux") || !strings.Contains(m.flash, "daemon-reload") {
		t.Fatalf("apt steps don't reload and restart the user core: %q", m.flash)
	}
	// Commands to copy outlive the 3s info timeout; the next key clears them.
	m.flashTime = time.Now().Add(-time.Minute)
	m.Update(InfoMsg{})
	if !strings.Contains(m.flash, "daemon-reload") {
		t.Fatalf("steps expired like a plain info flash: %q", m.flash)
	}
	m.Update(keyRune("j"))
	if m.flash != "" {
		t.Fatalf("a key left the steps up: %q", m.flash)
	}
	if footer := m.versionCandidates()[0]; !strings.Contains(footer, "u for steps") {
		t.Fatalf("missing steps footer hint: %q", footer)
	}
}

func TestUpdateAppliedMsgHandling(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.UpdateVersion = "9.9.9"

	// Failure: flashes the error, clears updating, does not request relaunch.
	m.updating = true
	if _, cmd := m.Update(UpdateAppliedMsg{Err: errors.New("brew: command not found")}); cmd != nil {
		t.Fatalf("expected no cmd on failure")
	}
	if m.updating {
		t.Fatalf("expected updating to clear on failure")
	}
	if m.Relaunch {
		t.Fatalf("expected Relaunch to stay false on failure")
	}
	if !strings.Contains(m.flash, "brew: command not found") {
		t.Fatalf("flash = %q, want the brew error surfaced", m.flash)
	}

	// Success: clears updating, sets Relaunch, quits so main() can exec the
	// freshly-installed binary.
	m.updating = true
	_, cmd := m.Update(UpdateAppliedMsg{})
	if m.updating {
		t.Fatalf("expected updating to clear on success")
	}
	if !m.Relaunch {
		t.Fatalf("expected Relaunch=true on success")
	}
	if cmd == nil {
		t.Fatalf("expected success to return tea.Quit")
	}
}

// TestUpdateFlashSurvivesWhileBrewRuns covers a real bug: `brew update &&
// brew upgrade` routinely runs far longer than infoFlashDuration (3s), so
// without m.busy the "updating…" flash would vanish on the next InfoMsg tick
// while the shell-out was still in flight, making the update look like it
// silently did nothing.
func TestUpdateFlashSurvivesWhileBrewRuns(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.UpdateVersion = "9.9.9"

	if _, cmd := m.Update(keyRune("u")); cmd == nil {
		t.Fatalf("expected a cmd once a newer version is known")
	}
	if !m.busy {
		t.Fatalf("expected busy=true while the brew shell-out is in flight")
	}

	// Simulate an InfoMsg tick landing well after infoFlashDuration would
	// normally have expired the flash.
	m.flashTime = time.Now().Add(-2 * infoFlashDuration)
	m.Update(InfoMsg{})
	if !strings.Contains(m.flash, "updating to v9.9.9") {
		t.Fatalf("flash = %q, want the updating notice to survive while busy", m.flash)
	}

	// Once the shell-out reports back, busy clears and later ticks can expire it.
	m.Update(UpdateAppliedMsg{Err: errors.New("brew: command not found")})
	if m.busy {
		t.Fatalf("expected busy to clear once the update finishes")
	}
}

// TestNewSessionPromptCtrlVPastesClipboardImagePath guards the image paste:
// ctrl+v on the prompt with an image on the clipboard inserts the saved
// file's path (agents read that as the image); with no image it must fall
// through to the textarea's normal text paste rather than swallow the key.
func TestNewSessionPromptCtrlVPastesClipboardImagePath(t *testing.T) {
	orig := clipboardImage
	t.Cleanup(func() { clipboardImage = orig })

	be := &fakeBackend{}
	m := newTestModel(be)
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	typeText(m, "look at")

	read := false
	clipboardImage = func() (string, error) {
		read = true
		return "/tmp/moomux-paste-1.png", nil
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	if cmd == nil || read || m.promptInput.Value() != "look at" {
		t.Fatal("Ctrl+V should schedule the read without reading inline")
	}
	m.Update(cmd())
	if got := m.promptInput.Value(); got != "look at /tmp/moomux-paste-1.png " {
		t.Fatalf("prompt = %q", got)
	}

	clipboardImage = func() (string, error) { return "", os.ErrNotExist }
	origPaste := textareaPaste
	t.Cleanup(func() { textareaPaste = origPaste })
	textareaPaste = func() tea.Msg { return "stub paste" }
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	if cmd == nil {
		t.Fatal("expected another paste to be scheduled after the first one finished")
	}
	if msg, ok := cmd().(promptClipboardMsg); !ok || msg.path != "" || msg.fallback != "stub paste" {
		t.Fatalf("no image: got %#v, want the textarea's text paste", msg)
	}
}

// A slow read that lands after the user tabbed away is dropped, not put
// into the prompt behind their back.
func TestPromptPasteAfterLeavingThePromptIsDropped(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	m.promptPastePending = true
	path := filepath.Join(t.TempDir(), "moomux-paste-1.png")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m.Update(promptClipboardMsg{generation: m.newFormGeneration, path: path})
	m.Update(promptClipboardMsg{generation: m.newFormGeneration, text: "late"})
	if got := m.promptInput.Value(); got != "" {
		t.Fatalf("prompt = %q, want the late paste dropped", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("dropped image left behind: %v", err)
	}
	if m.promptPastePending {
		t.Fatal("pending flag stuck, so Ctrl+V would never work again")
	}
}

// A WSL clipboard read can outlast the info flash, and Ctrl+V does nothing
// until it ends, so "pasting…" stays up while the read runs.
func TestPastingFlashLastsAsLongAsTheRead(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	m.promptPastePending = true
	m.setFlash("info", "pasting…")
	m.flashTime = time.Now().Add(-time.Minute)
	m.Update(InfoMsg{})
	if m.flash != "pasting…" {
		t.Fatalf("flash = %q while the read runs", m.flash)
	}
	m.Update(promptClipboardMsg{generation: m.newFormGeneration, text: "x"})
	if m.flash == "pasting…" {
		t.Fatal(`"pasting…" outlived the read`)
	}
}

// Reopening the form while a read runs drops that read's result, so the
// new form must not inherit its "pasting…".
func TestReopenedFormClearsPastingFlash(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	m.promptPastePending = true
	m.setFlash("info", "pasting…")
	press(m, tea.KeyEsc)
	m.Update(keyRune("n"))
	m.Update(promptClipboardMsg{generation: m.newFormGeneration - 1, text: "late"})
	if m.flash == "pasting…" {
		t.Fatal(`"pasting…" stuck on the reopened form`)
	}
}

func TestPromptPasteNormalizesWindowsLineEndings(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	m.Update(promptClipboardMsg{generation: m.newFormGeneration, text: "one\r\ntwo"})
	if got := m.promptInput.Value(); got != "one\ntwo" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestPromptPasteHonoursRemoteToggle(t *testing.T) {
	orig := clipboardImage
	t.Cleanup(func() { clipboardImage = orig })
	clipboardImage = func() (string, error) {
		t.Error("read the host clipboard while marked remote")
		return "", os.ErrNotExist
	}
	m := newTestModel(&fakeBackend{})
	m.forceCopyLinks = true
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV}); cmd != nil {
		t.Fatal("remote Ctrl+V read a host clipboard")
	}
	if !strings.Contains(m.flash, "paste with your terminal") {
		t.Fatalf("remote Ctrl+V gave no hint: %q", m.flash)
	}
}

func TestWindowsClipboardReadsImageOrText(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root)
	t.Setenv("TMPDIR", root)
	out := filepath.Join(root, "out")
	t.Setenv("TEST_CLIP_OUT", out)
	tool := "#!/bin/sh\n/bin/cat \"$TEST_CLIP_OUT\"\n"
	if err := os.WriteFile(filepath.Join(root, "powershell.exe"), []byte(tool), 0o700); err != nil {
		t.Fatal(err)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, img.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	path, text, err := readWindowsClipboard()
	if err != nil || text != "" {
		t.Fatalf("image: path=%q text=%q err=%v", path, text, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, img.Bytes()) {
		t.Fatalf("saved image differs (%v)", err)
	}
	if err := os.WriteFile(out, []byte("a\r\nb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if path, text, err := readWindowsClipboard(); err != nil || path != "" || text != "a\r\nb" {
		t.Fatalf("text: path=%q text=%q err=%v", path, text, err)
	}
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readWindowsClipboard(); err == nil {
		t.Fatal("empty clipboard read as text")
	}
}

func TestLateClipboardImageIsDiscardedWhenTheFormIsReopened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clipboard.png")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	orig := clipboardImage
	t.Cleanup(func() { clipboardImage = orig })
	clipboardImage = func() (string, error) { return path, nil }

	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	if cmd == nil {
		t.Fatal("paste did not schedule a read")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m.Update(keyRune("n"))
	typeText(m, "new form")
	m.Update(cmd())
	if got := m.promptInput.Value(); got != "new form" {
		t.Fatalf("stale paste modified the reopened form: %q", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discarded image was not removed: %v", err)
	}
}

// A draft whose create finished in the core while the TUI was gone (an SSH
// drop mid-create) belongs to a session that exists. Reopening the form must
// not hand that prior session's first prompt back as unsent text.
func TestNewSessionDraftDroppedOnceItsSessionExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "draft.txt")
	if err := os.WriteFile(path, []byte("fix the login bug"), 0o600); err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{sessions: []session.Session{{
		ID: "demo:login", Project: "demo", Name: "login",
		Prompt:    "think hard: fix the login bug\n\nTicket: T-1",
		CreatedAt: time.Now().Add(time.Minute),
	}}}
	m := newTestModel(be)
	m.draftPath = path

	m.Update(keyRune("n"))
	if got := m.promptInput.Value(); got != "" {
		t.Fatalf("prompt = %q, want the consumed draft dropped", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("draft file still there: %v", err)
	}

	// A session older than the draft does not consume it.
	if err := os.WriteFile(path, []byte("fix the login bug"), 0o600); err != nil {
		t.Fatal(err)
	}
	be.sessions[0].CreatedAt = time.Now().Add(-time.Hour)
	again := newTestModel(be)
	again.draftPath = path
	again.Update(keyRune("n"))
	if got := again.promptInput.Value(); got != "fix the login bug" {
		t.Fatalf("prompt = %q, want the unsent draft kept", got)
	}
}

func TestPinToggles(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)

	run(m, keyRune("p"))
	if !be.sessions[0].Pinned || m.flash != "pinned" {
		t.Fatalf("pinned=%v flash=%q", be.sessions[0].Pinned, m.flash)
	}
	run(m, keyRune("p"))
	if be.sessions[0].Pinned || m.flash != "unpinned" {
		t.Fatalf("pinned=%v flash=%q", be.sessions[0].Pinned, m.flash)
	}
}

// A paste that finishes while another screen covers the form (What's New)
// still ends the read; otherwise Ctrl+V stays off for the rest of the form.
func TestPromptPasteUnderAnOverlayReenablesCtrlV(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	tabTo(t, m, newFormPromptFocus)
	m.promptPastePending = true
	m.mode = ModeWhatsNew
	m.Update(promptClipboardMsg{generation: m.newFormGeneration, text: "late"})
	if m.promptPastePending {
		t.Fatal("pending flag stuck after the read finished under an overlay")
	}
	if got := m.promptInput.Value(); got != "" {
		t.Fatalf("prompt = %q, want the paste dropped", got)
	}
}
