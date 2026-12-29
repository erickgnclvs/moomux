package chat

import (
	"strings"
	"testing"
)

// These captures end with the cursor on the line above the bottom rule.
func matchesBoxedInput(items []Item, screen string) bool {
	selection := CodexSelection{Screen: screen, CursorY: strings.Count(screen, "\n") - 1}
	return selection.matches(items, "", false)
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
			selection := CodexSelection{Screen: tc.screen, CursorY: tc.cursorY}
			if got := selection.matches(items, "", false); got != tc.want {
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

func TestCodexClippedPrompt(t *testing.T) {
	const prompt = "PANE-LAB ORIGINAL PROMPT: Please document each stage of the synthetic ledger review."
	const preview = "› PANE-LAB ORIGINAL PROMPT: Please document ea…"
	const activeLine = "Ledger line 28 contains a deliberately long description of its synthetic inventory and its review status."
	const activeAnswer = "ACTIVE LEDGER BEGIN.\n\nLedger line 27 records the description of its synthetic inventory and its review status.\n\n" +
		activeLine + "\n\nACTIVE LEDGER END."
	const activeTail = "\n  description of its synthetic inventory and its\n  review status.\n\n" +
		"  Ledger line 28 contains a deliberately long\n  description of its synthetic inventory and its\n  review status.\n\n" +
		"  ACTIVE LEDGER END.\n\n• Working (0s • esc to interrupt)"
	const finalLine = "Review line 31 records a synthetic outcome for the remaining inventory and verifies its independent order."
	const finalAnswer = "FINAL LEDGER BEGIN.\n\nReview line 30 records the earlier inventory results.\n\n" + finalLine + "\n\nFINAL LEDGER END."
	const finalTail = "\n\n  Review line 31 records a synthetic outcome for\n  the remaining inventory and verifies its\n  independent order.\n\n  FINAL LEDGER END."
	const fullAnswer = "The synthetic ledger is complete and the two files agree."
	const fullReply = "\n\n• The synthetic ledger is complete and the two\n  files agree."
	const question = "\n\n  Question 1/1 (1 unanswered)\n\n  Which ledger?\n\n› 1. Synthetic ledger\n\n  enter to submit answer | esc to interrupt"
	const approval = "\n\n  Would you like to run the following command?\n\n  $ echo sample\n\n› 1. Yes\n\n  Press enter to confirm or esc to cancel"
	rule := strings.Repeat("─", 48)
	composer := func(draft string) string {
		return "\n\n" + rule + "\n" + draft + "\n" + rule + "\n  gpt-5.4 medium · ./fixture/"
	}
	input := composer("› Ask Codex to do anything")
	prior := []Item{
		{Role: "user", Text: "Review the previous inventory."},
		{Role: "assistant", Text: "Review line 19 records an older synthetic outcome for the other inventory. Older ledger finished."},
		{Role: "user", Text: prompt},
	}
	commentary := Item{Role: "assistant", Text: activeAnswer}
	active := append(prior, commentary)
	idle := append(prior, commentary, Item{Role: "assistant", Text: finalAnswer})
	complete := append(prior, Item{Role: "assistant", Text: fullAnswer})
	cut := append(prior, commentary, Item{Role: "assistant", Text: finalAnswer, Cut: true})

	for _, tc := range []struct {
		name, screen string
		items        []Item
		want         bool
	}{
		{"active reply tail", preview + activeTail + input, active, true},
		{"idle reply tail", preview + finalTail + input, idle, true},
		{"complete reply", preview + fullReply + input, complete, true},
		{"stale complete reply", preview + fullReply + input, append(complete, commentary), false},
		{"short prompt and long reply", "› Continue" + finalTail + input, []Item{
			{Role: "user", Text: "Continue"}, {Role: "assistant", Text: finalAnswer},
		}, true},
		{"tail without matching prompt", "› Go ahead" + finalTail + input, []Item{
			{Role: "user", Text: "Continue"}, {Role: "assistant", Text: finalAnswer},
		}, false},
		{"tail starts inside word", preview + strings.Replace(finalTail, "Review line", "view line", 1) + input, idle, false},
		{"tail after a tool", preview + "\n    ▸ Ran a tool" + finalTail + input, idle, false},
		{"different preview", strings.Replace(preview, "document", "describe", 1) + finalTail + input, idle, false},
		{"short preview", strings.TrimSuffix(preview, "a…") + "…" + finalTail + input, idle, false},
		{"full width preview", strings.TrimSuffix(preview, "…") + "c…" + finalTail + input, idle, false},
		{"off-top preview", "  Earlier output\n" + preview + finalTail + input, idle, false},
		{"preview alone", preview + input, idle, false},
		{"preview in the draft", strings.TrimPrefix(finalTail, "\n\n") + composer(preview), idle, false},
		{"no saved reply", preview + finalTail + input, prior, false},
		{"different reply tail", preview + strings.Replace(finalTail, "remaining", "unrelated", 1) + input, idle, false},
		{"incomplete visible tail", preview + strings.TrimSuffix(finalTail, "\n\n  FINAL LEDGER END.") + input, idle, false},
		{"cut saved reply", preview + finalTail + input, cut, false},
		{"short reply tail", preview + "\n\n  FINAL LEDGER END." + input, idle, false},
		{"previous turn tail", preview + "\n\n  Review line 19 records an older synthetic\n  outcome for the other inventory. Older ledger\n  finished." + input, idle, false},
		{"earlier reply in this turn", preview + activeTail + input, idle, false},
		{"trailing reply text", preview + finalTail + "\n  Unrelated text appeared after the ledger." + input, idle, false},
		{"question overlay", preview + finalTail + question, idle, false},
		{"approval overlay", preview + finalTail + approval, idle, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selection := CodexSelection{
				Screen: tc.screen, Columns: 48, CursorY: strings.Count(tc.screen, "\n") - 2,
				AcceptWaitCandidate: func(string, string) bool { return true },
			}
			if got := selection.matches(tc.items, "", false); got != tc.want {
				t.Fatalf("matched %t, want %t for pane:\n%s", got, tc.want, tc.screen)
			}
		})
	}
}

func TestCodexRenderedAnswer(t *testing.T) {
	const input = "\n──────────\n› Send a message\n──────────"
	const answer = "Compare [the two previews](.build/why.htm) before choosing a view."
	const shown = "Compare the two previews\n  (.build/why.htm) before choosing a view."
	for _, tc := range []struct {
		name, saved, visible string
		want                 bool
	}{
		{"unchanged", answer, answer, true},
		{"local link", answer, shown, true},
		{"remote link", "See [the open change](https://example.test/review) for the result.", "See the open change\n  (https://example.test/review) for the result.", true},
		{"wrong link", answer, strings.Replace(shown, "why.htm", "old.htm", 1), false},
		{"hidden destination", answer, "Compare the two previews before choosing a view.", false},
		{"file link by name", "Created [notes.txt](/work/sample/notes.txt) as you asked.", "Created notes.txt as you asked.", true},
		{"file link by another name", "Created [the notes](/work/sample/notes.txt) as you asked.", "Created the notes as you asked.", false},
		{"inline formatting", "The **Mac** app is on `0.8.8` and the *current* core accepts one reply.", "The Mac app is on 0.8.8 and the current core\n  accepts one reply.", true},
		{"emphasis", "The next file is _ready_ to send. Read **both files**.", "The next file is ready to send. Read both\n  files.", true},
		{"literal underscores", "Open the first_file_name in the editor.", "Open the firstfilename in the editor.", false},
		{"duration in prose", "Read both files before sending.", "Read both files before sending.\n\n  Worked for 2s • then stopped.", false},
		{"literal code", "The literal sample is `[the file](file.md)` here.", "The literal sample is [the file](file.md) here.", true},
		{"code is not a link", "The literal sample is `[the file](file.md)` here.", "The literal sample is the file (file.md) here.", false},
		{"paragraphs", "The check passed.\n\nThe next file still needs a review.", "The check passed.\n\n  The next file still needs a review.\n  └ Tip: Press f3 to search.", true},
		{"list", "The title is long.\n\n- One item\n- Another **item** ending here.", "The title is long.\n\n  • One item\n  • Another item ending here.", true},
		{"missing paragraph", answer + "\n\nDo not send yet.", shown, false},
		{"extra paragraph", answer, shown + "\n\n  Do not send yet.", false},
		{"extra text after plain reply", "The next file still needs a review.", "The next file still needs a review.\n\n  Read the other file too.", false},
		{"short after rendering", "**Status** `is` *done*.", "Status is done.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []Item{{Role: "user", Text: "Check"}, {Role: "assistant", Text: tc.saved}}
			history := "› Check\n\n• " + tc.visible
			if got := matchesBoxedInput(items, history+input); got != tc.want {
				t.Errorf("current reply matched %t", got)
			}
			items = append(items, Item{Role: "user", Text: "Continue"})
			screen := history + "\n\n  Worked for <1s • 10:32 AM\n\n› Continue" + input
			if got := matchesBoxedInput(items, screen); got != tc.want {
				t.Errorf("reply before short follow-up matched %t", got)
			}
		})
	}
	if matchesBoxedInput([]Item{{Role: "user", Text: answer}}, "› "+shown+input) {
		t.Error("rendered formatting changed the user prompt")
	}
	if matchesBoxedInput([]Item{{Role: "assistant", Text: answer, Cut: true}}, "• "+shown+input) {
		t.Error("matched a truncated reply")
	}
}

func TestCodexShortFollowUp(t *testing.T) {
	const previous = "Both files are ready for your review."
	const plan = "• Model changed to gpt-5.4 medium for Plan mode."
	const composer = "\n\n• Working (9s • esc to interrupt)\n──────────\n› Send a message\n──────────"
	items := []Item{{Role: "user", Text: "Check the files, please."}, {Role: "assistant", Text: previous}, {Role: "user", Text: "Continue"}}
	for _, tc := range []struct {
		screen string
		ok     bool
	}{
		{"• Both files are ready\n  for your review.\n\n  Worked for 2s\n\n› Continue", true},
		{"• " + previous + "\n\n  Worked for <1s • 6:12 PM\n\n" + plan + "\n\n› Continue", true},
		{plan + "\n\n› Continue", false},
		{"• " + previous + "\n\n" + plan + " But other work is active.\n\n› Continue", false},
		{"• " + previous + "\n\n" + plan + "\n  A different response\n\n› Continue", false},
		{"• " + previous + "\n\n• Another response entirely\n\n" + plan + "\n\n› Continue", false},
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

func TestCodexInputWithBlankRows(t *testing.T) {
	const rule = "─────────────────────"
	items := []Item{{Role: "user", Text: "Run the check in the foreground, then say DONE."}, {Role: "assistant", Text: "DONE"}}
	screen := func(prompt string) string {
		return "› " + prompt + "\n\n▸ Worked for 29s • 8:02 PM\n\n• DONE\n\n\n" + rule + "\n›\n\n\n" + rule + "\n  model · folder"
	}
	match := func(s string) bool {
		return CodexSelection{Screen: s, CursorY: strings.Count(s[:strings.LastIndex(s, "›")], "\n")}.matches(items, "", false)
	}
	if !match(screen(items[0].Text)) {
		t.Error("blank rows in the input hid the conversation")
	}
	if match(screen("Run another check in the background.")) {
		t.Error("matched another conversation")
	}
}

func TestCodexPromptBrokenInsideAPath(t *testing.T) {
	const rule = "─────────────────────"
	items := []Item{{Role: "user", Text: "Run /sample/folder/tool and\n\nreport the result."}}
	match := func(prompt string) bool { return matchesBoxedInput(items, "› "+prompt+"\n\n"+rule+"\n›\n"+rule) }
	if !match("Run /sample/\n  folder/tool and\n\n  report the result.") {
		t.Error("a path broken across rows hid the conversation")
	}
	for _, other := range []string{"Run /sample/ folder/tool and\n  report the result.", "Run /sample/\n  folder/tool and\n  report", "Run /sample/\n  folder/tool and\n  report the result. Twice."} {
		if match(other) {
			t.Errorf("matched %q", other)
		}
	}
}
