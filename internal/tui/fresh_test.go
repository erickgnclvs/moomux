package tui

import (
	"errors"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

func TestStartFreshUsesFocusedParkedSession(t *testing.T) {
	be := &fakeBackend{
		sessions: []session.Session{
			{ID: "alpha:a", Project: "alpha", Name: "a"},
			{ID: "beta:b", Project: "beta", Name: "b", Agent: "codex"},
		},
		freshHint: "tmux attach -t beta-b",
	}
	m := newMultiProjectTestModel(be)
	m.mode, m.multiFocus = ModeMultiView, 1
	m.cfg.ExcludedAgents = []string{"codex", "opencode"}

	run(m, keyRune("F"))
	if m.mode != ModeStartFresh || !slices.Equal(m.freshForm.agents, []string{"claude", "codex", "antigravity"}) ||
		m.freshForm.agents[m.freshForm.cursor] != "codex" {
		t.Fatalf("expected fresh picker on the current agent with other hidden agents omitted; got mode %v, form %+v", m.mode, m.freshForm)
	}
	run(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.mode != ModeMultiView || len(be.freshCalls) != 0 {
		t.Fatalf("cancel: mode = %v, calls = %v", m.mode, be.freshCalls)
	}

	run(m, keyRune("F"))
	run(m, tea.KeyMsg{Type: tea.KeyDown})
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !slices.Equal(be.freshCalls, [][2]string{{"beta:b", "antigravity"}}) || len(be.openCalls) != 0 {
		t.Fatalf("fresh calls = %v, ordinary opens = %v", be.freshCalls, be.openCalls)
	}
	if m.mode != ModeMultiView || !strings.Contains(m.flash, "started fresh in beta:b") || !strings.Contains(m.flash, be.freshHint) {
		t.Fatalf("mode = %v, flash = %q", m.mode, m.flash)
	}
}

func TestStartFreshRefusesLiveSelection(t *testing.T) {
	be := &fakeBackend{sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}}}
	m := newTestModel(be)
	m.views = map[string]sessionview.View{"demo:a": {State: watcher.Unknown}}

	run(m, keyRune("F"))
	if m.mode != ModeList || len(be.freshCalls) != 0 || !strings.Contains(m.flash, "park a with x") {
		t.Fatalf("mode = %v, fresh calls = %v, flash = %q", m.mode, be.freshCalls, m.flash)
	}
}

func TestStartFreshSurfacesCoreRefusal(t *testing.T) {
	be := &fakeBackend{
		sessions: []session.Session{{ID: "demo:a", Project: "demo", Name: "a"}},
		freshErr: errors.New("the session is now live"),
	}
	m := newTestModel(be)

	run(m, keyRune("F"))
	run(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeList || m.flashKind != "error" || !strings.Contains(m.flash, be.freshErr.Error()) || len(be.openCalls) != 0 {
		t.Fatalf("mode = %v, flash = %q (%s), ordinary opens = %v", m.mode, m.flash, m.flashKind, be.openCalls)
	}
}
