package userscript

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteKeepsTheExecutableBit(t *testing.T) {
	home := t.TempDir()
	if err := Write(home, "", "worktree-create", "new.sh", []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(globalDir(home, "worktree-create"), "new.sh")
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o755 {
		t.Fatalf("new script mode = %v, want 0755 so it runs", info.Mode())
	}
	// A script the user turned off with chmod -x stays off after an edit.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := Write(home, "", "worktree-create", "new.sh", []byte("#!/bin/sh\necho hi\n")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Fatalf("edited script mode = %v, want 0640 kept", info.Mode())
	}
	if got, err := Read(home, "", "worktree-create", "new.sh"); err != nil || string(got) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("Read = %q, %v", got, err)
	}
	list, err := List(home, "")
	if err != nil || len(list) != 1 || list[0].Executable || list[0].Size != 18 {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if err := Delete(home, "", "worktree-create", "new.sh"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("not deleted: %v", err)
	}
}

// Every name a client sends is checked, and the files are reached through
// an os.Root, so neither ".." nor a symlink leaves the userscripts folder.
func TestScriptPathsCannotEscape(t *testing.T) {
	home := t.TempDir()
	outside := filepath.Join(home, "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ project, event, name string }{
		{"", "worktree-create", "../../../secret"},
		{"", "worktree-create", ".hidden"},
		{"", "worktree-create", "a/b"},
		{"", "../..", "secret"},
		{"..", "worktree-create", "x"},
		{"a/b", "worktree-create", "x"},
		{"worktree-create", "worktree-create", "x"},
		{"", "worktree-create", ""},
	} {
		if _, err := Read(home, tc.project, tc.event, tc.name); err == nil {
			t.Errorf("Read(%q, %q, %q) succeeded", tc.project, tc.event, tc.name)
		}
		if err := Write(home, tc.project, tc.event, tc.name, []byte("x")); err == nil {
			t.Errorf("Write(%q, %q, %q) succeeded", tc.project, tc.event, tc.name)
		}
		if err := Delete(home, tc.project, tc.event, tc.name); err == nil {
			t.Errorf("Delete(%q, %q, %q) succeeded", tc.project, tc.event, tc.name)
		}
	}

	dir := globalDir(home, "worktree-create")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.sh")); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(home, "", "worktree-create", "link.sh"); err == nil {
		t.Fatal("read through a symlink out of the folder")
	}
	if err := Write(home, "", "worktree-create", "link.sh", []byte("pwned")); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if list, _ := List(home, ""); len(list) != 0 {
		t.Fatalf("listed an escaping symlink: %+v", list)
	}
	if err := Delete(home, "", "worktree-create", "link.sh"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "secret" {
		t.Fatalf("target changed: %q", got)
	}
	// A symlinked scope folder is refused too.
	if err := os.Symlink(home, filepath.Join(home, ".config", "moomux", "userscripts", "proj")); err != nil {
		t.Fatal(err)
	}
	if err := Write(home, "proj", "worktree-create", "x.sh", []byte("x")); err == nil {
		t.Fatal("wrote through a symlinked project folder")
	}
}

func TestWriteRefusesOversizeScripts(t *testing.T) {
	home := t.TempDir()
	if err := Write(home, "", "worktree-delete", "big.sh", bytes.Repeat([]byte("x"), maxScript+1)); err == nil {
		t.Fatal("wrote an oversize script")
	}
}

func TestMoveProjectRefusesToMerge(t *testing.T) {
	home := t.TempDir()
	if err := MoveProject(home, "a", "b"); err != nil {
		t.Fatalf("no scripts to move should succeed: %v", err)
	}
	writeScript(t, projectDir(home, "a", "worktree-create"), "x.sh", "#!/bin/sh\n")
	writeScript(t, projectDir(home, "b", "worktree-create"), "y.sh", "#!/bin/sh\n")
	if err := MoveProject(home, "a", "b"); err == nil {
		t.Fatal("merged into an existing folder")
	}
	if err := MoveProject(home, "a", "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(projectDir(home, "c", "worktree-create"), "x.sh")); err != nil {
		t.Fatal(err)
	}
}
