package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/erickgnclvs/moomux/internal/config"
)

// pickerFilterRowMarker prefixes the highlighted row so focusedOverlayLine
// can find it, same as settingsRowMarker.
const pickerFilterRowMarker = "▸ "

// pickerFilterRow carries the agent and, for model rows, the model ID.
type pickerFilterRow struct {
	agent, id, label string
}

func (m *Model) pickerFilterRows() []pickerFilterRow {
	if !m.filterAgents {
		return m.modelFilterRows()
	}
	rows := make([]pickerFilterRow, 0, len(m.agentOptions))
	for _, o := range m.agentOptions {
		rows = append(rows, pickerFilterRow{agent: o.Name, label: o.Name})
	}
	return rows
}

func (m *Model) hiddenAgentCount() int {
	n := 0
	for _, o := range m.agentOptions {
		if m.cfg.AgentExcluded(o.Name) {
			n++
		}
	}
	return n
}

func (m *Model) pickerRowExcluded(r pickerFilterRow) bool {
	if m.filterAgents {
		return m.cfg.AgentExcluded(r.agent)
	}
	return m.cfg.ModelExcluded(r.agent, r.id)
}

// modelFilterRows lists the core's named models, plus saved OpenCode exclusions
// so a model can still be restored if its provider is no longer available.
func (m *Model) modelFilterRows() []pickerFilterRow {
	var rows []pickerFilterRow
	for _, o := range m.agentOptions {
		ids := o.Models
		if o.Name == "opencode" {
			ids = slices.Concat(ids, m.modelFilterCatalog.Models, m.cfg.ExcludedModels[o.Name])
			slices.Sort(ids)
			ids = slices.Compact(ids)
		}
		first := len(rows)
		for _, id := range ids {
			if id == "default" {
				continue
			}
			rows = append(rows, pickerFilterRow{o.Name, id, m.modelLabels(o.Name, []string{id})[0]})
		}
		if o.Name == "opencode" {
			slices.SortStableFunc(rows[first:], func(a, b pickerFilterRow) int {
				return strings.Compare(strings.ToLower(b.label), strings.ToLower(a.label))
			})
		}
	}
	return rows
}

// hiddenModelCount is the settings row's value: how many models are hidden.
func (m *Model) hiddenModelCount() int {
	n := 0
	for _, r := range m.modelFilterRows() {
		if m.cfg.ModelExcluded(r.agent, r.id) {
			n++
		}
	}
	return n
}

type modelFilterCatalogMsg struct {
	request uint64
	catalog config.OpenCodeModelCatalog
}

func (m *Model) openModelFilter() tea.Cmd {
	m.openPickerFilter(false)
	m.modelFilterCatalog = config.OpenCodeModelCatalog{}
	m.modelFilterRequest++
	request, backend := m.modelFilterRequest, m.backend
	return func() tea.Msg {
		return modelFilterCatalogMsg{request: request, catalog: backend.OpenCodeModelCatalog()}
	}
}

func (m *Model) openAgentFilter() tea.Cmd {
	m.openPickerFilter(true)
	return nil
}

func (m *Model) openPickerFilter(agents bool) {
	m.filterAgents = agents
	m.pickerFilterCursor = 0
	m.mode = ModePickerFilter
	m.resetOverlayViewport()
}

func (m *Model) selectedPickerFilterRow() pickerFilterRow {
	if m.mode == ModePickerFilter {
		rows := m.pickerFilterRows()
		if m.pickerFilterCursor < len(rows) {
			return rows[m.pickerFilterCursor]
		}
	}
	return pickerFilterRow{}
}

func (m *Model) restorePickerFilterRow(selected pickerFilterRow) {
	rows := m.pickerFilterRows()
	index := slices.IndexFunc(rows, func(row pickerFilterRow) bool {
		return row.agent == selected.agent && row.id == selected.id
	})
	if index < 0 {
		index = min(m.pickerFilterCursor, max(len(rows)-1, 0))
	}
	m.pickerFilterCursor = index
}

func (m *Model) renderPickerFilter() string {
	var b strings.Builder
	title, empty := "MODELS SHOWN IN PICKERS", "No models to show."
	if m.filterAgents {
		title, empty = "AGENTS SHOWN IN PICKERS", "No agent options available."
	}
	b.WriteString(titleStyle.Render(title))
	b.WriteString("\n\n")
	rows := m.pickerFilterRows()
	if len(rows) == 0 {
		b.WriteString(muteStyle.Render(empty))
		b.WriteString("\n")
		return b.String()
	}
	// listRow/listRowSelected each add one column of padding on both sides.
	rowWidth := m.overlayWidth(formHintWidth) - 2
	for i, r := range rows {
		if !m.filterAgents && (i == 0 || rows[i-1].agent != r.agent) {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(muteStyle.Render(r.agent))
			b.WriteString("\n")
		}
		prefix := "  "
		if i == m.pickerFilterCursor {
			prefix = pickerFilterRowMarker
		}
		value := renderToggle(!m.pickerRowExcluded(r), false)
		labelWidth := max(rowWidth-lipgloss.Width(prefix)-lipgloss.Width(value)-1, 4)
		line := prefix + padTrunc(r.label, labelWidth) + " " + value
		if i == m.pickerFilterCursor {
			line = listRowSelected.Render(line)
		} else {
			line = listRow.Render(line)
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// pickerFilterFooter mirrors settingsFooter's width-tiered approach.
func (m *Model) pickerFilterFooter() string {
	width := m.overlayWidth(formHintWidth)
	controls := "↑↓ select  enter/←→ show or hide  esc back"
	if lipgloss.Width(controls) > width {
		controls = "esc back  enter toggle"
	}
	footer := muteStyle.Render(controls)
	if m.filterAgents {
		return footer
	}
	var notice string
	switch m.modelFilterCatalog.Status {
	case "":
		notice = "Loading OpenCode models…"
	case config.OpenCodeCatalogPartial:
		notice = "OpenCode model list is incomplete."
	case config.OpenCodeCatalogUnavailable:
		notice = "OpenCode models unavailable."
	}
	if notice != "" {
		footer = muteStyle.Width(width).Render(notice) + "\n" + footer
	}
	return footer
}

func (m *Model) updatePickerFilter(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	rows := m.pickerFilterRows()
	switch {
	case key.Matches(msg, m.keys.Cancel):
		m.mode = ModeSettings
		return m, nil
	case len(rows) == 0:
		return m, nil
	case key.Matches(msg, m.keys.Up):
		m.pickerFilterCursor = (m.pickerFilterCursor - 1 + len(rows)) % len(rows)
	case key.Matches(msg, m.keys.Down):
		m.pickerFilterCursor = (m.pickerFilterCursor + 1) % len(rows)
	case key.Matches(msg, m.keys.Enter), key.Matches(msg, m.keys.Left), key.Matches(msg, m.keys.Right), msg.String() == " ":
		r := rows[m.pickerFilterCursor]
		if m.filterAgents {
			return m.toggleAgentExcluded(r.agent)
		}
		return m.toggleModelExcluded(r)
	}
	return m, nil
}

func (m *Model) toggleAgentExcluded(agent string) (tea.Model, tea.Cmd) {
	excluded := !m.cfg.AgentExcluded(agent)
	if err := m.backend.SetAgentExcluded(agent, excluded); err != nil {
		return m.flashError(fmt.Errorf("change agent visibility: %w", err))
	}
	m.cfg.SetAgentExcluded(agent, excluded)
	m.cfgAppliedAt = time.Now()
	if excluded {
		m.setFlash("info", agent+": hidden from agent pickers")
	} else {
		m.setFlash("info", agent+": shown")
	}
	return m, nil
}

// toggleModelExcluded saves r's new state, writing m.cfg directly the way
// applySettingsRow does, and for the same reasons: the save is synchronous,
// and cfgAppliedAt keeps an older streamed snapshot from undoing it.
func (m *Model) toggleModelExcluded(r pickerFilterRow) (tea.Model, tea.Cmd) {
	excluded := !m.cfg.ModelExcluded(r.agent, r.id)
	if err := m.backend.SetModelExcluded(r.agent, r.id, excluded); err != nil {
		return m.flashError(fmt.Errorf("hide model: %w", err))
	}
	m.cfg.SetModelExcluded(r.agent, r.id, excluded)
	m.cfgAppliedAt = time.Now()
	m.restorePickerFilterRow(r)
	if excluded {
		m.setFlash("info", r.label+": hidden from model pickers")
	} else {
		m.setFlash("info", r.label+": shown")
	}
	return m, nil
}
