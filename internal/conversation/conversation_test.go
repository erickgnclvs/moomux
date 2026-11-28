package conversation

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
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
