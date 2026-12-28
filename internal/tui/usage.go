package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/erickgnclvs/moomux/internal/usage"
)

// agentUsageCandidates renders one agent's quota
// from most to least detailed (with a trailing "used", then without, then
// without countdowns), so a caller can take the first that fits instead of
// clipping it mid-word. Nil when there's nothing to draw — the core omits
// usage for everyone not running agent-usage.
//
// Everything here is served: which windows are headline, their level and
// display name. The TUI only filters (headline windows, plus any other one
// that has reached warn) and formats the countdown, which the core leaves to
// clients because it changes every minute. Same line as the Mac and iPhone
// apps' UsageLine.
func (m *Model) agentUsageCandidates(u *usage.Usage, agent string) []string {
	if u == nil {
		return nil
	}
	if u.Status == "signed_out" {
		return []string{muteStyle.Render(agent + " signed out")}
	}
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	// Windows that reset together share one countdown, printed after the
	// group's last window. Grouped by the phrase, not the timestamp: the
	// server stamps the week and its carve-outs a second apart.
	type group struct {
		left    string
		windows []string
	}
	var groups []group
	for _, w := range u.Windows {
		if !w.Headline && w.Level == "ok" {
			continue
		}
		// The name is the label and the number the reading, so the number
		// carries the weight and the level's colour.
		style := infoFlashStyle
		switch {
		case u.Status == "stale":
			// Old numbers in warning colours would read as current.
			style = muteStyle.Bold(true)
		case w.Level == "critical":
			style = errorFlashStyle
		case w.Level == "warn":
			style = warnStyle
		}
		text := muteStyle.Render(w.Name+" ") + style.Render(fmt.Sprintf("%d%%", w.Percent))
		left := countdown(w.ResetsAt, now)
		i := slices.IndexFunc(groups, func(g group) bool { return g.left == left })
		if i < 0 {
			groups = append(groups, group{left: left})
			i = len(groups) - 1
		}
		groups[i].windows = append(groups[i].windows, text)
	}
	if len(groups) == 0 {
		return nil
	}
	var full, short []string
	for _, g := range groups {
		windows := strings.Join(g.windows, "  ")
		short = append(short, windows)
		if g.left != "" {
			windows += " " + muteStyle.Render("↻"+g.left)
		}
		full = append(full, windows)
	}
	suffix := ""
	if u.Status == "stale" {
		suffix = muteStyle.Render(" · stale")
	}
	// "used" is said once per line, not per window, and is the first detail
	// to go when space is short.
	return []string{
		strings.Join(full, "  ") + muteStyle.Render(" used") + suffix,
		strings.Join(full, "  ") + suffix,
		strings.Join(short, "  ") + suffix,
	}
}

// usageCandidates is the usage line, most detailed first. Claude alone is
// agentUsageCandidates as-is; with Codex or Antigravity too, each agent is
// named, which does "used"'s job, and the agents close ranks before the line
// falls back to bare headline numbers. Local token totals are served but not
// drawn.
func (m *Model) usageCandidates() []string {
	type usageAgent struct {
		name       string
		u          *usage.Usage
		candidates []string
		resets     string
	}
	agents := []usageAgent{
		{name: "Claude", u: m.usage, candidates: m.agentUsageCandidates(m.usage, "claude"), resets: resetSummary(m.usage)},
		{name: "Codex", u: m.codexUsage, candidates: m.agentUsageCandidates(m.codexUsage, "codex"), resets: resetSummary(m.codexUsage)},
		{name: "Antigravity", u: m.antigravityUsage, candidates: m.agentUsageCandidates(m.antigravityUsage, "antigravity"), resets: resetSummary(m.antigravityUsage)},
	}
	others := agents[1].candidates != nil || agents[1].resets != "" || agents[2].candidates != nil || agents[2].resets != ""
	var result []string
	hasResets := false
	for _, ag := range agents {
		if ag.resets != "" {
			hasResets = true
			break
		}
	}
	if !others {
		a, claudeResets := agents[0].candidates, agents[0].resets
		if hasResets {
			if a == nil {
				return []string{"Claude " + claudeResets}
			}
			result = withResetSummary(a, claudeResets)
		}
		return append(result, a...)
	}

	var withResets, plain []usageEntry
	for _, ag := range agents {
		if ag.candidates != nil || ag.resets != "" {
			withResets = append(withResets, usageEntry{name: ag.name, u: ag.u, c: withResetSummary(ag.candidates, ag.resets)})
		}
		if ag.candidates != nil {
			plain = append(plain, usageEntry{name: ag.name, u: ag.u, c: ag.candidates})
		}
	}
	if hasResets {
		result = combineUsageCandidates(withResets)
	}
	result = append(result, combineUsageCandidates(plain)...)

	var minimal []string
	for _, ag := range agents {
		if ag.u == nil {
			continue
		}
		var values []string
		for _, w := range ag.u.Windows {
			if w.Headline {
				label := w.Name
				if w.Kind == "weekly_all" || label == "Week" {
					label = "7d"
				}
				values = append(values, fmt.Sprintf("%s%d%%", label, w.Percent))
			}
		}
		if ag.u.Status == "signed_out" {
			values = append(values, "signed out")
		}
		if ag.u.Status == "stale" {
			values = append(values, "stale")
		}
		if len(values) > 0 {
			minimal = append(minimal, ag.name+" "+strings.Join(values, " "))
		}
	}
	if len(minimal) > 0 {
		result = append(result, strings.Join(minimal, " "))
	}
	return result
}

type usageEntry struct {
	name string
	u    *usage.Usage
	c    []string
}

func combineUsageCandidates(agents []usageEntry) []string {
	if len(agents) == 0 {
		return nil
	}
	if len(agents) == 1 && agents[0].name == "Claude" {
		return agents[0].c
	}
	var result []string
	for i := 1; i <= 2; i++ {
		var parts []string
		for _, ag := range agents {
			if len(ag.c) == 0 {
				continue
			}
			c := ag.c[min(i, len(ag.c)-1)]
			if ag.u.Status == "signed_out" {
				c = muteStyle.Render("signed out")
			}
			parts = append(parts, ag.name+" "+c)
		}
		result = append(result, strings.Join(parts, muteStyle.Render("  │  ")))
	}
	// Single spacing keeps the styling and warnings on a narrow footer.
	return append(result, strings.ReplaceAll(result[1], "  ", " "))
}

func withResetSummary(candidates []string, summary string) []string {
	if summary == "" {
		return candidates
	}
	if len(candidates) == 0 {
		return []string{muteStyle.Render(summary)}
	}
	result := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, candidate+muteStyle.Render(" · "+summary))
	}
	return result
}

func resetSummary(u *usage.Usage) string {
	if u == nil || u.Status != "ok" || u.LimitResets == nil || u.LimitResets.AvailableCount <= 0 {
		return ""
	}
	resets := u.LimitResets
	summary := fmt.Sprintf("%d reset", resets.AvailableCount)
	if resets.AvailableCount > 1 {
		summary += "s"
	}
	if resets.RedeemableCount != nil {
		summary += fmt.Sprintf(" (%d ready)", *resets.RedeemableCount)
	}
	return summary
}

// fitUsage is the most detailed usage candidate no wider than width, or "".
func (m *Model) fitUsage(width int) string {
	for _, c := range m.usageCandidates() {
		if lipgloss.Width(c) <= width {
			return c
		}
	}
	return ""
}

// countdown formats the time until an RFC 3339 reset as "<1m", "41m",
// "2h41m" or "6d", or "" when it's missing, unparseable or already past.
func countdown(resetsAt string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, resetsAt)
	if err != nil {
		return ""
	}
	d := t.Sub(now)
	switch {
	case d <= 0:
		return ""
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours())/24)
}
