package gitwt

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func patchTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func patchTestRepo(t *testing.T, args ...string) string {
	t.Helper()
	dir := t.TempDir()
	patchTestGit(t, dir, append([]string{"init", "-q", "-b", "topic"}, args...)...)
	patchTestGit(t, dir, "config", "user.name", "Fixture")
	patchTestGit(t, dir, "config", "user.email", "fixture@example.invalid")
	patchTestGit(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func patchTestWrite(t *testing.T, dir, file, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func patchTestRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func patchTestCommit(t *testing.T, dir, message string) string {
	t.Helper()
	patchTestGit(t, dir, "add", "--", ".")
	patchTestGit(t, dir, "commit", "-qm", message)
	return patchTestGit(t, dir, "rev-parse", "HEAD")
}

func patchTestRequest(t *testing.T, dir string, q ChangeRequest) changesPatch {
	t.Helper()
	result, err := Changes(dir, q)
	if err != nil {
		t.Fatal(err)
	}
	patch, ok := result.(changesPatch)
	if !ok || !patch.OK {
		t.Fatalf("invalid patch response: %#v", result)
	}
	return patch
}

func TestChangesPatchWorking(t *testing.T) {
	dir := patchTestRepo(t)
	patchTestWrite(t, dir, "config.toml", "timeout = 10\n")
	patchTestWrite(t, dir, ".gitignore", "ignored.txt\n")
	patchTestWrite(t, dir, ".gitattributes", "config.toml diff=fixture\n")
	patchTestWrite(t, dir, "removed.txt", "remove me\n")
	parent := patchTestCommit(t, dir, "Initial configuration")
	patchTestWrite(t, dir, "config.toml", "timeout = 20\n")
	patchTestWrite(t, dir, "staged.txt", "Staged only\n")
	patchTestGit(t, dir, "add", "--", "config.toml", "staged.txt")
	patchTestGit(t, dir, "update-index", "--split-index")
	if err := os.Remove(filepath.Join(dir, "removed.txt")); err != nil {
		t.Fatal(err)
	}
	patchTestWrite(t, dir, "config.toml", "timeout = 30\n")
	patchTestWrite(t, dir, ":(glob)fictional*\nnotes", "New notes\n")
	patchTestWrite(t, dir, "--output=unused", "Leading dash\n")
	patchTestWrite(t, dir, "ignored.txt", "Ignored\n")
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	patchTestGit(t, nested, "init", "-q")
	patchTestWrite(t, nested, "private.txt", "Nested fixture\n")
	patchTestGit(t, dir, "config", "diff.fixture.textconv", "unavailable-test-textconv")
	patchTestGit(t, dir, "config", "diff.noprefix", "true")
	patchTestGit(t, dir, "config", "diff.mnemonicPrefix", "true")
	t.Setenv("GIT_EXTERNAL_DIFF", "unavailable-test-external-diff")
	patchTestWrite(t, filepath.Join(dir, ".git"), "index.lock", "fixture lock\n")
	indexPath := filepath.Join(dir, ".git", "index")
	index := patchTestRead(t, indexPath)

	patch := patchTestRequest(t, dir, ChangeRequest{Kind: "working"})
	if patch.BaseCommit != parent || patch.Revision != nil || patch.Message != nil || patch.Truncated {
		t.Fatalf("wrong working metadata: %#v", patch)
	}
	for _, want := range []string{
		"diff --git a/config.toml b/config.toml\n", "-timeout = 10\n+timeout = 30\n",
		"+New notes\n", "+Leading dash\n", "-remove me\n", "+Staged only\n",
	} {
		if !strings.Contains(patch.Patch, want) {
			t.Errorf("patch is missing %q:\n%s", want, patch.Patch)
		}
	}
	for _, unwanted := range []string{"timeout = 20", "ignored.txt", "nested", "private.txt"} {
		if strings.Contains(patch.Patch, unwanted) {
			t.Errorf("patch includes %q:\n%s", unwanted, patch.Patch)
		}
	}
	if got := patchTestRead(t, indexPath); !bytes.Equal(got, index) {
		t.Fatal("working patch changed the real index")
	}
	if got := patchTestRead(t, indexPath+".lock"); string(got) != "fixture lock\n" {
		t.Fatal("working patch changed the real index lock")
	}
}

func TestChangesPatchCommitAndUnborn(t *testing.T) {
	dir := patchTestRepo(t)
	patchTestWrite(t, dir, "café.txt", "première\n")
	unborn := patchTestRequest(t, dir, ChangeRequest{Kind: "working"})
	emptyTree := patchTestGit(t, dir, "hash-object", "-t", "tree", "--stdin")
	if unborn.BaseCommit != emptyTree || unborn.Revision != nil || !strings.Contains(unborn.Patch, "+première\n") {
		t.Fatalf("wrong unborn patch: %#v", unborn)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "index")); !os.IsNotExist(err) {
		t.Fatalf("unborn read created a real index: %v", err)
	}
	root := patchTestCommit(t, dir, "Initial configuration")
	rootPatch := patchTestRequest(t, dir, ChangeRequest{Kind: "commit", Hash: root})
	if rootPatch.BaseCommit != emptyTree || rootPatch.Revision == nil || *rootPatch.Revision != root ||
		rootPatch.Patch != unborn.Patch || rootPatch.Message == nil || *rootPatch.Message != "" {
		t.Fatalf("wrong root commit patch: %#v", rootPatch)
	}
	patchTestWrite(t, dir, "café.txt", "deuxième\n")
	patchTestGit(t, dir, "config", "core.quotePath", "false")
	wantBody := strings.Repeat("é🐮", 4000)
	tip := patchTestCommit(t, dir, "Update configuration\n\n\u00a0"+wantBody+"and the rest")
	patchTestWrite(t, dir, "café.txt", "troisième\n")
	patchTestGit(t, dir, "config", "i18n.logOutputEncoding", "ISO-8859-1")
	patch := patchTestRequest(t, dir, ChangeRequest{Kind: "commit", Hash: strings.ToUpper(tip)})
	if patch.BaseCommit != root || patch.Revision == nil || *patch.Revision != tip ||
		!strings.Contains(patch.Patch, "diff --git a/café.txt b/café.txt\n") ||
		!strings.Contains(patch.Patch, "-première\n+deuxième\n") || strings.Contains(patch.Patch, "troisième") {
		t.Fatalf("wrong commit patch: %s", patch.Patch)
	}
	if patch.Message == nil || *patch.Message != wantBody {
		t.Fatal("commit message was not limited to 8000 UTF-8 characters")
	}

	shallow := filepath.Join(t.TempDir(), "shallow")
	patchTestGit(t, dir, "clone", "-q", "--depth=1", "file://"+dir, shallow)
	_, err := Changes(shallow, ChangeRequest{Kind: "commit", Hash: tip})
	if err == nil || err.Error() != "The commit’s parent is unavailable in this repository." {
		t.Fatalf("commit patch at shallow boundary: %v", err)
	}

	latinBody := "Café et thé"
	last := patchTestCommit(t, dir, "Third configuration\n\n"+latinBody)
	patch = patchTestRequest(t, dir, ChangeRequest{Kind: "commit", Hash: last})
	if patch.Message == nil || *patch.Message != latinBody {
		t.Fatal("commit message honored the repository's non-UTF-8 log output setting")
	}
}

func TestChangesPatchWholeFileLimit(t *testing.T) {
	dir := patchTestRepo(t)
	patchTestWrite(t, dir, "a-small", "keep this\n")
	patchTestWrite(t, dir, "b-large", strings.Repeat("é", changesPatchLimit/2)+"\n")
	patchTestWrite(t, dir, "c-later", "discard this\n")
	tip := patchTestCommit(t, dir, "Large change")
	// Compare the same tracked patch with an empty parent via an unborn
	// branch, leaving the staged and worktree contents in place.
	patchTestGit(t, dir, "symbolic-ref", "HEAD", "refs/heads/unborn")
	for _, q := range []ChangeRequest{{Kind: "working"}, {Kind: "commit", Hash: tip}} {
		patch := patchTestRequest(t, dir, q)
		if !patch.Truncated || !utf8.ValidString(patch.Patch) || !strings.HasSuffix(patch.Patch, "+keep this\n") ||
			strings.Count(patch.Patch, "diff --git ") != 1 || strings.Contains(patch.Patch, "b-large") ||
			strings.Contains(patch.Patch, "c-later") {
			t.Errorf("%s retained more or less than one complete file (patch: %d bytes, truncated: %t)",
				q.Kind, len(patch.Patch), patch.Truncated)
		}
	}
	dir = patchTestRepo(t)
	patchTestWrite(t, dir, "a-large", strings.Repeat("x", changesPatchLimit)+"\n")
	patch := patchTestRequest(t, dir, ChangeRequest{Kind: "working"})
	if !patch.Truncated || patch.Patch != "" {
		t.Fatalf("retained the start of a too-large first file: patch length %d, truncated %t", len(patch.Patch), patch.Truncated)
	}
}

func TestChangesPatchLimitAtNextFileHeader(t *testing.T) {
	dir := patchTestRepo(t)
	patchTestWrite(t, dir, "a-first", "a\n")
	first := patchTestRequest(t, dir, ChangeRequest{Kind: "working"}).Patch
	// The first section ends exactly at the byte budget. The second
	// section's marker is visible only if the reader looks ahead.
	patchTestWrite(t, dir, "a-first", strings.Repeat("a", changesPatchLimit-len(first)+1)+"\n")
	atLimit := patchTestRequest(t, dir, ChangeRequest{Kind: "working"})
	if len(atLimit.Patch) != changesPatchLimit || atLimit.Truncated {
		t.Fatalf("exact-limit fixture has length %d, truncated %t", len(atLimit.Patch), atLimit.Truncated)
	}
	patchTestWrite(t, dir, "b-next", "next\n")
	overLimit := patchTestRequest(t, dir, ChangeRequest{Kind: "working"})
	if !overLimit.Truncated || overLimit.Patch != atLimit.Patch {
		t.Fatalf("exact-limit file was dropped: patch length %d, truncated %t", len(overLimit.Patch), overLimit.Truncated)
	}
}

func TestChangesPatchChecksCommitIDs(t *testing.T) {
	dir := patchTestRepo(t, "--object-format=sha256")
	patchTestWrite(t, dir, "fixture", "configuration\n")
	hash := patchTestCommit(t, dir, "SHA-256 root")
	if len(hash) != 64 {
		t.Fatalf("expected SHA-256 fixture: %s", hash)
	}
	for _, invalid := range []string{"", "-p", "--output=fixture", "HEAD", hash[:12], hash + "^1", hash[:39] + "G", hash + "\n"} {
		_, err := Changes(dir, ChangeRequest{Kind: "commit", Hash: invalid})
		if err == nil || err.Error() != "Invalid commit ID." {
			t.Errorf("invalid ID %q: %v", invalid, err)
		}
	}
	unavailable := strings.Repeat("0", 64)
	_, err := Changes(dir, ChangeRequest{Kind: "commit", Hash: unavailable})
	if err == nil || err.Error() != "Commit unavailable." {
		t.Errorf("unavailable commit ID %q: %v", unavailable, err)
	}
	patchTestGit(t, dir, "-c", "tag.gpgSign=false", "tag", "-a", "-m", "Fixture tag", "fixture-tag")
	tag := patchTestGit(t, dir, "rev-parse", "--verify", "refs/tags/fixture-tag")
	for _, id := range []string{hash, hash[:40], tag} {
		want := patchTestGit(t, dir, "rev-parse", "--verify", "--end-of-options", id+"^{commit}")
		patch := patchTestRequest(t, dir, ChangeRequest{Kind: "commit", Hash: id})
		if patch.Revision == nil || *patch.Revision != want || len(patch.BaseCommit) != 64 {
			t.Errorf("wrong SHA-256 patch for %q: %#v", id, patch)
		}
	}
}

func TestChangesPatchGitArguments(t *testing.T) {
	dir := patchTestRepo(t)
	patchTestWrite(t, dir, "old", "configuration\n")
	hash := patchTestCommit(t, dir, "Seed")
	patchTestWrite(t, dir, "--new", "notes\n")
	patchTestGit(t, dir, "config", "log.showSignature", "true")
	patchTestGit(t, dir, "config", "pager.diff", "unavailable-test-pager")
	trace := filepath.Join(t.TempDir(), "commands")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	patchTestRequest(t, dir, ChangeRequest{Kind: "working"})
	patchTestRequest(t, dir, ChangeRequest{Kind: "commit", Hash: hash})

	seen := map[string]bool{}
	for line := range bytes.SplitSeq(patchTestRead(t, trace), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var event struct {
			Event string   `json:"event"`
			Argv  []string `json:"argv"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Event != "start" || len(event.Argv) == 0 {
			continue
		}
		args := event.Argv[1:]
		if !slices.Contains(args, "--no-pager") || !slices.Contains(args, "--no-optional-locks") {
			t.Errorf("Git read allows pager or optional locks: %v", args)
		}
		for command, flags := range map[string][]string{
			"diff": {"--no-ext-diff", "--no-textconv", "--"},
			"log":  {"--no-show-signature", "--"},
			"add":  {"--literal-pathspecs", "--pathspec-from-file=-", "--pathspec-file-nul", "--"},
		} {
			if slices.Contains(args, command) {
				seen[command] = true
				for _, flag := range flags {
					if !slices.Contains(args, flag) {
						t.Errorf("%s has no %s: %v", command, flag, args)
					}
				}
			}
		}
		if slices.Contains(args, hash+"^{commit}") {
			seen["verify"] = true
			want := []string{"rev-parse", "--verify", "--quiet", "--end-of-options", hash + "^{commit}"}
			if len(args) < len(want) || !slices.Equal(args[len(args)-len(want):], want) {
				t.Errorf("commit was not verified: %v", args)
			}
		}
	}
	for _, command := range []string{"diff", "log", "add", "verify"} {
		if !seen[command] {
			t.Errorf("no %s command traced", command)
		}
	}
}
