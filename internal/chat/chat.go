// Package chat reads Claude and Codex transcripts into shared chat items.
// It never writes to an agent or its transcript.
package chat

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// ErrPromptUnconfirmed means Enter may have submitted a prompt.
var ErrPromptUnconfirmed = errors.New("couldn't confirm prompt submission")

// PromptPreview is the unsent input a client can offer to set aside.
// A folded paste can stay in Claude but its placeholder is not an editable copy.
type PromptPreview struct {
	Text      string
	Token     string
	StashOnly bool
}

const (
	// backlog limits both the opening frame and each older page.
	backlog = 300
	// maxText caps one item's text, in bytes. One transcript line has
	// reached 1.3 MB (a tool result); the cut is marked so a client can say
	// the full text is in the terminal.
	maxText = 16 << 10
)

// Item is one renderable piece of a conversation: one content block of one
// transcript entry. Its JSON is a wire contract with the front ends (see
// docs/wire-protocol.md), so the names do not change.
type Item struct {
	// ID is the entry's uuid, ":" and the block's index: stable across
	// resets, so a client can key on it.
	ID string `json:"id"`
	// TS is the entry's timestamp as Claude wrote it.
	TS string `json:"ts"`
	// Role is "user" or "assistant".
	Role string `json:"role"`
	// Kind is text, thinking, tool_call, tool_result, note or unknown.
	Kind string `json:"kind"`
	// Text is the text, the thinking, a tool call's input JSON, a tool's
	// output, a note's body, or an unknown block's raw JSON.
	Text string `json:"text,omitempty"`
	// Tool is a tool call's tool name.
	Tool string `json:"tool,omitempty"`
	// Summary is a tool call's one line from its input; a note's tag name,
	// "compacted" or "image"; an unknown block's type.
	Summary string `json:"summary,omitempty"`
	// ToolID pairs a tool_result with its tool_call.
	ToolID string `json:"tool_id,omitempty"`
	// Error marks a tool_result Claude saw as failed.
	Error bool `json:"error,omitempty"`
	// Images counts images left out: they are never sent.
	Images int `json:"images,omitempty"`
	// Cut marks Text, or Patch's lines, as capped at maxText.
	Cut bool `json:"cut,omitempty"`
	// Patch is a tool_result's file diffs, as Claude Code shows them in its
	// terminal: Edit, Write and MultiEdit's structuredPatch, or the files a
	// Bash command changed.
	Patch []Patch `json:"patch,omitempty"`
	// MoreFiles counts files a Bash command changed beyond those in Patch.
	MoreFiles int `json:"more_files,omitempty"`
}

// Patch is one file's diff.
type Patch struct {
	File  string `json:"file"`
	Hunks []Hunk `json:"hunks"`
}

// Hunk is one hunk of a Patch. Lines keep their leading " ", "-" or "+".
type Hunk struct {
	OldStart int      `json:"old_start"`
	NewStart int      `json:"new_start"`
	Lines    []string `json:"lines"`
}

// entry is the subset of a transcript line Parse reads.
type entry struct {
	Type             string `json:"type"`
	UUID             string `json:"uuid"`
	Timestamp        string `json:"timestamp"`
	Version          string `json:"version"`
	IsMeta           bool   `json:"isMeta"`
	IsSidechain      bool   `json:"isSidechain"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	Message          struct {
		// Content is a string or an array of blocks.
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// PromptSource is "system" on a prompt Claude Code sent on its own:
	// another session's message, a scheduled wakeup, an idle notice.
	PromptSource string `json:"promptSource"`
	// ToolUseResult is Claude Code's own record of a tool's result: an
	// object, or a string when the tool failed.
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	// Attachment is what an "attachment" line carries. A queued_command
	// one is a message the user typed while Claude worked, or a background
	// task's notice: Claude Code files these here, not as user lines.
	Attachment struct {
		Type   string          `json:"type"`
		IsMeta bool            `json:"isMeta"`
		Prompt json.RawMessage `json:"prompt"`
	} `json:"attachment"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// Parse turns one transcript line into its items. A queued_command
// attachment reads as a user message, and a meta prompt Claude Code sent on
// its own as a note. Any other line that is not a user or assistant message,
// is meta or a sidechain, or does not decode gives none: the caller skips it.
func Parse(line []byte) []Item {
	var e entry
	if json.Unmarshal(line, &e) != nil {
		return nil
	}
	if e.Type == "attachment" && e.Attachment.Type == "queued_command" && !e.Attachment.IsMeta {
		e.Type, e.Message.Content = "user", e.Attachment.Prompt
	}
	// A prompt Claude Code sent on its own is meta but starts a turn: a client
	// that can't see it reads the reply before it as narration of the work after.
	sent := e.Type == "user" && e.IsMeta && e.PromptSource == "system"
	if (e.Type != "user" && e.Type != "assistant") || (e.IsMeta && !sent) || e.IsSidechain {
		return nil
	}
	var items []Item
	add := func(i int, it Item) {
		it.ID = e.UUID + ":" + strconv.Itoa(i)
		it.TS, it.Role = e.Timestamp, e.Type
		it.Text, it.Cut = capText(it.Text)
		items = append(items, it)
	}
	text := func(i int, s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		it := Item{Kind: "text", Text: s}
		if e.IsCompactSummary {
			it.Kind, it.Summary = "note", "compacted"
		} else if m := leadingTag.FindStringSubmatch(s); e.Type == "user" && m != nil {
			// Harness output Claude Code files under the user's name: a
			// slash command, a background task finishing, shell output.
			it.Kind, it.Summary = "note", m[1]
		} else if sent {
			it.Kind, it.Summary = "note", "prompt"
		}
		add(i, it)
	}
	var s string
	if json.Unmarshal(e.Message.Content, &s) == nil {
		text(0, s)
		return items
	}
	var raws []json.RawMessage
	if json.Unmarshal(e.Message.Content, &raws) != nil {
		return nil
	}
	var results []int // where the tool_results are in items
	for i, raw := range raws {
		var b block
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		switch b.Type {
		case "text":
			text(i, b.Text)
		case "thinking":
			// Most thinking blocks carry only a signature: nothing to show.
			if strings.TrimSpace(b.Thinking) != "" {
				add(i, Item{Kind: "thinking", Text: b.Thinking})
			}
		case "tool_use":
			add(i, Item{Kind: "tool_call", Tool: b.Name, ToolID: b.ID, Summary: toolSummary(b.Input), Text: string(b.Input)})
		case "tool_result":
			out, images := resultText(b.Content)
			results = append(results, len(items))
			add(i, Item{Kind: "tool_result", ToolID: b.ToolUseID, Text: out, Images: images, Error: b.IsError})
		case "image":
			add(i, Item{Kind: "note", Summary: "image", Images: 1})
		default:
			logUnknown(b.Type, e.Version)
			add(i, Item{Kind: "unknown", Summary: b.Type, Text: string(raw)})
		}
	}
	// toolUseResult is the entry's, not a block's: with two results there is
	// no telling whose diff it is, so neither gets it.
	if len(results) == 1 {
		it := &items[results[0]]
		var cut bool
		it.Patch, it.MoreFiles, cut = patches(e.ToolUseResult)
		it.Cut = it.Cut || cut
	}
	return items
}

// diffFile and hunk are a file's diff as Claude Code writes it.
type diffFile struct {
	FilePath string `json:"filePath"`
	Hunks    []hunk `json:"hunks"`
}

type hunk struct {
	OldStart int      `json:"oldStart"`
	NewStart int      `json:"newStart"`
	Lines    []string `json:"lines"`
}

// patches reads the file diffs from a toolUseResult: Bash's bashEditDiff,
// or Edit, Write and MultiEdit's structuredPatch. Their lines together are
// capped at maxText bytes; the line that would pass it and everything after
// are left out, and cut says so.
func patches(raw json.RawMessage) (ps []Patch, more int, cut bool) {
	var r struct {
		FilePath        string `json:"filePath"`
		StructuredPatch []hunk `json:"structuredPatch"`
		BashEditDiff    struct {
			Files     []diffFile `json:"files"`
			MoreFiles int        `json:"moreFiles"`
		} `json:"bashEditDiff"`
	}
	if json.Unmarshal(raw, &r) != nil { // a string: the tool failed
		return nil, 0, false
	}
	files := r.BashEditDiff.Files
	if len(r.StructuredPatch) > 0 {
		files = append(files, diffFile{r.FilePath, r.StructuredPatch})
	}
	ps, cut = capPatches(files, maxText)
	return ps, r.BashEditDiff.MoreFiles, cut
}

// capPatches keeps files' diff lines up to limit bytes together.
func capPatches(files []diffFile, limit int) (ps []Patch, cut bool) {
	size := 0
	for _, f := range files {
		p := Patch{File: f.FilePath}
		for _, h := range f.Hunks {
			out := Hunk{OldStart: h.OldStart, NewStart: h.NewStart}
			for _, l := range h.Lines {
				if size += len(l); size > limit {
					cut = true
					break
				}
				out.Lines = append(out.Lines, l)
			}
			if len(out.Lines) > 0 {
				p.Hunks = append(p.Hunks, out)
			}
			if cut {
				break
			}
		}
		if len(p.Hunks) > 0 {
			ps = append(ps, p)
		}
		if cut {
			break
		}
	}
	return ps, cut
}

var leadingTag = regexp.MustCompile(`^<([A-Za-z][\w-]*)>`)

// capText cuts s to at most maxText bytes, on a rune boundary.
func capText(s string) (string, bool) { return capAt(s, maxText) }

func capAt(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// resultText flattens a tool_result's content: a string as is, a list's
// text parts joined by newlines, images counted, any other part named.
func resultText(content json.RawMessage) (string, int) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, 0
	}
	var parts []block
	if json.Unmarshal(content, &parts) != nil {
		return "", 0
	}
	var lines []string
	images := 0
	for _, p := range parts {
		switch p.Type {
		case "text":
			lines = append(lines, p.Text)
		case "image":
			images++
		default:
			lines = append(lines, "["+p.Type+"]")
		}
	}
	return strings.Join(lines, "\n"), images
}

// summaryKeys are the tool inputs that say what a call does, best first.
var summaryKeys = []string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt", "skill"}

// toolSummary is one line saying what a tool call does: the first
// non-empty string among summaryKeys, else the first string by sorted key;
// its first line, at most 120 runes.
func toolSummary(input json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(m[k], &s)
		return strings.TrimSpace(s)
	}
	pick := ""
	for _, k := range append(slices.Clone(summaryKeys), slices.Sorted(maps.Keys(m))...) {
		if pick = str(k); pick != "" {
			break
		}
	}
	line, _, _ := strings.Cut(pick, "\n")
	if utf8.RuneCountInString(line) > 120 {
		line = string([]rune(line)[:120])
	}
	return line
}

// unknownSeen dedupes the log line for a block type Parse does not know,
// per Claude version: a new type is worth one line, not one per block.
var unknownSeen sync.Map

func logUnknown(typ, version string) {
	if _, dup := unknownSeen.LoadOrStore(typ+"\x00"+version, true); !dup {
		slog.Info("chat: block type not shown in chat", "type", typ, "claude_version", version)
	}
}
