package gitwt

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func contextFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := changeRepo(dir).output(args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func contextFixtureRepo(t *testing.T, format string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	dir := t.TempDir()
	contextFixtureGit(t, dir, "init", "-q", "--object-format="+format)
	contextFixtureGit(t, dir, "config", "user.name", "Fixture")
	contextFixtureGit(t, dir, "config", "user.email", "fixture@example.invalid")
	contextFixtureGit(t, dir, "config", "core.autocrlf", "false")
	return dir
}

func contextFixtureWrite(t *testing.T, dir, path, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func contextFixtureCommit(t *testing.T, dir string, paths ...string) string {
	t.Helper()
	contextFixtureGit(t, dir, append([]string{"--literal-pathspecs", "add", "--"}, paths...)...)
	tree := contextFixtureGit(t, dir, "write-tree")
	return contextFixtureGit(t, dir, "commit-tree", tree, "-m", "Context fixture")
}

func expectChangesContextError(t *testing.T, dir string, q ChangeRequest, message string) {
	t.Helper()
	_, err := Changes(dir, q)
	if err == nil || err.Error() != message {
		t.Fatalf("error = %v, want %q", err, message)
	}
}

func TestChangesContextFileContents(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			dir := contextFixtureRepo(t, format)
			contextFixtureWrite(t, dir, "--before.txt", "before ☃\n")
			contextFixtureWrite(t, dir, ":literal", "literal name\n")
			base := contextFixtureCommit(t, dir, "--before.txt", ":literal")
			contextFixtureWrite(t, dir, "--after.txt", "committed\n")
			revision := contextFixtureCommit(t, dir, "--after.txt")
			contextFixtureWrite(t, dir, "--after.txt", "staged\n")
			contextFixtureGit(t, dir, "add", "--", "--after.txt")
			contextFixtureWrite(t, dir, ".gitattributes", "--after.txt text eol=lf\n")
			contextFixtureWrite(t, dir, "--after.txt", "working\r\n")
			indexPath := filepath.Join(dir, ".git", "index")
			index, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}

			for _, tc := range []struct {
				name string
				q    ChangeRequest
				want string
			}{
				{"renamed", ChangeRequest{Base: base, Revision: &revision, OldPath: "--before.txt", Path: "--after.txt"},
					`{"before":"before ☃\n","after":"committed\n"}`},
				{"working", ChangeRequest{Base: base, OldPath: "--before.txt", Path: "--after.txt"},
					`{"before":"before ☃\n","after":"working\n"}`},
				{"literal", ChangeRequest{Base: base, Revision: &base, OldPath: ":literal", Path: ":literal"},
					`{"before":"literal name\n","after":"literal name\n"}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					q := tc.q
					q.Kind = "context"
					result, err := Changes(dir, q)
					if err != nil {
						t.Fatal(err)
					}
					raw, err := json.Marshal(result)
					if err != nil || string(raw) != tc.want {
						t.Fatalf("response = %s (%v), want %s", raw, err, tc.want)
					}
				})
			}
			afterIndex, err := os.ReadFile(indexPath)
			if err != nil || !bytes.Equal(afterIndex, index) {
				t.Fatalf("index changed: %v", err)
			}
		})
	}
}

func TestChangesContextRejectsInvalidPathsAndRevisions(t *testing.T) {
	dir := contextFixtureRepo(t, "sha1")
	contextFixtureWrite(t, dir, "file.txt", "valid\n")
	base := contextFixtureCommit(t, dir, "file.txt")
	valid := ChangeRequest{Kind: "context", Base: base, Revision: &base, Path: "file.txt", OldPath: "file.txt"}
	const invalid = "Invalid context file or revision."
	for _, path := range []string{"", "/file.txt", "..", "../file.txt", "sub/../file.txt", ".", "./file.txt", "sub/./file.txt", "sub//file.txt", "file.txt/", "file\x00.txt"} {
		q := valid
		q.Path = path
		expectChangesContextError(t, dir, q, invalid)
		q = valid
		q.OldPath = path
		expectChangesContextError(t, dir, q, invalid)
	}
	for _, hash := range []string{"", "HEAD", "--help", base[:12], base + "^", base[:39] + "z", strings.Repeat("a", 63)} {
		q := valid
		q.Base = hash
		expectChangesContextError(t, dir, q, invalid)
		q = valid
		q.Revision = &hash
		expectChangesContextError(t, dir, q, invalid)
	}
}

func TestChangesContextWorktreeFiles(t *testing.T) {
	dir := contextFixtureRepo(t, "sha1")
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	contextFixtureWrite(t, dir, "nested/file.txt", "valid\n")
	outside := t.TempDir()
	contextFixtureWrite(t, outside, "file.txt", "outside fixture\n")
	for link, target := range map[string]string{
		"file-link": "nested/file.txt",
		"dir-link":  "nested",
		"external":  outside,
		"dangling":  "missing",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	base := contextFixtureCommit(t, dir, "nested/file.txt", "file-link")
	q := ChangeRequest{Kind: "context", Base: base, OldPath: "nested/file.txt"}
	for _, path := range []string{"missing", "nested", "file-link", "dir-link/file.txt", "external/file.txt", "dangling", "fifo"} {
		t.Run(path, func(t *testing.T) {
			q := q
			q.Path = path
			expectChangesContextError(t, dir, q, "Worktree file is unavailable.")
		})
	}
	// The committed symlink is a blob containing its target name. The worktree
	// file is read normally, including when the registered root is an alias.
	alias := filepath.Join(t.TempDir(), "worktree")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	q.OldPath, q.Path = "file-link", "nested/file.txt"
	got, err := Changes(alias, q)
	if err != nil || got != (changesContext{Before: "nested/file.txt", After: "valid\n"}) {
		t.Fatalf("aliased worktree context = %#v, %v", got, err)
	}

	q.Revision, q.OldPath = &base, "nested/file.txt"
	for _, path := range []string{"missing", "nested"} {
		t.Run("committed "+path, func(t *testing.T) {
			q := q
			q.Path = path
			_, err := Changes(dir, q)
			if err == nil || !strings.HasPrefix(err.Error(), "Git: ") {
				t.Fatalf("committed non-blob error = %v, want Git error", err)
			}
		})
	}
}

func TestChangesContextSizeAndEncoding(t *testing.T) {
	dir := contextFixtureRepo(t, "sha1")
	limit := strings.Repeat("x", 1<<20)
	contextFixtureWrite(t, dir, "limit.txt", limit)
	contextFixtureWrite(t, dir, "large.txt", limit+"x")
	contextFixtureWrite(t, dir, "binary.txt", "\xff")
	contextFixtureWrite(t, dir, "small.txt", "small\n")
	base := contextFixtureCommit(t, dir, "limit.txt", "large.txt", "binary.txt", "small.txt")
	contextFixtureWrite(t, dir, ".gitattributes",
		"raw.txt filter=shrink\nexpanded.txt filter=grow\nlatin.txt working-tree-encoding=ISO-8859-1\nfiltered.txt filter=binary\n")
	contextFixtureWrite(t, dir, "raw.txt", limit+"x")
	contextFixtureWrite(t, dir, "expanded.txt", "small\n")
	contextFixtureWrite(t, dir, "latin.txt", "caf\xe9\n")
	contextFixtureWrite(t, dir, "filtered.txt", "small\n")
	contextFixtureGit(t, dir, "config", "filter.shrink.clean", "cat >/dev/null; printf 'small\\n'")
	contextFixtureGit(t, dir, "config", "filter.grow.clean", "cat >/dev/null; cat large.txt")
	contextFixtureGit(t, dir, "config", "filter.binary.clean", "cat >/dev/null; cat binary.txt")

	const tooLarge = "File is too large to reveal context."
	const invalidUTF8 = "Context is only available for UTF-8 text."
	for _, tc := range []struct {
		name, path, oldPath string
		revision            *string
		want                string
	}{
		{"base size", "small.txt", "large.txt", &base, tooLarge},
		{"revision size", "large.txt", "small.txt", &base, tooLarge},
		{"raw size before shrink", "raw.txt", "small.txt", nil, tooLarge},
		{"clean size after expansion", "expanded.txt", "small.txt", nil, tooLarge},
		{"base encoding", "small.txt", "binary.txt", &base, invalidUTF8},
		{"revision encoding", "binary.txt", "small.txt", &base, invalidUTF8},
		{"worktree encoding", "binary.txt", "small.txt", nil, invalidUTF8},
		{"clean encoding", "filtered.txt", "small.txt", nil, invalidUTF8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := ChangeRequest{Kind: "context", Base: base, Revision: tc.revision, Path: tc.path, OldPath: tc.oldPath}
			expectChangesContextError(t, dir, q, tc.want)
		})
	}
	q := ChangeRequest{Kind: "context", Base: base, OldPath: "limit.txt", Path: "limit.txt"}
	got, err := Changes(dir, q)
	if err != nil || got != (changesContext{Before: limit, After: limit}) {
		t.Fatalf("files at the 1 MiB limit should be accepted: %v", err)
	}
	q.Path, q.OldPath = "latin.txt", "small.txt"
	got, err = Changes(dir, q)
	if err != nil || got != (changesContext{Before: "small\n", After: "café\n"}) {
		t.Fatalf("clean filter context = %#v, %v", got, err)
	}
}
