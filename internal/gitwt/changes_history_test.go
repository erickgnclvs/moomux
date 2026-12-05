package gitwt

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func historyGit(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func historyRepo(t *testing.T, format string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Zoë Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_AUTHOR_DATE", "1700000000 +0000")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture Committer")
	t.Setenv("GIT_COMMITTER_EMAIL", "committer@example.invalid")
	t.Setenv("GIT_COMMITTER_DATE", "1700000000 +0000")
	dir := t.TempDir()
	historyGit(t, dir, "", "init", "-q", "-b", "topic", "--object-format="+format)
	return dir
}

func readChangesPage(t *testing.T, dir, request string) (changesPage, string) {
	t.Helper()
	var q ChangeRequest
	if err := json.Unmarshal([]byte(request), &q); err != nil {
		t.Fatal(err)
	}
	result, err := Changes(dir, q)
	if err != nil {
		t.Fatal(err)
	}
	page, ok := result.(changesPage)
	if !ok {
		t.Fatalf("Changes returned %T, want changesPage", result)
	}
	data, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return page, string(data)
}

func requirePageCommits(t *testing.T, page changesPage, hashes []string, more bool) {
	t.Helper()
	got := make([]string, 0, len(page.Commits))
	for _, commit := range page.Commits {
		got = append(got, commit.Hash)
	}
	if !slices.Equal(got, hashes) || page.More != more || page.Commits == nil {
		t.Fatalf("page hashes = %v, more = %t; want %v, more = %t", got, page.More, hashes, more)
	}
}

func TestChangesHistoryEmptyAndMalformed(t *testing.T) {
	dir := historyRepo(t, "sha1")
	unknown := strings.Repeat("1", 40)
	for _, kind := range []string{"history", "unpushed"} {
		for _, offset := range []uint64{0, 2147483648} {
			_, data := readChangesPage(t, dir, fmt.Sprintf(`{"kind":%q,"offset":%d,"head":null}`, kind, offset))
			if want := `{"commits":[],"more":false,"basis":"No commits yet."}`; data != want {
				t.Fatalf("empty %s at offset %d = %s, want %s", kind, offset, data, want)
			}
		}
		var q ChangeRequest
		if err := json.Unmarshal(fmt.Appendf(nil, `{"kind":%q,"offset":0,"head":%q}`, kind, unknown), &q); err != nil {
			t.Fatal(err)
		}
		if _, err := Changes(dir, q); err == nil || err.Error() != "History revision is no longer available." {
			t.Fatalf("pinned empty %s: %v", kind, err)
		}
	}
	tree := historyGit(t, dir, "", "mktree")
	head := historyGit(t, dir, "", "commit-tree", tree, "-m", "Initial")
	historyGit(t, dir, "", "update-ref", "HEAD", head)

	for _, tt := range []struct {
		name    string
		request string
		want    string
	}{
		{"missing offset", `{"kind":"history"}`, "Invalid history offset."},
		{"empty head", `{"kind":"history","offset":0,"head":""}`, "Invalid history revision."},
		{"head option", `{"kind":"history","offset":0,"head":"--all"}`, "Invalid history revision."},
		{"short head", fmt.Sprintf(`{"kind":"history","offset":0,"head":%q}`, head[:12]), "Invalid history revision."},
		{"unknown head", fmt.Sprintf(`{"kind":"history","offset":0,"head":%q}`, unknown), "History revision is no longer available."},
		{"object is a tree", fmt.Sprintf(`{"kind":"history","offset":0,"head":%q}`, tree), "History revision is no longer available."},
		{"comparison option", `{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"upstream","hashes":"--all"}}`, "Invalid unpushed comparison revision."},
		{"stdin newline", fmt.Sprintf(`{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"remotes","hashes":[%q]}}`, head+"\n--not"), "Invalid unpushed comparison revision."},
		{"unknown comparison kind", `{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"other","hashes":[]}}`, "Invalid unpushed comparison revision."},
		{"upstream array", `{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"upstream","hashes":[]}}`, "Invalid unpushed comparison revision."},
		{"remote string", fmt.Sprintf(`{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"remotes","hashes":%q}}`, head), "Invalid unpushed comparison revision."},
		{"null remotes", `{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"remotes","hashes":null}}`, "Invalid unpushed comparison revision."},
		{"null remote hash", `{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"remotes","hashes":[null]}}`, "Invalid unpushed comparison revision."},
		{"unavailable comparison", fmt.Sprintf(`{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"upstream","hashes":%q}}`, unknown), "Git:"},
		{"offset beyond Git's integer range", `{"kind":"history","offset":2147483648}`, "Git:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var q ChangeRequest
			if err := json.Unmarshal([]byte(tt.request), &q); err != nil {
				t.Fatal(err)
			}
			if _, err := Changes(dir, q); err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("Changes error = %v, want %q", err, tt.want)
			}
		})
	}
	for _, offset := range []string{"-1", "1.5", `"0"`, "18446744073709551616"} {
		var q ChangeRequest
		if err := json.Unmarshal(fmt.Appendf(nil, `{"kind":"history","offset":%s}`, offset), &q); err == nil {
			t.Fatalf("accepted invalid offset %s", offset)
		}
	}
}

func TestChangesHistoryValidatesComparisonInUnbornRepo(t *testing.T) {
	dir := historyRepo(t, "sha1")
	hash := strings.Repeat("1", 40)
	for _, pin := range []string{
		`{"kind":"upstream","hashes":[]}`,
		`{"kind":"unknown","hashes":[]}`,
		`{"kind":"upstream","hashes":"HEAD"}`,
		fmt.Sprintf(`{"kind":"remotes","hashes":[%q,"bad"]}`, hash),
	} {
		var q ChangeRequest
		if err := json.Unmarshal(fmt.Appendf(nil, `{"kind":"unpushed","offset":0,"unpushed_base":%s}`, pin), &q); err != nil {
			t.Fatal(err)
		}
		if _, err := Changes(dir, q); err == nil || err.Error() != "Invalid unpushed comparison revision." {
			t.Fatalf("unpushed_base %s: got %v, want invalid comparison error", pin, err)
		}
	}
	for _, pin := range []string{
		fmt.Sprintf(`{"kind":"upstream","hashes":%q}`, hash),
		fmt.Sprintf(`{"kind":"remotes","hashes":[%q]}`, hash),
		`{"kind":"remotes","hashes":[]}`,
	} {
		_, data := readChangesPage(t, dir, fmt.Sprintf(`{"kind":"unpushed","offset":0,"unpushed_base":%s}`, pin))
		if want := `{"commits":[],"more":false,"basis":"No commits yet."}`; data != want {
			t.Fatalf("unpushed_base %s: got %s, want %s", pin, data, want)
		}
	}
}

func TestChangesHistoryPaginationPins(t *testing.T) {
	dir := historyRepo(t, "sha1")
	tree := historyGit(t, dir, "", "mktree")
	chain := []string{historyGit(t, dir, "", "commit-tree", tree, "-m", "Root")}
	for i := 1; i <= 43; i++ {
		chain = append(chain, historyGit(t, dir, "", "commit-tree", tree, "-p", chain[i-1], "-m", fmt.Sprintf("Commit %d", i)))
	}
	tip := chain[43]
	historyGit(t, dir, "", "update-ref", "HEAD", tip)
	historyGit(t, dir, "", "update-ref", "refs/remotes/origin/topic", chain[1])
	historyGit(t, dir, "", "update-ref", "refs/remotes/origin/elsewhere", chain[2])
	historyGit(t, dir, "", "update-ref", "refs/remotes/other/duplicate", chain[2])
	historyGit(t, dir, "", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	historyGit(t, dir, "", "config", "branch.topic.remote", "origin")
	historyGit(t, dir, "", "config", "branch.topic.merge", "refs/heads/topic")

	history, wire := readChangesPage(t, dir, `{"kind":"history","offset":0}`)
	if history.Head != tip || history.Basis != historyBasis || !strings.Contains(wire, `"unpushed_base":null`) {
		t.Fatalf("history pins or basis: %s", wire)
	}
	upstream, _ := readChangesPage(t, dir, `{"kind":"unpushed","offset":0}`)
	if upstream.Basis != upstreamBasis || upstream.UnpushedBase == nil ||
		upstream.UnpushedBase.Kind != "upstream" || upstream.UnpushedBase.Hashes != chain[1] {
		t.Fatalf("upstream comparison: %+v, %q", upstream.UnpushedBase, upstream.Basis)
	}
	historyGit(t, dir, "", "branch", "--unset-upstream")
	remotes, _ := readChangesPage(t, dir, `{"kind":"unpushed","offset":0}`)
	wantRemotes := []string{chain[1], chain[2]}
	slices.Sort(wantRemotes)
	if remotes.Basis != remoteRefsBasis || remotes.UnpushedBase == nil || remotes.UnpushedBase.Kind != "remotes" ||
		!slices.Equal(remotes.UnpushedBase.Hashes.([]string), wantRemotes) {
		t.Fatalf("remote comparison: %+v, %q", remotes.UnpushedBase, remotes.Basis)
	}

	descending := slices.Clone(chain)
	slices.Reverse(descending)
	for _, page := range []changesPage{history, upstream, remotes} {
		if page.Head != tip {
			t.Fatalf("first page head = %s, want %s", page.Head, tip)
		}
		requirePageCommits(t, page, descending[:40], true)
	}

	newTip := historyGit(t, dir, "", "commit-tree", tree, "-p", tip, "-m", "New tip")
	historyGit(t, dir, "", "update-ref", "HEAD", newTip)
	historyGit(t, dir, "", "update-ref", "refs/remotes/origin/topic", newTip)
	historyGit(t, dir, "", "update-ref", "refs/remotes/origin/elsewhere", newTip)
	freshHistory, _ := readChangesPage(t, dir, `{"kind":"history","offset":0}`)
	if freshHistory.Head != newTip {
		t.Fatalf("fresh head = %s, want %s", freshHistory.Head, newTip)
	}
	freshUnpushed, _ := readChangesPage(t, dir, `{"kind":"unpushed","offset":0}`)
	requirePageCommits(t, freshUnpushed, nil, false)

	for _, tt := range []struct {
		kind string
		pin  *changesComparison
		want []string
	}{
		{"history", nil, []string{chain[3], chain[2], chain[1], chain[0]}},
		{"unpushed", upstream.UnpushedBase, []string{chain[3], chain[2]}},
		{"unpushed", remotes.UnpushedBase, []string{chain[3]}},
	} {
		pin, err := json.Marshal(tt.pin)
		if err != nil {
			t.Fatal(err)
		}
		page, wire := readChangesPage(t, dir, fmt.Sprintf(`{"kind":%q,"offset":40,"head":%q,"unpushed_base":%s}`, tt.kind, tip, pin))
		if page.Head != tip || !strings.Contains(wire, `"unpushed_base":`+string(pin)) {
			t.Fatalf("second page did not preserve pins: %s", wire)
		}
		requirePageCommits(t, page, tt.want, false)
	}

	exact, _ := readChangesPage(t, dir, fmt.Sprintf(`{"kind":"history","offset":0,"head":%q}`, chain[39]))
	requirePageCommits(t, exact, descending[4:], false)
	pastEnd, _ := readChangesPage(t, dir, fmt.Sprintf(`{"kind":"history","offset":44,"head":%q}`, tip))
	requirePageCommits(t, pastEnd, nil, false)
}

func TestChangesHistoryMetadataAndTopoOrder(t *testing.T) {
	dir := historyRepo(t, "sha1")
	tree := historyGit(t, dir, "", "mktree")
	root := historyGit(t, dir, "", "commit-tree", tree, "-m", "Root")
	t.Setenv("GIT_COMMITTER_DATE", "1700000100 +0000")
	left := historyGit(t, dir, "", "commit-tree", tree, "-p", root, "-m", "Left")
	right := historyGit(t, dir, "", "commit-tree", tree, "-p", root, "-m", "Right")
	t.Setenv("GIT_COMMITTER_DATE", "1700000200 +0000")
	rightTip := historyGit(t, dir, "", "commit-tree", tree, "-p", right, "-m", "Right tip")
	t.Setenv("GIT_COMMITTER_DATE", "1700000300 +0000")
	leftTip := historyGit(t, dir, "", "commit-tree", tree, "-p", left, "-m", "Left tip")
	// Create the merge with a signature header; the test needs no signing key.
	mergeBody := fmt.Sprintf("tree %s\nparent %s\nparent %s\n"+
		"author Zoë Fixture <fixture@example.invalid> 1700000400 +0000\n"+
		"committer Fixture Committer <committer@example.invalid> 1700000500 +0000\n"+
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n ZmFrZQ==\n -----END PGP SIGNATURE-----\n\nCafé merge\n\nBody.\n",
		tree, leftTip, rightTip)
	merge := historyGit(t, dir, mergeBody, "hash-object", "-w", "-t", "commit", "--stdin")
	historyGit(t, dir, "", "update-ref", "HEAD", merge)
	historyGit(t, dir, "", "tag", "v1", root)
	historyGit(t, dir, "", "notes", "add", "-m", "Notes should not enter the output", merge)
	verifier := filepath.Join(dir, "verify-signature")
	if err := os.WriteFile(verifier, []byte("#!/bin/sh\n: > \"$0.called\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	historyGit(t, dir, "", "config", "gpg.program", verifier)
	historyGit(t, dir, "", "config", "log.showSignature", "true")
	historyGit(t, dir, "", "config", "log.showNotes", "true")
	historyGit(t, dir, "", "config", "color.ui", "always")
	historyGit(t, dir, "", "config", "i18n.logOutputEncoding", "ISO-8859-1")

	page, _ := readChangesPage(t, dir, `{"kind":"history","offset":0}`)
	if _, err := os.Stat(verifier + ".called"); !os.IsNotExist(err) {
		t.Fatalf("history ran the configured signature verifier: %v", err)
	}
	// Either branch may be walked first; topo order must keep both together.
	want := []string{merge, leftTip, left, rightTip, right, root}
	if len(page.Commits) > 1 && page.Commits[1].Hash == rightTip {
		want = []string{merge, rightTip, right, leftTip, left, root}
	}
	requirePageCommits(t, page, want, false)
	first := page.Commits[0]
	if !slices.Equal(first.Parents, []string{leftTip, rightTip}) ||
		!slices.Equal(first.Refs, []string{"HEAD -> refs/heads/topic"}) ||
		first.Author != "Zoë Fixture" || first.Email != "fixture@example.invalid" ||
		first.Subject != "Café merge" || first.Timestamp != "1700000400" {
		t.Fatalf("merge metadata: %+v", first)
	}
	last := page.Commits[5]
	if last.Parents == nil || len(last.Parents) != 0 || !slices.Equal(last.Refs, []string{"tag: refs/tags/v1"}) ||
		page.Commits[1].Refs == nil || len(page.Commits[1].Refs) != 0 {
		t.Fatalf("root or undecorated metadata: %+v, %+v", last, page.Commits[1])
	}
	historyGit(t, dir, "", "update-ref", "refs/remotes/origin/left", leftTip)
	historyGit(t, dir, "", "update-ref", "refs/remotes/other/right", rightTip)
	unpushed, _ := readChangesPage(t, dir, `{"kind":"unpushed","offset":0}`)
	requirePageCommits(t, unpushed, []string{merge}, false)

	historyGit(t, dir, "", "log", "-1", "--show-signature", "--no-patch")
	if _, err := os.Stat(verifier + ".called"); err != nil {
		t.Fatalf("fixture did not exercise Git signature verification: %v", err)
	}
}

func TestChangesHistorySHA256AndNoRemotes(t *testing.T) {
	dir := historyRepo(t, "sha256")
	tree := historyGit(t, dir, "", "mktree")
	root := historyGit(t, dir, "", "commit-tree", tree, "-m", "Root")
	head := historyGit(t, dir, "", "commit-tree", tree, "-p", root, "-m", "Tip")
	historyGit(t, dir, "", "update-ref", "HEAD", head)
	page, wire := readChangesPage(t, dir, `{"kind":"unpushed","offset":0}`)
	requirePageCommits(t, page, []string{head, root}, false)
	if page.Head != head || len(page.Head) != 64 || page.Basis != noRemoteRefsBasis ||
		!strings.Contains(wire, `"unpushed_base":{"kind":"remotes","hashes":[]}`) {
		t.Fatalf("SHA-256 no-remotes reply: %s", wire)
	}
	historyGit(t, dir, "", "update-ref", "refs/remotes/origin/topic", head)
	stillAllLocal, _ := readChangesPage(t, dir, fmt.Sprintf(`{"kind":"unpushed","offset":0,"head":%q,"unpushed_base":{"kind":"remotes","hashes":[]}}`, head))
	requirePageCommits(t, stillAllLocal, []string{head, root}, false)
	excluded, _ := readChangesPage(t, dir, fmt.Sprintf(`{"kind":"unpushed","offset":0,"head":%q,"unpushed_base":{"kind":"remotes","hashes":[%q]}}`, head, root))
	requirePageCommits(t, excluded, []string{head}, false)
}
