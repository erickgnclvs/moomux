package ipc

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/session"
)

func TestChangesWire(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	dir, other := t.TempDir(), t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Wire Test", "GIT_AUTHOR_EMAIL=wire@example.invalid",
			"GIT_COMMITTER_NAME=Wire Test", "GIT_COMMITTER_EMAIL=wire@example.invalid",
			"GIT_AUTHOR_DATE=2020-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2020-01-01T00:00:00Z")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(dir, "init", "-q", "-b", "main")
	git(other, "init", "-q", "-b", "main")
	_, ln := serve(t, &Server{Backend: &fakeBackend{sessions: []session.Session{
		{ID: "demo:a", WorktreePath: dir},
		{ID: "demo:empty"},
		{ID: "demo:removed", WorktreePath: filepath.Join(dir, "removed")},
		{ID: "demo:plain", WorktreePath: t.TempDir()},
		{ID: "demo:relative", WorktreePath: "relative"},
	}}})
	type fields = map[string]json.RawMessage
	call := func(t *testing.T, method, id, request string) (fields, string) {
		t.Helper()
		conn, err := net.Dial("unix", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"id": id, "path": other}
		if request != "" {
			args["request"] = json.RawMessage(request)
		}
		if err := json.NewEncoder(conn).Encode(map[string]any{"method": method, "args": args}); err != nil {
			t.Fatal(err)
		}
		var res struct {
			Result fields `json:"result"`
			Err    string `json:"err"`
		}
		if err := json.NewDecoder(conn).Decode(&res); err != nil {
			t.Fatal(err)
		}
		return res.Result, res.Err
	}
	changes := func(t *testing.T, request string) fields {
		t.Helper()
		result, msg := call(t, "Changes", "demo:a", request)
		if msg != "" || result == nil {
			t.Fatalf("%s: result %s, err %q", request, result, msg)
		}
		return result
	}
	check := func(t *testing.T, result fields, want map[string]string) {
		t.Helper()
		for key, value := range want {
			if got := string(result[key]); got != value {
				t.Errorf("%s = %s, want %s (result: %s)", key, got, value, result)
			}
		}
	}
	checkPatch := func(t *testing.T, result fields, removed, added string) {
		t.Helper()
		var patch string
		if err := json.Unmarshal(result["patch"], &patch); err != nil {
			t.Fatalf("decode patch: %v", err)
		}
		if !strings.Contains(patch, "diff --git a/note.txt b/note.txt\n") ||
			!strings.Contains(patch, "\n-"+removed+"\n") || !strings.Contains(patch, "\n+"+added+"\n") {
			t.Errorf("unexpected patch: %q", patch)
		}
	}

	t.Run("unborn", func(t *testing.T) {
		emptyTree := git(dir, "hash-object", "-t", "tree", "--stdin")
		result := changes(t, `{"kind":"working"}`)
		check(t, result, map[string]string{
			"ok": "true", "patch": `""`, "truncated": "false", "revision": "null", "base_commit": strconv.Quote(emptyTree),
		})
		for _, kind := range []string{"history", "unpushed"} {
			result := changes(t, `{"kind":"`+kind+`","offset":0,"head":null}`)
			check(t, result, map[string]string{"commits": "[]", "more": "false", "basis": `"No commits yet."`})
			if len(result) != 3 {
				t.Errorf("%s: expected exactly commits, more, and basis; got %s", kind, result)
			}
		}
		result, msg := call(t, "Changes", "demo:a", `{"kind":"history","offset":0,"head":"`+emptyTree+`"}`)
		if msg != "History revision is no longer available." || result != nil {
			t.Errorf("unavailable pinned head: result %s, err %q", result, msg)
		}
	})

	writeNote := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte(text+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeNote("first")
	git(dir, "add", "note.txt")
	git(dir, "commit", "-qm", "First note")
	root := git(dir, "rev-parse", "HEAD")
	git(dir, "remote", "add", "origin", other)
	git(dir, "update-ref", "refs/remotes/origin/main", root)
	git(dir, "branch", "--set-upstream-to=origin/main", "main")
	writeNote("second")
	git(dir, "commit", "-qam", "Second note", "-m", "Commit details.")
	head := git(dir, "rev-parse", "HEAD")
	writeNote("working copy")

	t.Run("working uses session root", func(t *testing.T) {
		result := changes(t, `{"kind":"working"}`)
		check(t, result, map[string]string{
			"ok": "true", "truncated": "false", "revision": "null", "base_commit": strconv.Quote(head),
		})
		if _, found := result["message"]; found {
			t.Errorf("working result includes a commit message: %s", result)
		}
		checkPatch(t, result, "second", "working copy")
	})

	t.Run("commit", func(t *testing.T) {
		result := changes(t, `{"kind":"commit","hash":"`+head+`"}`)
		check(t, result, map[string]string{
			"ok": "true", "truncated": "false", "base_commit": strconv.Quote(root),
			"revision": strconv.Quote(head), "message": `"Commit details."`,
		})
		checkPatch(t, result, "first", "second")
		result = changes(t, `{"kind":"commit","hash":"`+root+`"}`)
		check(t, result, map[string]string{"message": `""`})
	})

	for _, kind := range []string{"history", "unpushed"} {
		t.Run(kind, func(t *testing.T) {
			result := changes(t, `{"kind":"`+kind+`","offset":0,"head":null,"unpushed_base":null}`)
			wantBase, wantCount := "null", 2
			if kind == "unpushed" {
				wantBase, wantCount = `{"kind":"upstream","hashes":"`+root+`"}`, 1
			}
			check(t, result, map[string]string{
				"more": "false", "head": strconv.Quote(head), "unpushed_base": wantBase,
			})
			var basis string
			if err := json.Unmarshal(result["basis"], &basis); err != nil || basis == "" {
				t.Errorf("basis = %s, want a nonempty string", result["basis"])
			}
			var commits []fields
			if err := json.Unmarshal(result["commits"], &commits); err != nil || len(commits) != wantCount {
				t.Fatalf("%s: want %d commits, got %s (decode error: %v)", kind, wantCount, result["commits"], err)
			}
			check(t, commits[0], map[string]string{
				"hash": strconv.Quote(head), "parents": `["` + root + `"]`,
				"author": `"Wire Test"`, "email": `"wire@example.invalid"`,
				"timestamp": `"1577836800"`, "subject": `"Second note"`,
			})
			var refs []string
			if err := json.Unmarshal(commits[0]["refs"], &refs); err != nil || len(refs) == 0 {
				t.Errorf("refs = %s, want branch refs", commits[0]["refs"])
			}
			if kind == "history" {
				check(t, commits[1], map[string]string{"hash": strconv.Quote(root), "parents": "[]"})
			}
		})
	}

	t.Run("context", func(t *testing.T) {
		for _, tc := range []struct{ revision, after string }{
			{"null", `"working copy\n"`},
			{strconv.Quote(head), `"second\n"`},
		} {
			result := changes(t, `{"kind":"context","base":"`+root+`","revision":`+tc.revision+`,"path":"note.txt","old_path":"note.txt"}`)
			check(t, result, map[string]string{"before": `"first\n"`, "after": tc.after})
		}
	})

	t.Run("malformed request", func(t *testing.T) {
		for _, request := range []string{
			"", `null`, `[]`, `{}`, `{"kind":2}`, `{"kind":"other"}`,
			`{"kind":"history"}`, `{"kind":"history","offset":-1}`,
			`{"kind":"history","offset":"0"}`, `{"kind":"history","offset":0,"head":42}`,
			`{"kind":"unpushed","offset":0,"unpushed_base":{"kind":"upstream","hashes":[]}}`,
			`{"kind":"commit","hash":"HEAD"}`, `{"kind":"context","base":"HEAD"}`,
		} {
			result, msg := call(t, "Changes", "demo:a", request)
			if msg == "" || result != nil {
				t.Errorf("%q: want only a wire error, got result %s, err %q", request, result, msg)
			}
		}
	})

	t.Run("worktree errors", func(t *testing.T) {
		for _, tc := range []struct{ id, want string }{
			{"demo:missing", "The selected session has no local worktree."},
			{dir, "The selected session has no local worktree."},
			{"demo:empty", "The selected session has no local worktree."},
			{"demo:removed", "The local worktree is unavailable."},
			{"demo:plain", "The local worktree is unavailable."},
			{"demo:relative", "The local worktree is unavailable."},
		} {
			result, msg := call(t, "Changes", tc.id, `{"kind":"working"}`)
			if msg != tc.want || result != nil {
				t.Errorf("id %q: want err %q, got result %s, err %q", tc.id, tc.want, result, msg)
			}
		}
	})

	t.Run("legacy summary count", func(t *testing.T) {
		result, msg := call(t, "ChangeSummary", "demo:a", "")
		if msg != "" {
			t.Fatal(msg)
		}
		check(t, result, map[string]string{"files": "7", "commits": "3", "ok": "true"})
	})
}
