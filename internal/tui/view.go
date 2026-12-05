package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/erickgnclvs/moomux/internal/sessionview"
)

// narrowWidthBreak is the terminal width below which the list and detail
// panels stack vertically instead of side by side (phone-sized SSH clients).
const narrowWidthBreak = 72

// flashMaxLines caps how tall a wrapped flash message may grow in the footer.
const flashMaxLines = 3

// minStackedPaneHeight is the minimum usable content height for each panel in
// the narrow stacked layout. When a mobile keyboard leaves fewer rows than
// this for both panes, the list gets the full body instead of being pushed
// above the visible viewport by the detail pane. It's also the detail pane's
// own floor once it is shown, so a session with very little to display (or
// nothing selected) still gets a reasonably sized panel rather than one
// that's collapsed down to a couple of rows. This layout is always
// compactScreen (width alone guarantees it), so detail here never shows
// worktree/created — lowered from 10 accordingly.
const minStackedPaneHeight = 7

// minStackedListRows is the smallest the session list is allowed to shrink
// to in order to give the detail pane room to fit its content — much less
// than minStackedPaneHeight, since once a session's selected, the detail
// pane (not the list) is the thing being read closely; the list just needs
// to stay visible enough to confirm what's selected and to keep scrolling
// through it.
const minStackedListRows = 4

// compactScreen reports whether the terminal is small enough (short or
// narrow) that panel titles should be dropped to reclaim their rows for
// content — used by both the session list and detail panels.
func (m *Model) compactScreen() bool {
	return m.height < 20 || m.width < narrowWidthBreak
}

var superDigits = [...]string{"⁰", "¹", "²", "³", "⁴", "⁵", "⁶", "⁷", "⁸", "⁹"}

// superscript renders n using superscript Unicode digits, e.g. 12 -> "¹²".
func superscript(n int) string {
	var b strings.Builder
	for _, r := range strconv.Itoa(n) {
		b.WriteString(superDigits[r-'0'])
	}
	return b.String()
}

// truncateToWidth clips s to at most w cells, appending an ellipsis if it
// had to cut. Used to keep footer rows to a single, fixed-height line so the
// overall layout never shifts between frames.
func truncateToWidth(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	r := []rune(s)
	out := make([]rune, 0, len(r))
	width := 0
	for _, c := range r {
		cw := lipgloss.Width(string(c))
		if width+cw > w-1 {
			break
		}
		out = append(out, c)
		width += cw
	}
	return string(out) + "…"
}

// compactOverlayContent removes decorative blank rows when a mobile keyboard
// leaves little vertical space. The viewport still provides scrolling when
// the compact content cannot fit.
func (m *Model) compactOverlayContent(content string) string {
	if m.height < 20 {
		content = strings.ReplaceAll(content, "\n\n", "\n")
	}
	return strings.TrimRight(content, "\n")
}

func lineContaining(content, needle string) int {
	if needle == "" {
		return 0
	}
	if i := strings.Index(content, needle); i >= 0 {
		return strings.Count(content[:i], "\n")
	}
	return 0
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (m *Model) formFooter(hint, controls, errText string) string {
	// Shorter presets whenever the full line doesn't fit, not below one fixed
	// breakpoint: every form's controls differ in length, and a 40-column
	// terminal clipped them all mid-word. Escape leads the short ones so the
	// essential way out is never the truncated portion.
	for _, short := range []string{"esc cancel  tab/↑↓  enter", "esc  tab/↑↓  enter"} {
		if lipgloss.Width(controls) <= m.overlayWidth(formHintWidth) {
			break
		}
		controls = short
	}
	hint = strings.TrimRight(m.renderFormHint(hint), "\n")
	var rows []string
	if hint != "" {
		rows = append(rows, hint)
	}
	if errText != "" {
		// Wrapped, not truncated: backend errors (git, tmux) are long, and a
		// clipped one loses the part that says what actually went wrong.
		rows = append(rows, dangerStyle.Width(m.overlayWidth(formHintWidth)).Render(errText))
	}
	rows = append(rows, muteStyle.Render(controls))
	return strings.Join(rows, "\n")
}

// projectPickerFooter picks the widest of three preset control hints that
// still fits the overlay's current width, rather than a single fixed-width
// breakpoint — the picker has more controls than most dialogs (select,
// reorder, delete, open, cancel), so a single narrow-terminal fallback
// either doesn't fit mobile widths or truncates mid-word.
func (m *Model) projectPickerFooter() string {
	// ↑↓ itself isn't called out — same as the main session list's own
	// footer, plain cursor movement is assumed — and the plain-letter
	// alternates (jk, KJ — see keys.go) are dropped even at full width: with
	// add/edit/delete all listed, the full string no longer fits under
	// formHintWidth's cap with them included, and they're already
	// documented exhaustively in the ? help overlay.
	full := "n add  e edit  d delete  shift+↑↓ reorder  enter open  esc cancel"
	medium := "esc cancel  enter open  n add  e edit  d delete"
	tight := "esc cancel  enter open  n e d"
	short := "esc  enter  n e d"
	avail := m.overlayWidth(formHintWidth)
	controls := full
	if lipgloss.Width(controls) > avail {
		controls = medium
	}
	if lipgloss.Width(controls) > avail {
		controls = tight
	}
	if lipgloss.Width(controls) > avail {
		controls = short
	}
	return muteStyle.Render(controls)
}

func (m *Model) helpFooter() string {
	controls := "↑↓/jk/pg scroll  ?/esc close"
	if m.overlayWidth(formHintWidth) < 28 {
		controls = "?/esc close  ↑↓ scroll"
	}
	return muteStyle.Render(controls)
}

func (m *Model) whatsNewFooter() string {
	controls := "↑↓/jk/pg scroll  enter/esc close"
	if m.overlayWidth(formHintWidth) < len(controls) {
		controls = "enter/esc close"
	}
	return muteStyle.Render(controls)
}

// focusedOverlayLine returns the rendered line containing the active form
// control. It is used to bring that control back into view after focus or
// terminal-size changes without overriding subsequent manual scrolling.
func (m *Model) focusedOverlayLine(content string) int {
	switch m.mode {
	case ModeNewForm:
		switch m.newFormFocus {
		case newFormProjFocus:
			return lineContaining(content, m.renderNewFormProjectSelector())
		case newFormBranchFocus:
			return lineContaining(content, m.branchInput.View())
		case newFormBaseBranchFocus:
			return lineContaining(content, m.baseBranchInput.View())
		case newFormPromptFocus:
			return lineContaining(content, m.promptInput.View())
		case newFormTicketFocus:
			return lineContaining(content, m.ticketInput.View())
		case newFormPRFocus:
			return lineContaining(content, m.prInput.View())
		case newFormAgentFocus:
			return lineContaining(content, m.renderNewFormAgentSelector())
		case newFormModelFocus:
			return lineContaining(content, muteStyle.Render("model:  ")+m.renderNewFormModelSelector())
		case newFormThinkingFocus, newFormOpenCodeAgentFocus:
			return lineContaining(content, m.renderNewFormRow(m.newFormFocus))
		case newFormOpenTerminalFocus:
			// Both toggle rows render an identical "[on]"/"[off]" value, so
			// searching for the value alone can match the wrong row (their
			// focused/unfocused styling collapses to the same text when
			// colors are unavailable, e.g. NO_COLOR) — include the row's
			// label to keep the two unambiguous.
			return lineContaining(content, muteStyle.Render("open in background:  ")+m.renderNewFormOpenTerminalToggle())
		case newFormAutoSubmitFocus:
			return lineContaining(content, muteStyle.Render("auto-submit:  ")+m.renderNewFormAutoSubmitToggle())
		default:
			return lineContaining(content, m.nameInput.View())
		}
	case ModeNewProject, ModeEditProject:
		if m.projForm.focus < len(m.projForm.inputs) {
			return lineContaining(content, m.projForm.inputs[m.projForm.focus].View())
		}
		switch m.projForm.focus {
		case projFormInputCount:
			return lineContaining(content, m.renderProjectEmojiSelector())
		case projFormInputCount + 1:
			// The dangerous and worktree toggles render an identical
			// "[on]"/"[off]" value — see the newFormOpenTerminalFocus case
			// above for why the label has to be part of the needle too.
			return lineContaining(content, m.renderFormLabel("dangerous", 15)+m.renderProjectDangerousToggle())
		}
		return lineContaining(content, m.renderFormLabel("worktrees", 15)+m.renderWorktreeToggle())
	case ModeTagForm:
		if m.tagForm.focus < len(m.tagForm.inputs) {
			return lineContaining(content, m.tagForm.inputs[m.tagForm.focus].View())
		}
	case ModeFolderForm:
		return lineContaining(content, m.folderForm.input.View())
	case ModeFolders:
		names := m.currentFolders()
		if m.folderCursor < len(names) {
			return lineContaining(content, folderPickerRowMarker+names[m.folderCursor])
		}
	case ModeEditSession:
		switch m.sessionForm.focus {
		case sessionFormNameFocus:
			return lineContaining(content, m.sessionForm.nameInput.View())
		case sessionFormDangerousFocus:
			return lineContaining(content, m.renderSessionDangerousToggle())
		case sessionFormProtectedFocus:
			return lineContaining(content, "protected:")
		}
		return lineContaining(content, m.renderSessionAgentSelector())
	case ModeProjectPicker:
		if m.pickerCursor < len(m.projects) {
			return lineContaining(content, projectPickerRowMarker+m.projects[m.pickerCursor])
		}
	case ModeThemePicker:
		return lineContaining(content, themePickerRowMarker+themeNames[m.themeCursor])
	case ModeStartFresh:
		return lineContaining(content, freshRowMarker)
	case ModePickerFilter:
		// Only the selected row carries the marker. Its label isn't a safe
		// needle: rows truncate it, and two agents can share a name.
		return lineContaining(content, pickerFilterRowMarker)
	case ModeSettings:
		if m.settingsCursor < len(settingsRows) {
			return lineContaining(content, settingsRowMarker+settingsRows[m.settingsCursor].label)
		}
	case ModeSearch:
		if m.searchCursor < len(m.searchResults) {
			return lineContaining(content, searchRowMarker+m.searchResults[m.searchCursor].Name)
		}
	}
	return -1
}

// themePickerFooter mirrors projectPickerFooter's width-tiered approach.
func (m *Model) themePickerFooter() string {
	full := "↑↓ theme  a appearance  enter save  esc cancel"
	short := "esc cancel  enter save"
	controls := full
	if lipgloss.Width(controls) > m.overlayWidth(formHintWidth) {
		controls = short
	}
	return muteStyle.Render(controls)
}

// renderOverlay constrains dialog content to the current terminal and gives
// it a persistent vertical viewport. footer remains visible while content
// scrolls; focusedLine is automatically revealed only after focus/size/mode
// changes so explicit scrolling is not immediately undone on the next frame.
func (m *Model) renderOverlay(content, footer string, focusedLine int) string {
	content = m.compactOverlayContent(content)

	// Every overlay shows flash feedback: a flash set while one is open (a
	// create that failed under a second form, say) would otherwise never
	// reach the screen.
	if line := m.flashLine(m.overlayWidth(formHintWidth)); line != "" {
		if footer != "" {
			line += "\n" + footer
		}
		footer = line
	}

	maxWidth := m.overlayWidth(formHintWidth)
	contentWidth := lipgloss.Width(content)
	if fw := lipgloss.Width(footer); fw > contentWidth {
		contentWidth = fw
	}
	if contentWidth > maxWidth {
		contentWidth = maxWidth
	}
	if contentWidth < 1 {
		contentWidth = 1
	}

	availableHeight := m.height - overlayBox.GetVerticalFrameSize()
	if availableHeight < 1 {
		availableHeight = 1
	}
	footerHeight := 0
	separatorHeight := 0
	if footer != "" && availableHeight >= 2 {
		footerHeight = lipgloss.Height(footer)
		if footerHeight > availableHeight-1 {
			footerHeight = availableHeight - 1
			footer = lastLines(footer, footerHeight)
		}
		if availableHeight-footerHeight >= 2 {
			separatorHeight = 1
		}
	}
	contentHeight := availableHeight - footerHeight - separatorHeight
	if contentHeight < 1 {
		contentHeight = 1
	}
	if h := lipgloss.Height(content); h < contentHeight {
		contentHeight = h
	}
	if contentHeight < 1 {
		contentHeight = 1
	}

	m.overlayViewport.Width = contentWidth
	m.overlayViewport.Height = contentHeight
	m.overlayViewport.SetContent(content)

	if focusedLine >= 0 && (m.overlayMode != m.mode || m.overlayFocus != focusedLine) {
		// Keep the focused row visible at every height. Reserve one row above
		// it only when the viewport is tall enough; margins must never move
		// the focus itself outside a one- or two-row viewport.
		contextAbove := 0
		if contentHeight >= 3 {
			contextAbove = 1
		}
		m.overlayViewport.SetYOffset(focusedLine - contextAbove)
	}
	m.overlayMode = m.mode
	m.overlayFocus = focusedLine

	body := m.overlayViewport.View()
	if footerHeight > 0 {
		// One newline joins the viewport and footer as adjacent rows; any
		// separator height represents additional blank rows between them.
		body += strings.Repeat("\n", separatorHeight+1)
		body += lipgloss.NewStyle().
			MaxWidth(contentWidth).
			MaxHeight(footerHeight).
			Render(footer)
	}
	box := overlayBox.Render(body)
	placed := lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	return lipgloss.NewStyle().MaxWidth(m.width).MaxHeight(m.height).Render(placed)
}

func (m *Model) View() string {
	// One backend read per pass — see allSessions. View runs after Update
	// and may see backend changes a tea.Cmd landed in between, so it takes
	// its own snapshot rather than reusing Update's.
	m.invalidateSessions()
	if m.width == 0 {
		return "starting…"
	}
	if m.mode == ModeMultiView {
		return m.renderMultiView()
	}
	base := m.renderListView()

	switch m.mode {
	case ModeNewForm:
		content := m.compactOverlayContent(m.renderNewForm())
		footer := m.formFooter(m.newFormFieldHint(), "tab/↑↓ fields  ←→ choose  enter  esc cancel", m.newFormErr)
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeConfirmDelete:
		if m.batchIDs != nil {
			content, footer := m.renderBatchConfirm()
			return m.renderOverlay(content, footer, -1)
		}
		return m.renderOverlay(m.renderConfirm(), "", -1)
	case ModeNewProject:
		content := m.compactOverlayContent(m.renderNewProject())
		footer := m.formFooter(projFormFieldHints[m.projForm.focus], "tab/↑↓  ←→ choose  enter save  esc cancel", m.projForm.err)
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeConfirmDeleteProject:
		return m.renderOverlay(m.renderConfirmDeleteProject(), "", -1)
	case ModeProjectInitChoice:
		return m.renderOverlay(m.renderProjectInitChoice(), "", -1)
	case ModeTagForm:
		content := m.compactOverlayContent(m.renderTagForm())
		footer := m.formFooter(tagFormFieldHints[m.tagForm.focus], "tab/↑↓ fields  enter save  esc cancel", "")
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeFolderForm:
		content := m.compactOverlayContent(m.renderFolderForm())
		return m.renderOverlay(content, m.formFooter("", "enter save  esc cancel", ""), m.focusedOverlayLine(content))
	case ModeConfirmDeleteFolder:
		return m.renderOverlay(m.renderConfirmDeleteFolder(), "", -1)
	case ModeFolders:
		content := m.compactOverlayContent(m.renderFolders())
		return m.renderOverlay(content, m.foldersFooter(), m.focusedOverlayLine(content))
	case ModeHelp:
		return m.renderOverlay(m.renderHelp(), m.helpFooter(), -1)
	case ModeWhatsNew:
		return m.renderOverlay(m.renderWhatsNew(), m.whatsNewFooter(), -1)
	case ModeEditSession:
		content := m.compactOverlayContent(m.renderEditSession())
		footer := m.formFooter(
			editSessionFieldHints[m.sessionForm.focus],
			"tab fields  ←→ change  enter save  esc cancel",
			m.sessionForm.err,
		)
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeStartFresh:
		content := m.compactOverlayContent(m.renderStartFresh())
		footer := m.formFooter("", "↑↓ choose  enter start  esc cancel", "")
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeEditProject:
		content := m.compactOverlayContent(m.renderEditProject())
		footer := m.formFooter(editProjectFieldHints[m.projForm.focus], "tab/↑↓  ←→ change  enter save  esc cancel", m.projForm.err)
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeProjectPicker:
		content := m.compactOverlayContent(m.renderProjectPicker())
		footer := m.projectPickerFooter()
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeThemePicker:
		content := m.compactOverlayContent(m.renderThemePicker())
		return m.renderOverlay(content, m.themePickerFooter(), m.focusedOverlayLine(content))
	case ModePickerFilter:
		content := m.compactOverlayContent(m.renderPickerFilter())
		footer := m.pickerFilterFooter()
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeSettings:
		content := m.compactOverlayContent(m.renderSettings())
		footer := m.settingsFooter()
		return m.renderOverlay(content, footer, m.focusedOverlayLine(content))
	case ModeSearch:
		content := m.compactOverlayContent(m.renderSearch())
		return m.renderOverlay(content, m.searchFooter(), m.focusedOverlayLine(content))
	}
	return base
}

// renderListView renders the classic single-project list+detail body (header
// + list/detail body + footer), picking side-by-side or stacked layout based
// on m.width same as always. Used directly for ModeList, and reused by
// ModeMultiView's single-panel special case (see renderMultiView) so a lone
// project looks exactly like the classic view instead of a cramped one-panel
// multi-view box.
func (m *Model) renderListView() string {
	header := m.renderHeader()
	footer := m.renderFooter()

	// -2 accounts for panelBorder's top/bottom border lines, which sit
	// outside the Height() passed to it below.
	bodyHeight := m.height - lipgloss.Height(header) - lipgloss.Height(footer) - 2
	if bodyHeight < 5 {
		bodyHeight = 5
	}

	var body string
	var hits []linkHit
	var rows []rowHit
	var headers []folderHit
	var detailHits []linkHit
	var detailX, detailY, listWidth int
	// Below this width a side-by-side list+detail split leaves too little
	// room for either panel (common on phone-sized SSH clients), so stack
	// them instead.
	if m.width < narrowWidthBreak {
		panelW := m.width - 2
		if panelW < 20 {
			panelW = 20
		}

		// Both panes share a single outer border in this layout (rather than
		// each getting its own) — two separate bordered boxes stacked with no
		// gap between them doubled up into a heavy-looking rule, when a
		// single thin separator says the same thing. That single reserved
		// row is what's subtracted here, instead of a whole second pair of
		// borders. The detail pane's own "DETAIL" title stays hidden (see
		// compactScreen) — the separator marks the boundary instead.
		listWidth = panelW
		avail := bodyHeight - 1
		if avail < 2*minStackedPaneHeight {
			// Not enough room for a meaningful split — most likely a mobile
			// keyboard eating a big chunk of the screen. Give the list the
			// whole area instead of squeezing both panes down to a sliver;
			// this is the same threshold that used to gate the old fixed-
			// fraction split, kept unchanged so the keyboard-showing case
			// still hides the detail pane the way it always has.
			var listContent string
			listContent, hits, rows, headers = m.renderList(panelW-2, bodyHeight)
			body = panelBorder.Width(panelW).Height(bodyHeight).Render(listContent)
		} else {
			// detailH is sized around the tallest the detail panel could
			// ever need to be (fields, wrapped prompt, closing cowsay art) —
			// same approach as renderMultiPanel's own split — rather than
			// the selected session's own height. Sizing off the actual
			// selection used to starve detail down to a few clipped lines
			// (hiding its closing cow) whenever there were more sessions
			// than fit, and later, once that was fixed by measuring the
			// selection's real content, moving the cursor to a
			// shorter/taller session changed listH out from under the list's
			// own scroll position, making the cursor appear to jump. Sizing
			// off the worst case instead keeps the split fixed for a given
			// width, so only width (or compact mode) ever moves it.
			detailH := m.maxDetailContentHeight(panelW - 2)
			if maxDetailH := avail - minStackedListRows; detailH > maxDetailH {
				detailH = maxDetailH
			}
			if detailH < minStackedPaneHeight {
				detailH = minStackedPaneHeight
			}
			listH := avail - detailH
			var listContent string
			listContent, hits, rows, headers = m.renderList(panelW-2, listH)
			var detailContent string
			detailContent, detailHits = m.renderDetail(panelW-2, detailH)
			separator := lipgloss.NewStyle().Foreground(colBorder).Render(strings.Repeat("─", panelW-2))
			combined := lipgloss.JoinVertical(lipgloss.Left, listContent, separator, detailContent)
			detailX = panelBorder.GetBorderLeftSize() + panelBorder.GetPaddingLeft()
			detailY = lipgloss.Height(header) + panelBorder.GetBorderTopSize() + listH + 1
			body = panelBorder.Width(panelW).Height(bodyHeight).Render(combined)
		}
	} else {
		listW := 42
		if m.width-listW < 30 {
			listW = m.width / 2
		}
		if listW < 20 {
			listW = 20
		}
		// Each panel's border adds 2 columns beyond the width passed to
		// Width(), so the two panels together need 4 columns reserved, not 2.
		detailW := m.width - listW - 4
		if detailW < 20 {
			detailW = 20
		}

		// bodyHeight already excludes the panel's two border rows (the -2
		// where it's computed above); subtracting again here left two blank
		// filler rows per panel and clipped link hits near the bottom.
		listWidth = listW
		var listContent string
		listContent, hits, rows, headers = m.renderList(listW-2, bodyHeight)
		left := panelBorder.Width(listW).Height(bodyHeight).Render(listContent)
		var detailContent string
		detailContent, detailHits = m.renderDetail(detailW-2, bodyHeight)
		right := panelBorder.Width(detailW).Height(bodyHeight).Render(detailContent)
		detailX = lipgloss.Width(left) + panelBorder.GetBorderLeftSize() + panelBorder.GetPaddingLeft()
		detailY = lipgloss.Height(header) + panelBorder.GetBorderTopSize()
		body = lipgloss.JoinHorizontal(lipgloss.Top, left, right)
	}

	m.updateLinkHits(header, hits, detailHits, detailX, detailY, rows, headers, listWidth)

	base := lipgloss.JoinVertical(lipgloss.Left, header, body, footer)
	// Very small terminal sizes can be shorter/narrower than the fixed
	// header and footer combined. Never emit more rows or columns than the
	// terminal reported, otherwise terminal viewport panning can hide the
	// top/side of the list.
	base = lipgloss.NewStyle().MaxHeight(m.height).MaxWidth(m.width).Render(base)
	return base
}

// headerCowArt returns the small critter shown in the header: the normal
// face-on cow, or — while viewing the archived list — the barn it's put out
// to, echoing the core's own "in the barn" label for a parked
// session. mirrored picks the narrow layout's right-facing cow orientation;
// the barn has no facing direction, so it's the same either way. Unlike the
// cow, the barn doesn't reflect eyes/session state — archived sessions are
// effectively always parked, so there's nothing worth distinguishing there.
func headerCowArt(eyes string, archived, mirrored bool) string {
	if !archived {
		if mirrored {
			return "  ^__^\n_/(" + eyes + ")\n \\(__)"
		}
		return "  ^__^\n  (" + eyes + ")\\_\n  (__)\\ )"
	}
	return " (___) \n ) U ( \n(  |  )\n || || "
}

func (m *Model) renderHeader() string {
	eyes := "oo"
	var view sessionview.View
	haveCursor := len(m.sessions) > 0 && m.cursor < len(m.sessions)
	if haveCursor {
		view = m.viewFor(m.sessions[m.cursor].ID)
		eyes = stateEyes(view.State)
	}

	var left string
	if m.width >= narrowWidthBreak {
		left = cowStyle.Render(headerCowArt(eyes, m.showArchived, false))
	} else {
		// Mirrored to face right, toward the quip, instead of the wide
		// layout's left-facing cow — there's no wordmark to face here.
		cow := cowStyle.Render(headerCowArt(eyes, m.showArchived, true))
		left = cow
		if haveCursor {
			quipWidth := m.width - lipgloss.Width(cow) - 5
			if quipWidth > 3 {
				quip := muteStyle.Render(truncateToWidth(view.Quip, quipWidth))
				left = lipgloss.JoinHorizontal(lipgloss.Center, cow, "  ", quip)
			}
		}
	}

	remaining := m.width - 2 - lipgloss.Width(left)
	if remaining < 0 {
		remaining = 0
	}

	// The active project name and the "multi view" label both used to sit
	// here, but the picker (/) already shows/switches projects, and
	// ModeMultiView's own panel titles already name each project — this slot
	// only earns its keep for the zero-projects hint, pointing a first-time
	// user at the picker instead of leaving the header blank with no other
	// affordance to add one. Real multi-panel rendering can't reach this
	// with zero projects (multiViewPanelCount is 0, so renderMultiView
	// delegates to this same renderListView path instead) — so there's no
	// mode to exclude here anymore.
	var right string
	if len(m.projects) == 0 && remaining > 2 {
		right = muteStyle.Render(truncateToWidth("/ projects", remaining))
	} else if m.width >= narrowWidthBreak {
		// Narrower than this, the quota moves to the footer (hintRowWithVersion).
		right = m.fitUsage(remaining)
	}

	// Tabs that don't fit are clipped rather than allowed to widen the row
	// past the terminal's actual columns — expanding remaining to fit them
	// pushed the header past m.width instead.
	rightCol := lipgloss.NewStyle().Width(remaining).MaxWidth(remaining).Align(lipgloss.Right).Render(right)
	row := lipgloss.JoinHorizontal(lipgloss.Center, left, rightCol)
	return lipgloss.NewStyle().Padding(0, 1).Render(row)
}

// renderFooter always returns exactly two lines — a message row (blank when
// there's no flash) and a hints row — so the overall layout height never
// changes between frames. Both rows are truncated rather than word-wrapped;
// letting them grow to variable heights previously caused the body/footer
// split to jitter across renders, which could leave stale content on screen
// or push the hints row out of view.
func (m *Model) renderFooter() string {
	// The footer advertises a single entry point — the full command reference
	// lives behind ?:help. Left-aligned to line up with the header and panels.
	// subtract 2 for the footer's horizontal padding (Padding(0,1) = 1 each side)
	inner := m.width - 2
	hint := helpKeyStyle.Foreground(colAccent).Render("?") + helpDescStyle.Render(" help")
	if n := len(m.marked); n > 0 {
		// Marks survive switching projects, so count them all, not just the
		// visible rows' — the dialog on d deletes every one.
		hint += "  " + dangerStyle.Render(fmt.Sprintf("✗ %d marked", n))
	}
	hintRow := m.hintRowWithVersion(hint, inner)

	message := m.flashLine(inner)
	if message == "" && m.tmuxConfigWarning {
		message = errorFlashStyle.Width(inner).MaxHeight(2).
			Render("Tmux setup incomplete.\nRun moomux check-tmux on the host.")
	}
	messageRow := lipgloss.NewStyle().Width(inner).Render(message)

	rows := lipgloss.JoinVertical(lipgloss.Left, messageRow, hintRow)
	return footerStyle.Width(m.width).Render(rows)
}

// hintRowWithVersion places hint on the left and the app version flush
// against the bottom-right corner of the screen, with the Claude quota
// between them on a terminal too narrow for the header to hold it. Each
// gives up detail a step at a time rather than truncating mid-word, in
// this order of worth: the quota's numbers, then an available update, then
// the quota's countdowns, then the bare version string.
func (m *Model) hintRowWithVersion(hint string, width int) string {
	usages := []string{""}
	if m.width < narrowWidthBreak {
		if c := m.usageCandidates(); c != nil {
			usages = c
		}
	}
	type pair struct{ usage, version string }
	var order []pair
	vc := []string{}
	if m.Version != "" {
		vc = m.versionCandidates()
	}
	if len(vc) > 1 { // an update is available: its notice outranks countdowns
		for _, v := range vc[:len(vc)-1] {
			for _, u := range usages {
				order = append(order, pair{u, v})
			}
		}
	}
	plain := []string{""}
	if len(vc) > 0 {
		plain = []string{vc[len(vc)-1], ""}
	}
	for _, u := range append(usages, "") {
		for _, v := range plain {
			order = append(order, pair{u, v})
		}
	}
	for _, p := range order {
		mid := ""
		if p.usage != "" {
			mid = "  " + p.usage
		}
		version := helpDescStyle.Render(p.version)
		gap := width - lipgloss.Width(hint) - lipgloss.Width(mid) - lipgloss.Width(version)
		if gap >= 1 || (p.version == "" && gap >= 0) {
			return hint + mid + strings.Repeat(" ", max(gap, 0)) + version
		}
	}
	return lipgloss.NewStyle().Width(width).Render(hint)
}

// versionCandidates returns footer version text from most to least detailed,
// so hintRowWithVersion can fall back as terminal width shrinks instead of
// truncating mid-word. Only one candidate when there's no update to report.
func (m *Model) versionCandidates() []string {
	current := "v" + m.Version
	if m.UpdateVersion == "" {
		return []string{current}
	}
	available := current + " → v" + m.UpdateVersion
	if m.UpdateSteps != "" {
		return []string{available + " (u for steps)", available + " (u: steps)", available, current}
	}
	return []string{available + " (u to update)", available, current}
}

// flashLine renders the current flash message styled by kind (or "" if
// there's nothing to show), truncated to width. Shared by renderFooter and
// any overlay — like the project picker — that needs to surface flash
// feedback (e.g. an error blocking an action) without leaving its dialog:
// overlays render via renderOverlay instead of the base view, so a flash set
// while one is open would otherwise never reach the screen.
func (m *Model) flashLine(width int) string {
	if m.flash == "" {
		return ""
	}
	flashStyle := infoFlashStyle
	prefix := "✓ "
	if m.flashKind == "error" {
		flashStyle = errorFlashStyle
		prefix = "✖ "
	}
	// Wrapped, not truncated — flashes carry backend errors (git, tmux) whose
	// useful half is at the end. Capped at flashMaxLines so a pathological
	// one can't push the list off the screen; both callers measure the
	// rendered height, so the extra rows are accounted for.
	// u's upgrade steps are known text, and every line is a command to copy.
	maxLines := flashMaxLines
	if m.showingUpdateSteps() {
		maxLines = 0
	}
	return flashStyle.Width(width).MaxHeight(maxLines).Render(prefix + m.flash)
}
