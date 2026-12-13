package chat

import (
	"strings"
	"testing"
)

// These captures end with the cursor on the line above the bottom rule.
func matchesBoxedInput(items []Item, screen string) bool {
	return codexPaneMatches(items, screen, strings.Count(screen, "\n")-1)
}

func TestCodexShadedInput(t *testing.T) {
	const prompt = "Which upload checks are still running?"
	const answer = "The second check is still running."
	const sent = "› " + prompt + "\n\n• " + answer + "\n\n"
	const shaded = "› Ask Codex to do anything\n\n  ? for shortcuts"
	items := []Item{{Role: "user", Text: prompt}, {Role: "assistant", Text: answer}}
	for _, tc := range []struct {
		name, screen string
		cursorY      int
		want         bool
	}{
		{"suggestion", sent + shaded, 4, true},
		{"empty input", sent + "›\n\n  ? for shortcuts", 4, true},
		{"wrapped draft", sent + "› A long draft that\n  wraps here\n  and here\n\n  ? for shortcuts", 5, true},
		{"busy turn", "• " + answer + "\n\n• Working\n\n\n" + shaded, 5, true},
		{"hidden cursor", sent + shaded, -1, false},
		{"outside pane", sent + shaded, 100, false},
		{"cut off input", sent + "› Draft", 4, false},
		{"final newline alone", sent + "› Draft\n", 4, false},
		{"cursor above actual input", sent + "› Not a draft\n\n• A different answer\n\n" + shaded, 4, false},
		{"no prompt", sent + "  Not an input\n\n  ? for shortcuts", 4, false},
		{"mismatched borders", sent + "› Draft\n──────────", 4, false},
		{"suggestion matches", "• A different answer\n\n› " + prompt + "\n\n  ? for shortcuts", 2, false},
		{"rules inside a message", sent + "──────────\n› A different question\n──────────\n\n" + shaded, 8, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexPaneMatches(items, tc.screen, tc.cursorY); got != tc.want {
				t.Fatalf("matched %t, want %t", got, tc.want)
			}
		})
	}
}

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
			if got := matchesBoxedInput(items, tc.screen); got != tc.want {
				t.Errorf("matched %t", got)
			}
		})
	}
	const tip = "\n  └ Tip: Start a message with / to autocomplete slash commands."
	short := []Item{{Role: "user", Text: "Confirm the retry."}, {Role: "assistant", Text: answer}}
	if !matchesBoxedInput(short, "› Confirm the retry.\n\n"+reply+tip+composer) {
		t.Error("a Codex tip hid the complete answer to a short follow-up")
	}
	if matchesBoxedInput(short, "› A different thread.\n\n"+reply+tip+composer) ||
		matchesBoxedInput(short, "› Confirm the retry.\n\n"+reply+"\n  └ More work to do."+composer) ||
		matchesBoxedInput(short, "› Confirm the retry."+tip+composer) {
		t.Error("a tip or a partial match identified the wrong chat")
	}
	if matchesBoxedInput([]Item{{Role: "user", Text: "continue"}}, "› continue"+composer) {
		t.Fatal("a short acknowledgment matched on its own")
	}
	if matchesBoxedInput([]Item{{Role: "assistant", Text: answer, Cut: true}}, reply+composer) {
		t.Fatal("truncated text identified a chat")
	}
}

func TestCodexShortFollowUp(t *testing.T) {
	const previous = "Both files are ready for your review."
	const composer = "\n\n• Working (9s • esc to interrupt)\n──────────\n› Send a message\n──────────"
	items := []Item{{Role: "user", Text: "Check the files, please."}, {Role: "assistant", Text: previous}, {Role: "user", Text: "Continue"}}
	for _, tc := range []struct {
		screen string
		ok     bool
	}{
		{"• Both files are ready\n  for your review.\n\n  Worked for 2s\n\n› Continue", true},
		{"• " + previous + "\n\n› A different prompt", false},
		{"• " + previous + "\n\n› Continue\n  but only the first step", false},
		{"• " + previous + "\n\n• Another response entirely\n\n› Continue", false},
		{"• " + previous + "\n\n› Different question\n\n› Continue", false},
		{"• " + previous, false},
		{"• Both files are ready\n\n› Continue", false},
		{"› Continue", false},
	} {
		if got := matchesBoxedInput(items, tc.screen+composer); got != tc.ok {
			t.Errorf("matched %t on %q", got, tc.screen)
		}
	}
	items[1].Cut = true
	if matchesBoxedInput(items, "• "+previous+"\n\n› Continue"+composer) {
		t.Error("a partial previous answer corroborated a short prompt")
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
