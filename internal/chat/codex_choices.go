package chat

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// CodexChoice gives a thread ID, a label and a start time for an eligible
// conversation. Never use these fields to select a transcript automatically.
type CodexChoice struct {
	Thread    string    `json:"thread"`
	Title     string    `json:"title,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

func codexChoices(home string, choices []CodexChoice) CodexPage {
	labelCodexChoices(home, choices)
	slices.SortFunc(choices, func(a, b CodexChoice) int {
		return cmp.Or(b.StartedAt.Compare(a.StartedAt), strings.Compare(a.Thread, b.Thread))
	})
	return CodexPage{Items: []Item{}, Choices: choices}
}

// Session names are optional. A missing or stale index must never broaden
// the list of live writers. Use the latest complete rename for each ID.
func labelCodexChoices(home string, choices []CodexChoice) {
	path := filepath.Join(home, "session_index.jsonl")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	start := max(int64(0), info.Size()-(1<<20))
	data := make([]byte, info.Size()-start)
	if _, err := file.ReadAt(data, start); err != nil {
		return
	}
	if start != 0 {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	eligible := make(map[string]*CodexChoice, len(choices))
	for i := range choices {
		eligible[choices[i].Thread] = &choices[i]
	}
	for len(data) > 0 {
		line, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			break
		}
		data = rest
		var entry struct {
			ID    string `json:"id"`
			Title string `json:"thread_name"`
		}
		if json.Unmarshal(line, &entry) != nil || eligible[entry.ID] == nil {
			continue
		}
		title := []rune(strings.Join(strings.Fields(entry.Title), " "))
		if len(title) > 100 {
			title = append(title[:99], '…')
		}
		eligible[entry.ID].Title = string(title)
	}
}
