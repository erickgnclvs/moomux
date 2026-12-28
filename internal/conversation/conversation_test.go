package conversation

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/erickgnclvs/moomux/internal/prompt"
)

func sql(t *testing.T, db, statement string) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", db, statement).CombinedOutput(); err != nil {
		t.Fatalf("sqlite: %s: %v", out, err)
	}
}

func TestAssignedIdentitiesAreFresh(t *testing.T) {
	for _, agent := range []string{"claude", "opencode"} {
		one, err := New(agent, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		two, err := New(agent, t.TempDir())
		if err != nil || one.ID == "" || one.ID == two.ID {
			t.Fatalf("identities: %+v %+v %v", one, two, err)
		}
	}
}

func TestResolveExcludesOldIDsEvenWhenUpdated(t *testing.T) {
	for _, agent := range []string{"codex", "antigravity"} {
		t.Run(agent, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("CODEX_HOME", "")
			cwd := "/work/it's #fresh"
			var db, insert string
			if agent == "codex" {
				db = filepath.Join(home, ".codex", "state_5.sqlite")
				sql(t, db, "CREATE TABLE threads (id TEXT, cwd TEXT);")
				if err := os.WriteFile(filepath.Join(home, ".codex", "state_0.sqlite"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				insert = "INSERT INTO threads VALUES (%s," + quote(cwd) + ");"
			} else {
				db = filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
				sql(t, db, "CREATE TABLE conversation_summaries (conversation_id TEXT, workspace_uris TEXT);")
				insert = `INSERT INTO conversation_summaries VALUES (%s,'["file:///work/it%%27s%%20%%23fresh"]');`
			}
			add := func(id string) {
				// The only formatting slot is an SQL-quoted ID.
				sql(t, db, fmt.Sprintf(insert, quote(id)))
			}
			add("old")
			ref, err := New(agent, cwd)
			if err != nil || !reflect.DeepEqual(ref.Before, []string{"old"}) {
				t.Fatalf("boundary: %+v %v", ref, err)
			}
			got, err := Resolve(*ref, cwd)
			if err != nil || got.ID != "" {
				t.Fatalf("empty conversation chose history: %+v %v", got, err)
			}
			// This launch saved nothing. Another terminal in the same folder
			// creates the sole new ID: uniqueness must not imply ownership.
			add("other-terminal")
			got, err = Resolve(*ref, cwd)
			if err == nil || !reflect.DeepEqual(got, *ref) {
				t.Fatalf("unowned identity adopted: %+v %v", got, err)
			}
			add("ambiguous")
			if _, err := Resolve(*ref, cwd); err == nil {
				t.Fatal("ambiguous history was guessed")
			}
			bound := Reference{Agent: agent, ID: "known-owned"}
			pinned, err := Resolve(bound, cwd)
			if err != nil || pinned.ID != bound.ID {
				t.Fatalf("pinned identity drifted: %+v %v", pinned, err)
			}
		})
	}
}

func TestClaudeSavedEncodedPath(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	const id = "11111111-1111-4111-8111-111111111111"
	for _, test := range []struct{ cwd, encoded string }{
		{"/work/project with spaces", "-work-project-with-spaces"},
		{"/work/it's #fresh@v2", "-work-it-s--fresh-v2"},
		{"/work/日本語", "-work----"},
		{"/work/🚀", "-work---"},
	} {
		t.Run(test.cwd, func(t *testing.T) {
			dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", test.encoded)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if saved, err := ClaudeSaved(test.cwd, id); err != nil || !saved {
				t.Fatalf("saved transcript not found: saved=%v err=%v", saved, err)
			}
		})
	}
}

func TestUnreadableHistoryNeverMeansEmpty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	db := filepath.Join(home, ".codex", "state_5.sqlite")
	sql(t, db, "CREATE TABLE unknown_schema (id TEXT);")
	if _, err := New("codex", "/work"); err == nil {
		t.Fatal("unreadable history treated as no old conversations")
	}
}

// claudeRoot points CLAUDE_CONFIG_DIR at a scratch dir for one test.
func claudeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	return root
}

// liveSession writes Claude's per-process file, ~/.claude/sessions/<pid>.json.
func liveSession(t *testing.T, root, pid, cwd, id string, updatedAt int64) {
	t.Helper()
	liveSessionIn(t, root, pid, cwd, id, updatedAt, "")
}

// liveSessionIn is liveSession for a Claude running in tmux pane pane
// ("<session>:@<window>.%<pane>", as Claude records it); "" leaves it out.
func liveSessionIn(t *testing.T, root, pid, cwd, id string, updatedAt int64, pane string) {
	t.Helper()
	dir := filepath.Join(root, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tmux := ""
	if pane != "" {
		tmux = fmt.Sprintf(`,"tmux":%q`, pane)
	}
	body := fmt.Sprintf(`{"pid":%s,"sessionId":%q,"cwd":%q,"status":"idle","updatedAt":%d%s}`, pid, id, cwd, updatedAt, tmux)
	if err := os.WriteFile(filepath.Join(dir, pid+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// transcriptFile creates conversation id's transcript for cwd and returns its path.
func transcriptFile(t *testing.T, root, cwd, id string) string {
	t.Helper()
	dir := filepath.Join(root, "projects", prompt.EncodeCwd(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClaudeTranscriptPrefersLiveSession(t *testing.T) {
	root := claudeRoot(t)
	cwd, other := "/work/a", "/work/b"
	liveSession(t, root, "1", cwd, "old", 1000)
	liveSession(t, root, "2", cwd, "new", 2000) // after /clear: same process dir, newer id
	liveSession(t, root, "3", other, "elsewhere", 3000)
	for _, id := range []string{"old", "pinned"} {
		transcriptFile(t, root, cwd, id)
	}
	transcriptFile(t, root, other, "elsewhere")
	want := transcriptFile(t, root, cwd, "new")
	got, err := ClaudeTranscript(cwd, "moomux-a", nil, "pinned")
	if err != nil || got != want {
		t.Fatalf("ClaudeTranscript = %q, %v; want %q", got, err, want)
	}
}

func TestClaudeTranscriptMatchesRealpath(t *testing.T) {
	root := claudeRoot(t)
	real := t.TempDir()
	if r, err := filepath.EvalSymlinks(real); err == nil {
		real = r // macOS: /var is a link to /private/var
	}
	link := filepath.Join(t.TempDir(), "wt")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	// Claude records the cwd it sees, with symlinks resolved.
	liveSession(t, root, "1", real, "live", 1000)
	want := transcriptFile(t, root, real, "live")
	got, err := ClaudeTranscript(link, "moomux-a", nil, "")
	if err != nil || got != want {
		t.Fatalf("ClaudeTranscript = %q, %v; want %q", got, err, want)
	}
}

func TestClaudeTranscriptFallsBackToPinned(t *testing.T) {
	root := claudeRoot(t)
	cwd := "/work/a"
	liveSession(t, root, "3", "/work/b", "elsewhere", 3000)
	if err := os.WriteFile(filepath.Join(root, "sessions", "4.json"), []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := transcriptFile(t, root, cwd, "pinned")
	got, err := ClaudeTranscript(cwd, "moomux-a", nil, "pinned")
	if err != nil || got != want {
		t.Fatalf("ClaudeTranscript = %q, %v; want %q", got, err, want)
	}
}

func TestClaudeTranscriptNone(t *testing.T) {
	root := claudeRoot(t)
	cwd := "/work/a"
	// No Claude records cwd, and a pinned id with no file: nothing to show.
	liveSession(t, root, "1", "/work/b", "elsewhere", 1000)
	for _, pinned := range []string{"", "missing"} {
		_, err := ClaudeTranscript(cwd, "moomux-a", nil, pinned)
		if err == nil || err.Error() != "no claude conversation found for this session" {
			t.Fatalf("ClaudeTranscript(%q) err = %v, want the not-found error", pinned, err)
		}
	}
}

// A fresh Claude records its session id at once but writes the transcript
// only with the first prompt. That is an empty chat, not a missing one, and
// never an older pinned conversation: that would show the wrong one.
func TestClaudeTranscriptNotWrittenYet(t *testing.T) {
	root := claudeRoot(t)
	cwd := "/work/a"
	liveSessionIn(t, root, "1", cwd, "fresh", 1000, "moomux-a:@1.%1")
	transcriptFile(t, root, cwd, "older")
	want := filepath.Join(root, "projects", prompt.EncodeCwd(cwd), "fresh.jsonl")
	for _, pinned := range []string{"", "older"} {
		got, err := ClaudeTranscript(cwd, "moomux-a", nil, pinned)
		if err != nil || got != want {
			t.Fatalf("ClaudeTranscript(%q) = %q, %v; want %q", pinned, got, err, want)
		}
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v, want it not written yet", want, err)
	}
}

// A plain project runs every session in the same folder: each session's
// chat is its own Claude, found by the tmux session Claude records, never
// whichever Claude in that folder changed last.
func TestClaudeTranscriptSharedFolderPicksOwnTmuxSession(t *testing.T) {
	root := claudeRoot(t)
	cwd := "/work/plain"
	liveSessionIn(t, root, "1", cwd, "mine", 1000, "moomux-a:@1.%1")
	liveSessionIn(t, root, "2", cwd, "theirs", 2000, "moomux-b:@2.%2")
	liveSession(t, root, "3", cwd, "untagged", 3000)
	for _, id := range []string{"theirs", "untagged", "pinned"} {
		transcriptFile(t, root, cwd, id)
	}
	want := transcriptFile(t, root, cwd, "mine")
	got, err := ClaudeTranscript(cwd, "moomux-a", nil, "pinned")
	if err != nil || got != want {
		t.Fatalf("ClaudeTranscript = %q, %v; want %q", got, err, want)
	}
}

// A parked session sharing a folder with a live one shows its own pinned
// conversation, not the live neighbour's.
func TestClaudeTranscriptSharedFolderSkipsOtherSessions(t *testing.T) {
	root := claudeRoot(t)
	cwd := "/work/plain"
	liveSessionIn(t, root, "2", cwd, "theirs", 2000, "moomux-b:@2.%2")
	transcriptFile(t, root, cwd, "theirs")
	want := transcriptFile(t, root, cwd, "pinned")
	got, err := ClaudeTranscript(cwd, "moomux-a", nil, "pinned")
	if err != nil || got != want {
		t.Fatalf("ClaudeTranscript = %q, %v; want %q", got, err, want)
	}
	if _, err := ClaudeTranscript(cwd, "moomux-a", nil, ""); err == nil {
		t.Fatal("with nothing pinned, the neighbour's conversation was shown")
	}
}

// Renaming a session renames its tmux session, but Claude wrote its tmux
// location once, at startup: the record keeps the old name. Its pane id
// survives the rename, so a record whose pane is one of this session's is
// this session's. A neighbour's pane still never counts.
func TestClaudeTranscriptRenamedSession(t *testing.T) {
	root := claudeRoot(t)
	cwd := "/work/plain"
	liveSessionIn(t, root, "1", cwd, "mine", 1000, "moomux-test-484c:@285.%572")
	liveSessionIn(t, root, "2", cwd, "theirs", 2000, "moomux-b:@2.%2")
	transcriptFile(t, root, cwd, "theirs")
	want := transcriptFile(t, root, cwd, "mine")
	got, err := ClaudeTranscript(cwd, "moomux-master-484c", []string{"%571", "%572"}, "")
	if err != nil || got != want {
		t.Fatalf("ClaudeTranscript = %q, %v; want %q", got, err, want)
	}
	if got, err := ClaudeTranscript(cwd, "moomux-master-484c", []string{"%571"}, ""); err == nil {
		t.Fatalf("ClaudeTranscript = %q with no pane of ours recorded, want the not-found error", got)
	}
}

func TestLatestAntigravityPicksNewestTopLevelConversation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	db := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")

	realDir := filepath.Join(t.TempDir(), "wt with spaces #1")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "wt-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}

	sql(t, db, `CREATE TABLE conversation_summaries (
		conversation_id TEXT,
		last_modified_time TEXT,
		workspace_uris TEXT,
		non_top_level INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO conversation_summaries VALUES
		('older', '2026-09-01 10:00:00+00:00', '["file://`+resolved+`"]', 0),
		('newest', '2026-09-02 10:00:00+00:00', '["file://`+resolved+`"]', 0),
		('subagent', '2026-09-03 10:00:00+00:00', '["file://`+resolved+`"]', 1),
		('other-wt', '2026-09-04 10:00:00+00:00', '["file:///other/wt"]', 0);`)

	if got := LatestAntigravity(linkDir); got != "newest" {
		t.Fatalf("LatestAntigravity(%q) = %q, want newest", linkDir, got)
	}

	// A worktree with only a subagent row must not adopt the subagent.
	subOnly := filepath.Join(t.TempDir(), "sub-only")
	if err := os.MkdirAll(subOnly, 0o700); err != nil {
		t.Fatal(err)
	}
	subResolved, _ := filepath.EvalSymlinks(subOnly)
	sql(t, db, `INSERT INTO conversation_summaries VALUES
		('only-sub', '2026-09-05 10:00:00+00:00', '["file://`+subResolved+`"]', 1);`)
	if got := LatestAntigravity(subOnly); got != "" {
		t.Fatalf("LatestAntigravity(subOnly) = %q, want empty", got)
	}
}

func TestLatestAntigravityFallsBackWithoutNonTopLevelColumn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	db := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
	sql(t, db, `CREATE TABLE conversation_summaries (
		conversation_id TEXT,
		last_modified_time TEXT,
		workspace_uris TEXT
	);
	INSERT INTO conversation_summaries VALUES
		('old', '2026-09-01 10:00:00+00:00', '["file:///wt/a"]'),
		('new', '2026-09-02 10:00:00+00:00', '["file:///wt/a"]');`)
	if got := LatestAntigravity("/wt/a"); got != "new" {
		t.Fatalf("LatestAntigravity = %q, want new", got)
	}
}

func TestAntigravityHistorySkipsEmptyDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	db := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := New("antigravity", "/wt/a")
	if err != nil || len(ref.Before) != 0 {
		t.Fatalf("New(antigravity) with empty db = %+v, %v", ref, err)
	}
}
