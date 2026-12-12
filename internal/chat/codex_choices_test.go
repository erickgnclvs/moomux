package chat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexChoiceLabels(t *testing.T) {
	home := t.TempDir()
	const id = "019a1234-0000-7000-8000-000000000111"
	index := filepath.Join(home, "session_index.jsonl")
	title := func() string {
		t.Helper()
		got := codexChoices(home, []CodexChoice{{Thread: id}})
		if len(got.Choices) != 1 || got.Choices[0].Thread != id || len(got.Items) != 0 || got.Thread != "" {
			t.Fatalf("unexpected choice response: %+v", got)
		}
		b, err := json.Marshal(got)
		if err != nil || strings.Contains(string(b), "started_at") {
			t.Fatalf("invalid start time should be omitted: %s (%v)", b, err)
		}
		return got.Choices[0].Title
	}
	if title() != "" {
		t.Fatal("missing index should leave a chat unnamed")
	}
	entry := func(name string) string {
		t.Helper()
		b, err := json.Marshal(map[string]string{"id": id, "thread_name": name})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(index, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(entry("old") + strings.Repeat("x", 1<<20) + "\n")
	if title() != "" {
		t.Fatal("read outside the index window")
	}
	write(entry("Partial") + "bad\n" + entry("  Check\n  this\t title  ") + strings.TrimSpace(entry("incomplete")))
	if got := title(); got != "Check this title" {
		t.Fatalf("label %q", got)
	}
	write(entry(strings.Repeat("星", 105)))
	if got := title(); got != strings.Repeat("星", 99)+"…" {
		t.Fatalf("long label %q", got)
	}
	real := filepath.Join(home, "alternate.jsonl")
	if err := os.Rename(index, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, index); err != nil {
		t.Fatal(err)
	}
	if title() != "" {
		t.Fatal("followed a symlinked index")
	}
}
