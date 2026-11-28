package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/sessionview"
)

func TestAgentFilterSkipsHiddenLastAgent(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.cfg.LastAgent = "claude"
	m.openSettings()
	m.openAgentFilter()
	press(m, tea.KeyEnter)
	if !be.cfg.AgentExcluded("claude") || m.hiddenAgentCount() != 1 {
		t.Fatal("hiding Claude did not update the backend and settings")
	}
	press(m, tea.KeyEsc)
	press(m, tea.KeyEsc)
	m.Update(keyRune("n"))
	if agent, _ := m.newFormAgentModel(); agent != "codex" {
		t.Fatalf("new session defaults to %q, want codex", agent)
	}
	tabTo(t, m, newFormAgentFocus)
	for range m.agentOptions {
		press(m, tea.KeyRight)
		if agent, _ := m.newFormAgentModel(); agent == "claude" {
			t.Fatal("agent selector cycled onto hidden Claude")
		}
	}

	m.openSettings()
	m.openAgentFilter()
	press(m, tea.KeyEnter)
	if be.cfg.AgentExcluded("claude") || m.lastVisibleAgent() != "claude" {
		t.Fatal("showing Claude did not restore it as a choice")
	}
}

func TestStreamedAgentExclusionKeepsCurrentSelections(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.cfg.LastAgent = "codex"
	m.Update(keyRune("n"))
	m.sessionForm = newSessionForm("id", "demo", "test", m.agentNameIndex("codex"), false, false)

	cfg := m.cfg.Clone()
	cfg.SetAgentExcluded("codex", true)
	opts := []config.AgentOption{testAgentOptions[1], testAgentOptions[0], testAgentOptions[2]}
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{Cfg: &cfg, Agents: opts, PollTime: time.Now()}})
	if agent, _ := m.newFormAgentModel(); agent != "codex" {
		t.Fatalf("open new form switched to %q", agent)
	}
	if agent := m.agentNames()[m.sessionForm.agentIdx]; agent != "codex" {
		t.Fatalf("edit form switched to %q", agent)
	}
	m.sessionForm.focus = sessionFormAgentFocus
	m.mode = ModeEditSession
	press(m, tea.KeyRight)
	press(m, tea.KeyLeft)
	if agent := m.agentNames()[m.sessionForm.agentIdx]; agent == "codex" {
		t.Fatal("edit form offered a hidden agent again after cycling away")
	}
}

func TestSingleVisibleAgentKeepsSelectedModel(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	for _, option := range m.agentOptions[1:] {
		m.cfg.SetAgentExcluded(option.Name, true)
	}
	m.Update(keyRune("n"))
	m.newFormModelIdx = slices.Index(m.newFormModelChoices("claude"), "opus")
	tabTo(t, m, newFormAgentFocus)
	press(m, tea.KeyRight)
	if agent, model := m.newFormAgentModel(); agent != "claude" || model != "opus" {
		t.Fatalf("form = %s/%s, want claude/opus kept", agent, model)
	}
}

// Hiding a model on the hidden-models screen saves it through the backend
// and drops it from the new-session picker; "default" can't be hidden.
func TestModelFilterHidesModelFromPicker(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.openSettings()
	m.openModelFilter()
	rows := m.modelFilterRows()
	if len(rows) == 0 || rows[0].id != "sonnet" || rows[0].label != "Sonnet" {
		t.Fatalf("rows = %+v, want claude's models first, with display names", rows)
	}
	if slices.ContainsFunc(rows, func(r pickerFilterRow) bool { return r.id == "default" }) {
		t.Fatal("default is listed; it can't be hidden")
	}
	press(m, tea.KeyEnter) // hide sonnet
	if len(be.setModelExcludedCalls) != 1 || be.setModelExcludedCalls[0] != (setModelExcludedCall{"claude", "sonnet", true}) {
		t.Fatalf("SetModelExcluded calls = %+v", be.setModelExcludedCalls)
	}
	if got := m.modelNamesFor("claude"); !slices.Equal(got, []string{"default", "opus", "fable"}) {
		t.Fatalf("picker = %v, want sonnet gone", got)
	}
	if !strings.Contains(m.renderSettings(), "1 hidden") {
		t.Fatal("settings row doesn't count the hidden model")
	}
	press(m, tea.KeyEnter) // show it again
	if got := m.modelNamesFor("claude"); !slices.Contains(got, "sonnet") {
		t.Fatalf("picker = %v, want sonnet back", got)
	}
	press(m, tea.KeyEsc)
	if m.mode != ModeSettings {
		t.Fatalf("esc: mode = %v, want settings", m.mode)
	}
}

func TestModelFilterUsesOpenCodeCatalog(t *testing.T) {
	for _, status := range []config.OpenCodeCatalogStatus{
		config.OpenCodeCatalogComplete, config.OpenCodeCatalogPartial, config.OpenCodeCatalogUnavailable,
	} {
		t.Run(string(status), func(t *testing.T) {
			be := &fakeBackend{openCodeModelCatalog: config.OpenCodeModelCatalog{Status: status}}
			if status != config.OpenCodeCatalogUnavailable {
				be.openCodeModelCatalog.Models = []string{"provider/atlas", "provider/hidden"}
			}
			m := newTestModel(be)
			m.cfg.SetModelExcluded("opencode", "provider/hidden", true)
			m.cfg.SetModelExcluded("opencode", "provider/retired", true)
			m.openSettings()
			for settingsRows[m.settingsCursor].label != "hidden models" {
				press(m, tea.KeyDown)
			}
			_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			if cmd == nil {
				t.Fatal("opening Hidden Models did not request the OpenCode catalog")
			}
			if !strings.Contains(m.pickerFilterFooter(), "Loading OpenCode models") {
				t.Fatal("missing loading message while the request is in flight")
			}
			m.Update(cmd())
			var ids []string
			for _, row := range m.modelFilterRows() {
				if row.agent == "opencode" {
					ids = append(ids, row.id)
				}
			}
			want := []string{"provider/retired", "provider/hidden"}
			if status != config.OpenCodeCatalogUnavailable {
				want = append(want, "provider/atlas")
			}
			if !slices.Equal(ids, want) || m.hiddenModelCount() != 2 {
				t.Fatalf("OpenCode rows = %v, hidden count = %d; want %v and 2", ids, m.hiddenModelCount(), want)
			}
			for m.selectedPickerFilterRow().id != "provider/retired" {
				press(m, tea.KeyDown)
			}
			press(m, tea.KeyEnter)
			if got := be.setModelExcludedCalls; !slices.Equal(got, []setModelExcludedCall{{"opencode", "provider/retired", false}}) {
				t.Fatalf("SetModelExcluded calls = %+v", got)
			}
			press(m, tea.KeyEnter) // the cursor must move to the next existing row
			if m.cfg.ModelExcluded("opencode", "provider/hidden") {
				t.Fatal("could not restore the next hidden model")
			}
		})
	}
}

// A newer agent table from the stream replaces the startup one, and an open
// form keeps its model and thinking choices by value, not by index into
// lists that just changed.
func TestStreamedAgentsReplaceTableKeepingFormChoice(t *testing.T) {
	m := newTestModel(&fakeBackend{})
	m.Update(keyRune("n"))
	m.newFormAgentIdx = slices.Index(m.agentNames(), "claude")
	m.newFormModelIdx = slices.Index(m.modelNamesFor("claude"), "opus")
	m.newFormThinkingIdx = slices.Index(m.newFormThinkingNames(), "xhigh")

	opts := slices.Clone(testAgentOptions)
	opts[0].Models = []string{"default", "haiku", "sonnet", "opus"} // a model arrived ahead of opus
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{Agents: opts}})

	if agent, model := m.newFormAgentModel(); agent != "claude" || model != "opus" {
		t.Fatalf("form = %s/%s, want claude/opus kept", agent, model)
	}
	if got := m.newFormThinkingNames()[m.newFormThinkingIdx]; got != "xhigh" {
		t.Fatalf("thinking = %q, want xhigh kept", got)
	}
	if !slices.Contains(m.modelNamesFor("claude"), "haiku") {
		t.Fatal("new model not offered")
	}
	// A snapshot without Agents (an older core) keeps the last table.
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{}})
	if !slices.Contains(m.modelNamesFor("claude"), "haiku") {
		t.Fatal("a snapshot with no Agents dropped the table")
	}
}

// Showing a model from another front end re-filters the list under an open
// form; the form must keep the model and level it had, not whatever now sits
// at its old index.
func TestStreamedExclusionChangeKeepsFormChoice(t *testing.T) {
	be := &fakeBackend{}
	m := newTestModel(be)
	m.cfg.SetModelExcluded("claude", "sonnet", true)
	m.Update(keyRune("n"))
	m.newFormAgentIdx = slices.Index(m.agentNames(), "claude")
	m.newFormModelIdx = slices.Index(m.newFormModelChoices("claude"), "opus")
	m.newFormThinkingIdx = slices.Index(m.newFormThinkingNames(), "max")

	cfg := *m.cfg
	cfg.SetModelExcluded("claude", "sonnet", false) // shown again, ahead of opus
	m.Update(cfgTick(cfg, time.Now()))

	if _, model := m.newFormAgentModel(); model != "opus" {
		t.Fatalf("form model = %q, want opus kept", model)
	}
	if got := m.newFormThinkingNames()[m.newFormThinkingIdx]; got != "max" {
		t.Fatalf("thinking = %q, want max kept", got)
	}
}
