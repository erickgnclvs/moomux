package antigravity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func read(t *testing.T, home string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestTrustWorkspaceCreatesFile(t *testing.T) {
	home := t.TempDir()
	if err := TrustWorkspace(home, "/wt/one"); err != nil {
		t.Fatal(err)
	}
	got, _ := read(t, home)["trustedWorkspaces"].([]any)
	if len(got) != 1 || got[0] != "/wt/one" {
		t.Fatalf("trustedWorkspaces = %v", got)
	}
}

func TestTrustWorkspaceAppendsAndKeepsOtherSettings(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const existing = `{"model":"Gemini 3.8 Flash (Medium)","trustedWorkspaces":["/wt/old"]}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := TrustWorkspace(home, "/wt/new"); err != nil {
		t.Fatal(err)
	}
	root := read(t, home)
	if root["model"] != "Gemini 3.8 Flash (Medium)" {
		t.Fatalf("clobbered unrelated settings: %v", root)
	}
	got, _ := root["trustedWorkspaces"].([]any)
	if len(got) != 2 || got[0] != "/wt/old" || got[1] != "/wt/new" {
		t.Fatalf("trustedWorkspaces = %v", got)
	}

	// Idempotent: trusting the same path twice must not duplicate it.
	if err := TrustWorkspace(home, "/wt/new"); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, home)["trustedWorkspaces"].([]any); len(got) != 2 {
		t.Fatalf("re-trust duplicated: %v", got)
	}
}

// TestTrustWorkspaceRefusesUnexpectedShape guards the user's existing
// approvals: if trustedWorkspaces ever holds something other than a list,
// overwriting it would silently un-trust every workspace already there.
func TestTrustWorkspaceRefusesUnexpectedShape(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const existing = `{"trustedWorkspaces":{"/wt/old":true}}`
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := TrustWorkspace(home, "/wt/new"); err == nil {
		t.Fatal("TrustWorkspace = nil, want an error for a non-list trustedWorkspaces")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != existing {
		t.Fatalf("file rewritten despite the error:\n got %s\nwant %s", got, existing)
	}
}

// A settings file holding the literal null decodes to a nil map; writing the
// trusted list into it used to panic.
func TestTrustWorkspaceHandlesNullFile(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := TrustWorkspace(home, "/wt/one"); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, home)["trustedWorkspaces"].([]any); len(got) != 1 {
		t.Fatalf("trustedWorkspaces = %v", got)
	}
}

// Parallel trusts of different workspaces must all land.
func TestTrustWorkspaceConcurrentCallsKeepEveryEntry(t *testing.T) {
	home := t.TempDir()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := TrustWorkspace(home, fmt.Sprintf("/wt/%d", i)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got, _ := read(t, home)["trustedWorkspaces"].([]any); len(got) != 20 {
		t.Fatalf("got %d entries, want 20", len(got))
	}
}

func TestTrustWorkspaceHandlesBOMEmptyAndSymlink(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// UTF-8 BOM + existing setting must round-trip cleanly.
	bom := append([]byte{0xef, 0xbb, 0xbf}, []byte(`{"model":"gemini-4-neon"}`)...)
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), bom, 0o600); err != nil {
		t.Fatal(err)
	}

	realWT := filepath.Join(t.TempDir(), "real-wt")
	if err := os.MkdirAll(realWT, 0o755); err != nil {
		t.Fatal(err)
	}
	linkWT := filepath.Join(t.TempDir(), "link-wt")
	if err := os.Symlink(realWT, linkWT); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(realWT)
	if err != nil {
		t.Fatal(err)
	}

	if err := TrustWorkspace(home, linkWT); err != nil {
		t.Fatal(err)
	}
	root := read(t, home)
	if root["model"] != "gemini-4-neon" {
		t.Fatalf("lost model after BOM read: %v", root)
	}
	got, _ := root["trustedWorkspaces"].([]any)
	if len(got) != 2 || got[0] != linkWT || got[1] != resolved {
		t.Fatalf("trustedWorkspaces = %v, want [%s %s]", got, linkWT, resolved)
	}

	// Empty settings file must also succeed.
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := TrustWorkspace(home, "/wt/empty"); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, home)["trustedWorkspaces"].([]any); len(got) != 1 || got[0] != "/wt/empty" {
		t.Fatalf("empty file trustedWorkspaces = %v", got)
	}
}
