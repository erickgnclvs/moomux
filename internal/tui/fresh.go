package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

const freshRowMarker = "▸ "

type freshForm struct {
	id, name string
	agents   []string
	cursor   int
}

func (m *Model) openStartFresh(s session.Session) (tea.Model, tea.Cmd) {
	if m.viewFor(s.ID).State != watcher.Parked {
		return m.flashError(fmt.Errorf("park %s with x before starting fresh", s.Name))
	}
	agents := m.pickerAgents(s.AgentName())
	if agents[0] == "" {
		return m.flashError(fmt.Errorf("no agents available"))
	}
	m.freshForm = freshForm{
		id: s.ID, name: s.Name, agents: agents,
		cursor: max(slices.Index(agents, s.AgentName()), 0),
	}
	m.sessionDialogReturn = m.mode
	m.mode = ModeStartFresh
	m.resetOverlayViewport()
	return m, nil
}

func (m *Model) updateStartFresh(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	f := &m.freshForm
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = m.sessionDialogReturn
	case key.Matches(msg, m.keys.Up):
		f.cursor = (f.cursor + len(f.agents) - 1) % len(f.agents)
	case key.Matches(msg, m.keys.Down):
		f.cursor = (f.cursor + 1) % len(f.agents)
	case key.Matches(msg, m.keys.Enter):
		id, agent := f.id, f.agents[f.cursor]
		m.mode = m.sessionDialogReturn
		m.setFlash("info", "starting fresh in "+f.name+"…")
		return m, func() tea.Msg {
			hint, err := m.backend.StartFresh(id, agent)
			if err != nil {
				return ErrorMsg{Err: err}
			}
			return SessionOpenedMsg{ID: id, Hint: hint, Fresh: true}
		}
	}
	return m, nil
}

func (m *Model) renderStartFresh() string {
	f := m.freshForm
	width := m.overlayWidth(formHintWidth)
	var b strings.Builder
	b.WriteString(titleStyle.Render("Start fresh"))
	b.WriteString("\n\n")
	b.WriteString(muteStyle.Width(width).Render("Choose an agent for " + f.name + "."))
	b.WriteString("\n")
	b.WriteString(muteStyle.Width(width).Render("Keeps the worktree. The old conversation won't resume here."))
	b.WriteString("\n\n")
	for i, agent := range f.agents {
		// Row styles add one column of padding on either side.
		label := padTrunc(agent, width-4)
		if i == f.cursor {
			b.WriteString(listRowSelected.Render(freshRowMarker + label))
		} else {
			b.WriteString(listRow.Render("  " + label))
		}
		b.WriteString("\n")
	}
	return b.String()
}
