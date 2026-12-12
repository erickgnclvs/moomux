package chat

import "testing"

func TestCodexPaneMatches(t *testing.T) {
	const question = "Which test verifies the current conversation?"
	const answer = "The test verifies the current conversation in the marked pane."
	const composer = "\n──────────\n› Send a message\n──────────"
	const user = "› Which test verifies the\n  current conversation?"
	const reply = "• The test verifies the current\n  conversation in the marked pane."
	items := []Item{
		{Role: "user", Text: "Which test verifies the prior conversation?"},
		{Role: "assistant", Text: "The first test checks the previous conversation."},
		{Role: "user", Text: question},
		{Role: "assistant", Text: answer},
	}
	for _, tc := range []struct {
		name, screen string
		want         bool
	}{
		{"active question", user + composer, true},
		{"active answer", reply + composer, true},
		{"sticky question", "› " + question + "\n  partial scrollback under the sticky header\n\n" + reply + composer, true},
		{"prefix without corroboration", "› " + question + "\n  and some other question" + composer, false},
		{"activity under messages", user + "\n    ▸ Ran a tool\n\n" + reply + "\n    ▸ Read 2 files" + composer, true},
		{"tools after reply", reply + "\n    ▸ Run tests\n\n• Working" + composer, true},
		{"other question", "› A different conversation in this directory\n\n" + reply + composer, false},
		{"old reply", "• " + items[1].Text + composer, false},
		{"old question", "› " + items[0].Text + composer, false},
		{"different ending", reply + "\n  But also something else." + composer, false},
		{"draft", "──────────\n" + user + "\n──────────", false},
		{"no composer", user + "\n\n" + reply, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexPaneMatches(items, tc.screen); got != tc.want {
				t.Errorf("matched %t", got)
			}
		})
	}
	if codexPaneMatches([]Item{{Role: "user", Text: "continue"}}, "› continue"+composer) {
		t.Fatal("a short acknowledgment matched on its own")
	}
	if codexPaneMatches([]Item{{Role: "assistant", Text: answer, Cut: true}}, reply+composer) {
		t.Fatal("truncated text identified a chat")
	}
}

func TestCodexStatusID(t *testing.T) {
	const id = "019a1234-0000-7000-8000-000000000111"
	const header = "  >_ Session status    v0.177.3\n\n"
	const tabs = "   Overview   Configuration   Session\n\n"
	const field = "  Session:  " + id + "\n"
	const footer = "\n  ←/→ tabs · ↑/↓ select · c copy all · esc close\n"
	for _, s := range []string{
		"› " + header + tabs + field + footer,
		header + "  Try Configuration Session\n" + field + footer,
		header + tabs + field + "  This is a description\n",
		header + tabs + field + footer + "──────────\n› Try esc\n──────────",
		header + tabs + field + header + tabs + footer,
		header + tabs + "  Forked from: " + id + footer,
		header + tabs + field + field + footer,
	} {
		if got := codexStatusID(s); got != "" {
			t.Errorf("trusted %q", s)
		}
	}
	// At 28 columns the version disappears, only the selected tab
	// fits and the ID wraps across three lines.
	narrow := "  >_ Session status\n\n  ‹  Session\n\n  Session:\n             " + id[:13] + "\n             " + id[13:26] + "\n             " + id[26:] + "\n  ←→  ↑/↓/j/k  c all  esc\n"
	if codexStatusID(narrow) != id {
		t.Error("missing narrow Session field")
	}
	if codexStatusID("  Previous text\n"+header+tabs+"› Session: "+id+footer) != id {
		t.Error("missed the selected Session field")
	}
}
