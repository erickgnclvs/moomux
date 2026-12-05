package tui

import (
	"errors"
	"strings"
	"testing"
)

func TestTmuxConfigStartupWarning(t *testing.T) {
	for _, tt := range []struct {
		name       string
		mismatches []string
		err        error
		want       bool
	}{
		{name: "incomplete", mismatches: []string{"set-clipboard: external (expected on)"}, want: true},
		{name: "complete"},
		{name: "unavailable", err: errors.New("no server running")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestModel(&fakeBackend{tmuxMismatches: tt.mismatches, tmuxCheckErr: tt.err})
			m.Update(m.checkTmux())
			if got := strings.Contains(m.renderFooter(), "Tmux setup incomplete"); got != tt.want {
				t.Fatalf("startup warning shown = %v; want %v", got, tt.want)
			}
		})
	}
}
