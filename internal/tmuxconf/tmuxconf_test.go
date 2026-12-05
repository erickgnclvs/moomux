package tmuxconf

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type checkRunner struct {
	output string
	err    error
}

func (r checkRunner) Run(_ ...string) (string, error) {
	return r.output, r.err
}

func TestCheck(t *testing.T) {
	const configured = `allow-passthrough all
extended-keys always
terminal-features[0] xterm*:clipboard:extkeys:focus
mouse on
set-clipboard on
history-limit 100000
base-index 1
pane-base-index 1
`
	for _, tt := range []struct {
		name, output string
		want         []string
	}{
		{"complete", configured, nil},
		{"older setup", strings.ReplaceAll(configured, "set-clipboard on", "set-clipboard external"),
			[]string{"set-clipboard: external (expected on)"}},
		{"missing option", strings.ReplaceAll(configured, "allow-passthrough all\n", ""),
			[]string{"allow-passthrough: missing or unsupported (expected on)"}},
		{"multiple mismatches", `extended-keys off
terminal-features[0] screen*:extkeys
terminal-features[1] xterm*:clipboard
allow-passthrough on
mouse off
set-clipboard on
history-limit 2000
base-index 0
pane-base-index 0
`, []string{
			"extended-keys: off (expected on)",
			"mouse: off (expected on)",
			"history-limit: 2000 (expected at least 50000)",
			"base-index: 0 (expected 1)",
			"pane-base-index: 0 (expected 1)",
			"terminal-features: no extkeys entry for xterm*",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Check(checkRunner{output: tt.output})
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Check() = %v, %v; want %v, nil", got, err, tt.want)
			}
		})
	}
}

func TestCheckUnavailableServer(t *testing.T) {
	exitErr := errors.New("exit status 1")
	got, err := Check(checkRunner{output: "no server running\n", err: exitErr})
	if got != nil || !errors.Is(err, exitErr) || !strings.Contains(err.Error(), "no server running") {
		t.Fatalf("Check() = %v, %v; want tmux's server error", got, err)
	}
}

func TestAlreadyAppliedMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tmux.conf")
	if AlreadyApplied(path) {
		t.Fatal("expected false for a nonexistent file")
	}
}

func TestApplyThenAlreadyApplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tmux.conf")
	if err := os.WriteFile(path, []byte("set -g status off\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if AlreadyApplied(path) {
		t.Fatal("expected false before Apply")
	}
	if err := Apply(path); err != nil {
		t.Fatal(err)
	}
	if !AlreadyApplied(path) {
		t.Fatal("expected true after Apply")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "set -g status off") {
		t.Fatal("Apply must not clobber existing content")
	}
	if !strings.Contains(string(data), "set -g mouse on") {
		t.Fatal("Apply must append the recommended snippet")
	}
}

func TestApplyCreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "tmux.conf")
	if err := Apply(path); err != nil {
		t.Fatal(err)
	}
	if !AlreadyApplied(path) {
		t.Fatal("expected true after Apply on a fresh file")
	}
}

func TestAlreadyAppliedDetectsManualEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tmux.conf")
	content := "set -g status off\n\n" + Marker + "\nset -g mouse on\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if !AlreadyApplied(path) {
		t.Fatal("expected true when the user already added the marker manually")
	}
}
