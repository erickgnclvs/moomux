package tui

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/whatsnew"
)

func TestCountdown(t *testing.T) {
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	for in, want := range map[string]string{
		at(41 * time.Minute):             "41m",
		at(2*time.Hour + 5*time.Minute):  "2h05m",
		at(6*24*time.Hour + 3*time.Hour): "6d",
		at(-time.Minute):                 "",
		at(30 * time.Second):             "<1m",
		"":                               "",
		"not a time":                     "",
	} {
		if got := countdown(in, now); got != want {
			t.Errorf("countdown(%q) = %q, want %q", in, got, want)
		}
	}
}

func usageModel(u *usage.Usage, width int) *Model {
	m := layoutTestModel(1)
	m.width = width
	m.usage = u
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	return m
}

func plainUsage(m *Model) []string {
	var out []string
	for _, c := range m.usageCandidates() {
		out = append(out, ansi.Strip(c))
	}
	return out
}

func TestUsageCandidates(t *testing.T) {
	windows := []usage.Window{
		{Name: "5h", Percent: 41, ResetsAt: "2026-10-03T12:41:00Z", Level: "ok", Headline: true},
		{Name: "Week", Percent: 83, Level: "warn", Headline: true},
		{Name: "Fable", Percent: 96, Level: "critical"},
		{Name: "Opus", Percent: 12, Level: "ok"}, // not headline, not warn: hidden
	}
	got := plainUsage(usageModel(&usage.Usage{Status: "ok", Windows: windows}, 100))
	want := []string{"5h 41% ↻41m  Week 83%  Fable 96% used", "5h 41% ↻41m  Week 83%  Fable 96%", "5h 41%  Week 83%  Fable 96%"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("ok = %q, want %q", got, want)
	}

	// The week and its carve-out, stamped a second apart, share one countdown
	// after the last of them; a window resetting at another time keeps its own.
	grouped := []usage.Window{
		{Name: "Week", Percent: 83, ResetsAt: "2026-10-09T13:59:59Z", Level: "warn", Headline: true},
		{Name: "5h", Percent: 41, ResetsAt: "2026-10-03T14:41:00Z", Level: "ok", Headline: true},
		{Name: "Fable", Percent: 96, ResetsAt: "2026-10-09T14:00:00Z", Level: "critical"},
	}
	got = plainUsage(usageModel(&usage.Usage{Status: "ok", Windows: grouped}, 100))
	if want := "Week 83%  Fable 96% ↻6d  5h 41% ↻2h41m used"; got[0] != want {
		t.Errorf("grouped = %q, want %q", got[0], want)
	}

	got = plainUsage(usageModel(&usage.Usage{Status: "stale", Windows: windows}, 100))
	if len(got) != 3 || !strings.HasSuffix(got[0], " · stale") || !strings.HasSuffix(got[2], " · stale") {
		t.Errorf("stale = %q, want all marked stale", got)
	}

	if got := plainUsage(usageModel(&usage.Usage{Status: "signed_out", Windows: []usage.Window{}}, 100)); len(got) != 1 || got[0] != "claude signed out" {
		t.Errorf("signed_out = %q", got)
	}
	if got := usageModel(nil, 100).usageCandidates(); got != nil {
		t.Errorf("no usage = %q, want nothing", got)
	}
	// Only hidden windows: nothing to draw, rather than an empty slot.
	if got := usageModel(&usage.Usage{Status: "ok", Windows: windows[3:]}, 100).usageCandidates(); got != nil {
		t.Errorf("only hidden windows = %q, want nothing", got)
	}
}

// On a narrow terminal the quota rides the footer, gives up its countdowns
// before its numbers, and outranks the version; on a wide one it's in the
// header and the footer is untouched.
func TestFooterUsageFallsBack(t *testing.T) {
	u := &usage.Usage{Status: "ok", Windows: []usage.Window{
		{Name: "5h", Percent: 41, ResetsAt: "2026-10-03T14:41:00Z", Level: "ok", Headline: true},
		{Name: "Week", Percent: 83, Level: "warn", Headline: true},
	}}
	row := func(width int) string {
		m := usageModel(u, width)
		m.Version = "0.5.3"
		return ansi.Strip(m.hintRowWithVersion("? help", width-2))
	}
	for width, want := range map[int][]string{
		60: {"5h 41% ↻2h41m  Week 83%", "v0.5.3"},
		36: {"5h 41% ↻2h41m  Week 83%"}, // version dropped first
		30: {"5h 41%  Week 83%"},        // then the countdown
		20: {"? help", "v0.5.3"},        // then the quota, before clipping
	} {
		got := row(width)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("width %d: footer %q, want %q", width, got, w)
			}
		}
		if width < 40 && width > 20 && strings.Contains(got, "v0.5.3") {
			t.Errorf("width %d: footer %q kept the version over the quota", width, got)
		}
		if lipgloss.Width(got) > width-2 {
			t.Errorf("width %d: footer %q overflows", width, got)
		}
	}
	if got := row(100); strings.Contains(got, "41%") {
		t.Errorf("wide footer %q should leave the quota to the header", got)
	}
}

// An available update outranks the quota's countdowns on a narrow footer,
// but never its numbers.
func TestFooterUpdateNoticeOutranksCountdowns(t *testing.T) {
	u := &usage.Usage{Status: "ok", Windows: []usage.Window{
		{Name: "5h", Percent: 41, ResetsAt: "2026-10-03T14:41:00Z", Level: "ok", Headline: true},
		{Name: "Week", Percent: 83, ResetsAt: "2026-10-09T15:00:00Z", Level: "warn", Headline: true},
	}}
	m := usageModel(u, 50)
	m.Version, m.UpdateVersion = "0.5.3", "0.5.4"
	got := ansi.Strip(m.hintRowWithVersion("? help", 48))
	if !strings.Contains(got, "5h 41%  Week 83%") || !strings.Contains(got, "→ v0.5.4") {
		t.Errorf("footer %q, want the quota without countdowns and the update arrow", got)
	}
}

// The error-only snapshot a dropped connection produces (nil Views) must not
// wipe the quota: like everything else, the TUI keeps the last real answer.
func TestUsageSurvivesErrorOnlySnapshot(t *testing.T) {
	m := layoutTestModel(1)
	want := &usage.Usage{Status: "ok", Windows: []usage.Window{}}
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{Views: map[string]sessionview.View{}, Usage: want}})
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{Err: "connection lost"}})
	if m.usage != want {
		t.Errorf("usage after error-only snapshot = %+v, want the last real one", m.usage)
	}
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{Views: map[string]sessionview.View{}}})
	if m.usage != nil {
		t.Errorf("a real snapshot without usage should clear it, got %+v", m.usage)
	}
}

// TestSnapshotUpdateAvailableSetsUpdateVersion: the footer's "v0.5.3 → v0.5.4"
// comes from the core's snapshot, not a poll of the TUI's own.
func TestSnapshotUpdateAvailableSetsUpdateVersion(t *testing.T) {
	m := layoutTestModel(1)
	m.Update(StatusTickMsg{Snap: sessionview.Snapshot{
		Views:           map[string]sessionview.View{},
		UpdateAvailable: &sessionview.UpdateInfo{Current: "0.5.3", Latest: "0.5.4"},
	}})
	if m.UpdateVersion != "0.5.4" {
		t.Fatalf("UpdateVersion = %q, want 0.5.4", m.UpdateVersion)
	}
}

func whatsNewSnap(version string) sessionview.Snapshot {
	return sessionview.Snapshot{
		Views: map[string]sessionview.View{},
		WhatsNew: &whatsnew.Notes{Version: version, Releases: []whatsnew.Release{
			{Version: "0.6.2", Sections: []whatsnew.Section{{Title: "New", Items: []string{"Two"}}}},
			{Version: "0.6.1", Sections: []whatsnew.Section{{Title: "Fixed", Items: []string{"One"}}}},
		}},
	}
}

// TestWhatsNewShowsOncePerUpgrade: the first snapshot with unseen notes opens
// the overlay and records the version; the same version never reopens it.
func TestWhatsNewShowsOncePerUpgrade(t *testing.T) {
	m := layoutTestModel(1)
	m.clientPath = filepath.Join(t.TempDir(), "client.toml")
	m.client.WhatsNewSeen = "0.6.1"

	m.Update(StatusTickMsg{Snap: whatsNewSnap("0.6.2")})
	if m.mode != ModeWhatsNew {
		t.Fatalf("mode = %v, want ModeWhatsNew", m.mode)
	}
	if len(m.whatsNew) != 1 || m.whatsNew[0].Version != "0.6.2" {
		t.Fatalf("shown releases = %+v, want only 0.6.2", m.whatsNew)
	}
	if got, _ := config.LoadClient(m.clientPath); got.WhatsNewSeen != "0.6.2" {
		t.Fatalf("saved WhatsNewSeen = %q, want 0.6.2", got.WhatsNewSeen)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeList {
		t.Fatalf("mode after enter = %v, want ModeList", m.mode)
	}
	m.Update(StatusTickMsg{Snap: whatsNewSnap("0.6.2")})
	if m.mode != ModeList {
		t.Fatalf("a seen version reopened the overlay")
	}
}

// TestWhatsNewOpensFromMultiView: tui.New starts in multi-view, which is where
// a real launch meets the first snapshot; closing must land back there.
func TestWhatsNewOpensFromMultiView(t *testing.T) {
	m := layoutTestModel(1)
	m.clientPath = filepath.Join(t.TempDir(), "client.toml")
	m.mode = ModeMultiView
	m.Update(StatusTickMsg{Snap: whatsNewSnap("0.6.2")})
	if m.mode != ModeWhatsNew {
		t.Fatalf("mode = %v, want ModeWhatsNew", m.mode)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.mode != ModeMultiView {
		t.Fatalf("mode after esc = %v, want ModeMultiView", m.mode)
	}
}

// TestWhatsNewWaitsForTheList: a snapshot that lands while a form is open
// must not yank it away, and must not use up the one chance to show.
func TestWhatsNewWaitsForTheList(t *testing.T) {
	m := layoutTestModel(1)
	m.clientPath = filepath.Join(t.TempDir(), "client.toml")
	m.mode = ModeNewForm
	m.Update(StatusTickMsg{Snap: whatsNewSnap("0.6.2")})
	if m.mode != ModeNewForm || m.client.WhatsNewSeen != "" {
		t.Fatalf("mode = %v, seen = %q; want the form left alone and nothing marked seen", m.mode, m.client.WhatsNewSeen)
	}
	m.mode = ModeList
	m.Update(StatusTickMsg{Snap: whatsNewSnap("0.6.2")})
	if m.mode != ModeWhatsNew {
		t.Fatalf("mode = %v, want ModeWhatsNew once back on the list", m.mode)
	}
}

func TestCodexUsage(t *testing.T) {
	m := usageModel(&usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "Week", Percent: 20, Headline: true}}, Tokens: &usage.Tokens{WindowDays: 30, Input: 1000}}, 100)
	m.codexUsage = &usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "Week", Percent: 62, Headline: true}}, Tokens: &usage.Tokens{WindowDays: 30, Input: 2000}}
	if got := plainUsage(m); got[0] != "Claude Week 20%  │  Codex Week 62%" {
		t.Fatalf("usage = %q", got)
	}
}

func TestAntigravityUsage(t *testing.T) {
	m := usageModel(&usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "Week", Percent: 20, Headline: true}}}, 120)
	m.codexUsage = &usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "Week", Percent: 62, Headline: true}}}
	m.antigravityUsage = &usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "5h", Percent: 45, Headline: true}, {Name: "Week", Kind: "weekly_all", Percent: 11, Headline: true}}}
	got := plainUsage(m)
	if got[0] != "Claude Week 20%  │  Codex Week 62%  │  Antigravity 5h 45%  Week 11%" {
		t.Fatalf("usage[0] = %q", got[0])
	}
	last := got[len(got)-1]
	if last != "Claude 7d20% Codex 7d62% Antigravity 5h45% 7d11%" {
		t.Fatalf("minimal usage = %q", last)
	}

	// Antigravity alone still names itself instead of looking like Claude.
	only := usageModel(nil, 100)
	only.antigravityUsage = m.antigravityUsage
	if got := plainUsage(only); got[0] != "Antigravity 5h 45%  Week 11%" {
		t.Fatalf("antigravity only = %q", got[0])
	}
}

func TestUsageLimitResets(t *testing.T) {
	u := &usage.Usage{
		Status:      "ok",
		Windows:     []usage.Window{{Name: "Week", Percent: 20, Headline: true}},
		LimitResets: &usage.LimitResets{AvailableCount: 2, RedeemableCount: new(0)},
	}
	m := usageModel(u, 100)
	m.codexUsage = &usage.Usage{Status: "ok", LimitResets: &usage.LimitResets{AvailableCount: 1}}
	for width, want := range map[int]string{
		100: "Claude Week 20% · 2 resets (0 ready)  │  Codex 1 reset",
		10:  "Week 20%",
	} {
		if got := ansi.Strip(m.fitUsage(width)); got != want {
			t.Errorf("width %d: usage = %q, want %q", width, got, want)
		}
	}
	m.usage = nil
	if got := ansi.Strip(m.fitUsage(100)); got != "Codex 1 reset" {
		t.Errorf("Codex inventory alone = %q", got)
	}
	m.usage, m.codexUsage = u, nil
	for _, status := range []string{"failed", "stale", "signed_out"} {
		u.Status = status
		if got := ansi.Strip(m.fitUsage(100)); strings.Contains(got, "reset") {
			t.Errorf("%s quota shows reset inventory: %q", status, got)
		}
	}
	u.Status = "ok"
	u.LimitResets.AvailableCount = 0
	if got := ansi.Strip(m.fitUsage(100)); got != "Week 20% used" {
		t.Errorf("zero inventory changes quota line: %q", got)
	}
}

// Token totals are served but not drawn: Claude alone with tokens is the
// same line as without, and tokens with no quota draw nothing.
func TestUsageIgnoresTokens(t *testing.T) {
	windows := []usage.Window{{Name: "5h", Percent: 41, ResetsAt: "2026-10-03T12:41:00Z", Level: "ok", Headline: true}}
	tokens := &usage.Tokens{WindowDays: 30, Input: 5_167_200_000}
	if got := plainUsage(usageModel(&usage.Usage{Status: "ok", Windows: windows, Tokens: tokens}, 100)); got[0] != "5h 41% ↻41m used" {
		t.Errorf("usage[0] = %q", got[0])
	}
	if got := usageModel(&usage.Usage{Status: "idle", Windows: []usage.Window{}, Tokens: tokens}, 100).usageCandidates(); got != nil {
		t.Errorf("tokens only = %q, want nothing", got)
	}
}

func TestCompactUsageKeepsWarningsAndWindowLabels(t *testing.T) {
	m := usageModel(&usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "5h", Percent: 41, Headline: true}, {Name: "Week", Percent: 83, Headline: true}, {Name: "Fable", Percent: 96, Level: "critical"}}, Tokens: &usage.Tokens{WindowDays: 30, Input: 1000}}, 100)
	m.codexUsage = &usage.Usage{Status: "ok", Windows: []usage.Window{{Name: "Week", Percent: 62, Headline: true}}}
	candidates := plainUsage(m)
	if !strings.Contains(candidates[0], "Fable 96%") {
		t.Fatalf("compact candidate hides warning: %q", candidates[0])
	}
	// Before the bare fallback, a single-spaced line keeps the styling and
	// warnings on a ~60-column footer.
	if !slices.Contains(candidates, "Claude 5h 41% Week 83% Fable 96% │ Codex Week 62%") {
		t.Errorf("no tight styled candidate: %q", candidates)
	}
	last := candidates[len(candidates)-1]
	if !strings.Contains(last, "Claude 5h41% 7d83%") || !strings.Contains(last, "Codex 7d62%") {
		t.Fatalf("narrow candidate lacks labels: %q", last)
	}
}
