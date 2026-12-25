package chat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// maxStepText caps one step's input, output or diff. An app fetches the
	// whole page on every poll, so this is well under maxText.
	maxStepText = 2 << 10
	// maxWork caps a page's steps together, newest first.
	maxWork = 128 << 10
)

// codexStep is one finished piece of Codex's work, as the items it shows as.
type codexStep struct {
	position int64
	items    []Item
}

// size approximates the step's share of a page.
func (s codexStep) size() int {
	n := 0
	for _, it := range s.items {
		n += 200 + len(it.Text) + len(it.Summary)
		for _, p := range it.Patch {
			n += len(p.File)
			for _, h := range p.Hunks {
				for _, l := range h.Lines {
					n += len(l) + 4
				}
			}
		}
	}
	return n
}

// addWork puts steps, newest first, among a page's messages by position. It
// runs after anything that reads the messages alone, such as a reply token.
// It reports whether older steps were left out to keep the page small.
func addWork(messages []Item, steps []codexStep) (items []Item, cut bool) {
	size, keep := 0, 0
	for _, s := range steps {
		if size += s.size(); size > maxWork {
			cut = true
			break
		}
		keep++
	}
	steps = slices.Clone(steps[:keep])
	slices.Reverse(steps)
	items = make([]Item, 0, len(messages)+2*keep)
	for _, m := range messages {
		position, _ := strconv.ParseInt(m.ID, 10, 64)
		for len(steps) > 0 && steps[0].position < position {
			items = append(items, steps[0].items...)
			steps = steps[1:]
		}
		items = append(items, m)
	}
	for _, s := range steps {
		items = append(items, s.items...)
	}
	return items, cut
}

// AddWork merges the steps a read with Work found into the page's items.
func (page *CodexPage) AddWork() {
	if len(page.steps) > 0 {
		page.Items, page.WorkCut = addWork(page.Items, page.steps)
	}
}

// Revise names the page's items and leaves them out when held names the same
// ones. Everything else, such as actions, is always sent: it changes alone.
func (page *CodexPage) Revise(held string) {
	data, _ := json.Marshal([]any{page.Thread, page.Transcript, page.WorkCut, page.Items})
	page.Revision = codexHistoryDigest("revision", data)
	if held == page.Revision {
		page.Unchanged, page.Items = true, []Item{}
	}
}

type codexChange struct {
	Type     string `json:"type"`
	Diff     string `json:"unified_diff"`
	Content  string `json:"content"`
	MovePath string `json:"move_path"`
}

// codexWork reads one finished step from a rollout line. Codex files a step
// when it ends, with its start time, so a call and its result come together.
// A kind it doesn't know gives none: what to show for it would be a guess.
func codexWork(line []byte, thread string, position int64) []Item {
	if !bytes.Contains(line, []byte(`"item_completed"`)) {
		return nil
	}
	var entry struct {
		Type    string `json:"type"`
		TS      string `json:"timestamp"`
		Payload struct {
			Type      string `json:"type"`
			ThreadID  string `json:"thread_id"`
			Started   int64  `json:"started_at_ms"`
			Completed int64  `json:"completed_at_ms"`
			Item      struct {
				Type    string                 `json:"type"`
				ID      string                 `json:"id"`
				Status  string                 `json:"status"`
				Command []string               `json:"command"`
				Output  string                 `json:"aggregated_output"`
				Changes map[string]codexChange `json:"changes"`
				Stderr  string                 `json:"stderr"`
				Summary []string               `json:"summary_text"`
				Server  string                 `json:"server"`
				Tool    string                 `json:"tool"`
				Args    json.RawMessage        `json:"arguments"`
				Result  struct {
					Content json.RawMessage `json:"content"`
				} `json:"result"`
				Kind  string `json:"kind"`
				Query string `json:"query"`
				Path  string `json:"path"`
			} `json:"item"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "event_msg" {
		return nil
	}
	event := entry.Payload
	if event.Type != "item_completed" || event.ThreadID != thread {
		return nil
	}
	at := func(ms int64) string {
		if ms <= 0 {
			return entry.TS
		}
		return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	id := strconv.FormatInt(position, 10)
	step := event.Item
	call := Item{ID: id + ":0", TS: at(event.Started), Role: "assistant", Kind: "tool_call", ToolID: step.ID}
	result := Item{ID: id + ":1", TS: at(event.Completed), Role: "user", Kind: "tool_result", ToolID: step.ID,
		Error: step.Status != "" && step.Status != "completed"}
	input := func(key string, value any) {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(map[string]any{key: value})
		call.Text = strings.TrimSpace(b.String())
	}
	switch step.Type {
	case "Reasoning":
		text := strings.TrimSpace(strings.Join(step.Summary, "\n\n"))
		if text == "" {
			return nil
		}
		call.Kind, call.ToolID = "thinking", ""
		call.Text, call.Cut = capAt(text, maxStepText)
		return []Item{call}
	case "CommandExecution":
		command := strings.Join(step.Command, " ")
		// ["/bin/zsh", "-lc", script]: the shell is Codex's, not the command.
		if c := step.Command; len(c) == 3 && (c[1] == "-lc" || c[1] == "-c") {
			command = c[2]
		}
		call.Tool = "shell"
		input("command", command)
		result.Text = step.Output
	case "FileChange":
		files := slices.Sorted(maps.Keys(step.Changes))
		if len(files) == 0 {
			return nil
		}
		call.Tool = "apply_patch"
		input("files", files)
		call.Summary = files[0]
		if n := len(files) - 1; n > 0 {
			call.Summary += fmt.Sprintf(" and %d more", n)
		}
		if result.Error {
			result.Text = step.Stderr
			break
		}
		var diffs []diffFile
		for _, f := range files {
			diffs = append(diffs, step.Changes[f].diff(f))
		}
		result.Patch, result.Cut = capPatches(diffs, maxStepText)
	case "McpToolCall":
		call.Tool = "mcp__" + step.Server + "__" + step.Tool
		call.Text = string(step.Args)
		result.Text, result.Images = resultText(step.Result.Content)
	case "Extension":
		if step.Kind != "web.search" {
			return nil
		}
		call.Tool = "web_search"
		input("query", step.Query)
	case "ImageView":
		call.Tool = "view_image"
		input("path", step.Path)
	default:
		return nil
	}
	if call.Summary == "" {
		call.Summary = toolSummary(json.RawMessage(call.Text))
	}
	var cut bool
	call.Text, call.Cut = capAt(call.Text, maxStepText)
	result.Text, cut = capAt(result.Text, maxStepText)
	result.Cut = result.Cut || cut
	return []Item{call, result}
}

// diff is a change in the shape Claude Code's patches have.
func (c codexChange) diff(path string) diffFile {
	if c.MovePath != "" {
		path = c.MovePath
	}
	whole := func(sign string) []string {
		var lines []string
		for l := range strings.Lines(c.Content) {
			lines = append(lines, sign+strings.TrimSuffix(l, "\n"))
		}
		return lines
	}
	switch c.Type {
	case "add":
		return diffFile{path, []hunk{{NewStart: 1, Lines: whole("+")}}}
	case "delete":
		return diffFile{path, []hunk{{OldStart: 1, Lines: whole("-")}}}
	}
	var hunks []hunk
	for l := range strings.Lines(c.Diff) {
		l = strings.TrimSuffix(l, "\n")
		var h hunk
		if strings.HasPrefix(l, "@@") {
			// "@@ -12,3 +12,4 @@", where a count of one is left out.
			if f := strings.Fields(l); len(f) > 2 {
				h.OldStart, h.NewStart = lineNumber(f[1]), lineNumber(f[2])
			}
			hunks = append(hunks, h)
		} else if len(hunks) > 0 && l != "" && strings.ContainsRune(" -+", rune(l[0])) {
			last := &hunks[len(hunks)-1]
			last.Lines = append(last.Lines, l)
		}
	}
	return diffFile{path, hunks}
}

// lineNumber reads 12 from "-12,3" or "+12".
func lineNumber(s string) int {
	s, _, _ = strings.Cut(s[1:], ",")
	n, _ := strconv.Atoi(s)
	return n
}
