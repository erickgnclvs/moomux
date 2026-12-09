package chat

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

const ts = "2026-12-04T10:00:00.000Z"

// tline builds one transcript entry the way Claude writes it: content goes
// under message.content, extra is merged at the top level.
func tline(t *testing.T, typ string, content any, extra map[string]any) []byte {
	t.Helper()
	e := map[string]any{"type": typ, "uuid": "u1", "timestamp": ts}
	if content != nil {
		e["message"] = map[string]any{"content": content}
	}
	maps.Copy(e, extra)
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func blocks(bs ...map[string]any) []map[string]any { return bs }

func TestParse(t *testing.T) {
	serverTool := map[string]any{"type": "server_tool_use", "id": "srv_1", "name": "web_search"}
	serverRaw, _ := json.Marshal(serverTool)
	result := map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"}
	cases := []struct {
		name string
		line []byte
		want []Item
	}{
		{"assistant text",
			tline(t, "assistant", blocks(map[string]any{"type": "text", "text": "hi"}), nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "assistant", Kind: "text", Text: "hi"}}},
		{"empty thinking is skipped",
			tline(t, "assistant", blocks(map[string]any{"type": "thinking", "thinking": "", "signature": "sig"}), nil),
			nil},
		{"thinking",
			tline(t, "assistant", blocks(map[string]any{"type": "thinking", "thinking": "plan", "signature": "sig"}), nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "assistant", Kind: "thinking", Text: "plan"}}},
		{"tool_use summary is the command's first line",
			tline(t, "assistant", blocks(map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash",
				"input": map[string]any{"command": "git status\ngit diff", "description": "Show status"}}), nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "assistant", Kind: "tool_call", Tool: "Bash", ToolID: "toolu_1",
				Summary: "git status", Text: `{"command":"git status\ngit diff","description":"Show status"}`}}},
		{"tool_result list joins text and counts images",
			tline(t, "user", blocks(map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": blocks(
				map[string]any{"type": "text", "text": "a"},
				map[string]any{"type": "image", "source": map[string]any{"data": "AAAA"}},
				map[string]any{"type": "text", "text": "b"})}), nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "a\nb", Images: 1}}},
		{"tool_result error",
			tline(t, "user", blocks(map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "boom", "is_error": true}), nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "boom", Error: true}}},
		{"user string content",
			tline(t, "user", "fix it", nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "text", Text: "fix it"}}},
		{"isMeta is skipped", tline(t, "user", "caveat", map[string]any{"isMeta": true}), nil},
		{"a meta prompt Claude Code sent on its own is a note",
			tline(t, "user", "Another Claude session sent a message:\n<cross-session-message from-name=\"e1\">hi</cross-session-message>",
				map[string]any{"isMeta": true, "promptSource": "system", "turnOrigin": "peer"}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "note", Summary: "prompt",
				Text: "Another Claude session sent a message:\n<cross-session-message from-name=\"e1\">hi</cross-session-message>"}}},
		{"isSidechain is skipped", tline(t, "assistant", blocks(map[string]any{"type": "text", "text": "x"}), map[string]any{"isSidechain": true}), nil},
		{"attachment is skipped", tline(t, "attachment", nil, map[string]any{"attachment": map[string]any{"type": "file"}}), nil},
		{"a message typed while Claude worked is user text",
			tline(t, "attachment", nil, map[string]any{"attachment": map[string]any{"type": "queued_command", "prompt": "can i disconnect?", "commandMode": "prompt", "humanTurn": true}}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "text", Text: "can i disconnect?"}}},
		{"a queued message's image is a note",
			tline(t, "attachment", nil, map[string]any{"attachment": map[string]any{"type": "queued_command",
				"prompt": blocks(map[string]any{"type": "text", "text": "look"}, map[string]any{"type": "image", "source": map[string]any{"data": "AAAA"}})}}),
			[]Item{
				{ID: "u1:0", TS: ts, Role: "user", Kind: "text", Text: "look"},
				{ID: "u1:1", TS: ts, Role: "user", Kind: "note", Summary: "image", Images: 1}}},
		{"a queued task notification is a note",
			tline(t, "attachment", nil, map[string]any{"attachment": map[string]any{"type": "queued_command", "commandMode": "task-notification",
				"prompt": "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>"}}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "note", Summary: "task-notification",
				Text: "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>"}}},
		{"a queued meta message is skipped",
			tline(t, "attachment", nil, map[string]any{"attachment": map[string]any{"type": "queued_command", "isMeta": true, "prompt": "<cross-session-message>hi</cross-session-message>"}}), nil},
		{"bad JSON is skipped", []byte(`{"type":"user","message":`), nil},
		{"whitespace-only text is skipped", tline(t, "user", " \n\t", nil), nil},
		{"user text starting with a tag is a note",
			tline(t, "user", "<task-notification>\n<task-id>1</task-id>\n</task-notification>", nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "note", Summary: "task-notification",
				Text: "<task-notification>\n<task-id>1</task-id>\n</task-notification>"}}},
		{"compact summary is a note",
			tline(t, "user", "This session is being continued…", map[string]any{"isCompactSummary": true}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "note", Summary: "compacted", Text: "This session is being continued…"}}},
		{"user image is a note",
			tline(t, "user", blocks(map[string]any{"type": "text", "text": "look"}, map[string]any{"type": "image", "source": map[string]any{"data": "AAAA"}}), nil),
			[]Item{
				{ID: "u1:0", TS: ts, Role: "user", Kind: "text", Text: "look"},
				{ID: "u1:1", TS: ts, Role: "user", Kind: "note", Summary: "image", Images: 1}}},
		{"Edit's structuredPatch is the result's patch",
			tline(t, "user", blocks(result), map[string]any{"toolUseResult": map[string]any{
				"filePath": "/w/a.go", "oldString": "old", "newString": "new",
				"structuredPatch": []any{map[string]any{"oldStart": 219, "oldLines": 3, "newStart": 219, "newLines": 3,
					"lines": []string{" ctx", "-old", "+new"}}}}}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "ok",
				Patch: []Patch{{File: "/w/a.go", Hunks: []Hunk{{OldStart: 219, NewStart: 219, Lines: []string{" ctx", "-old", "+new"}}}}}}}},
		{"Bash's bashEditDiff is the result's patch, with more_files",
			tline(t, "user", blocks(result), map[string]any{"toolUseResult": map[string]any{
				"stdout": "", "bashEditDiff": map[string]any{"moreFiles": 2, "files": []any{
					map[string]any{"filePath": "/w/a.go", "hunks": []any{
						map[string]any{"oldStart": 1, "oldLines": 1, "newStart": 1, "newLines": 2, "lines": []string{" a", "+b"}},
						map[string]any{"oldStart": 9, "oldLines": 1, "newStart": 10, "newLines": 0, "lines": []string{"-z"}}}},
					map[string]any{"filePath": "/w/b.go", "hunks": []any{
						map[string]any{"oldStart": 3, "oldLines": 1, "newStart": 3, "newLines": 1, "lines": []string{"-x", "+y"}}}}}}}}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "ok", MoreFiles: 2,
				Patch: []Patch{
					{File: "/w/a.go", Hunks: []Hunk{{OldStart: 1, NewStart: 1, Lines: []string{" a", "+b"}}, {OldStart: 9, NewStart: 10, Lines: []string{"-z"}}}},
					{File: "/w/b.go", Hunks: []Hunk{{OldStart: 3, NewStart: 3, Lines: []string{"-x", "+y"}}}}}}}},
		{"bashEditDiff without files gives no patch",
			tline(t, "user", blocks(result), map[string]any{"toolUseResult": map[string]any{
				"bashEditDiff": map[string]any{"files": []any{}, "moreFiles": 0}}}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "ok"}}},
		{"string toolUseResult gives no patch",
			tline(t, "user", blocks(result), map[string]any{"toolUseResult": "Error: file not found"}),
			[]Item{{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "ok"}}},
		{"a patch is not guessed onto one of several results",
			tline(t, "user", blocks(result, map[string]any{"type": "tool_result", "tool_use_id": "toolu_2", "content": "ok"}),
				map[string]any{"toolUseResult": map[string]any{"filePath": "/w/a.go",
					"structuredPatch": []any{map[string]any{"oldStart": 1, "newStart": 1, "lines": []string{"+a"}}}}}),
			[]Item{
				{ID: "u1:0", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_1", Text: "ok"},
				{ID: "u1:1", TS: ts, Role: "user", Kind: "tool_result", ToolID: "toolu_2", Text: "ok"}}},
		{"unknown block type keeps its raw JSON",
			tline(t, "assistant", blocks(serverTool), nil),
			[]Item{{ID: "u1:0", TS: ts, Role: "assistant", Kind: "unknown", Summary: "server_tool_use", Text: string(serverRaw)}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Parse(c.line)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("Parse:\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestParseCapsText(t *testing.T) {
	// Two-byte runes after one ASCII byte: byte maxText falls mid-rune, so a
	// cut that does not walk back shows as invalid UTF-8.
	long := "a" + strings.Repeat("é", 10<<10) // 20 KiB
	got := Parse(tline(t, "assistant", blocks(map[string]any{"type": "text", "text": long}), nil))
	if len(got) != 1 {
		t.Fatalf("items = %d, want 1", len(got))
	}
	it := got[0]
	if !it.Cut || len(it.Text) > maxText || len(it.Text) < maxText-4 || !utf8.ValidString(it.Text) {
		t.Fatalf("cut=%v len=%d valid=%v, want cut at most %d bytes on a rune boundary", it.Cut, len(it.Text), utf8.ValidString(it.Text), maxText)
	}
}

func TestParseCapsPatch(t *testing.T) {
	// Three hunks of 6 KiB lines: the third line of the second hunk passes
	// maxText, so it and the whole third hunk go.
	line := "+" + strings.Repeat("x", 3<<10-1)
	hunk := map[string]any{"oldStart": 1, "newStart": 1, "lines": []string{line, line}}
	got := Parse(tline(t, "user", blocks(map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"}),
		map[string]any{"toolUseResult": map[string]any{"filePath": "/w/a.go",
			"structuredPatch": []any{hunk, map[string]any{"oldStart": 9, "newStart": 9, "lines": []string{line, line, line}}, hunk}}}))
	if len(got) != 1 || len(got[0].Patch) != 1 {
		t.Fatalf("got %d items, want 1 with one file", len(got))
	}
	it := got[0]
	var lines, size int
	for _, h := range it.Patch[0].Hunks {
		for _, l := range h.Lines {
			lines++
			size += len(l)
		}
	}
	if !it.Cut || len(it.Patch[0].Hunks) != 2 || lines != 5 || size > maxText {
		t.Fatalf("cut=%v hunks=%d lines=%d bytes=%d, want cut, 2 hunks, 5 lines, at most %d bytes", it.Cut, len(it.Patch[0].Hunks), lines, size, maxText)
	}
}

// TestPatchWire pins the JSON the app decodes: its names are the contract.
func TestPatchWire(t *testing.T) {
	b, err := json.Marshal(Item{Kind: "tool_result", MoreFiles: 1,
		Patch: []Patch{{File: "/w/a.go", Hunks: []Hunk{{OldStart: 3, NewStart: 4, Lines: []string{"-x", "+y"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `"patch":[{"file":"/w/a.go","hunks":[{"old_start":3,"new_start":4,"lines":["-x","+y"]}]}],"more_files":1`
	if !strings.Contains(string(b), want) {
		t.Fatalf("got %s\nwant it to contain %s", b, want)
	}
}

func TestToolSummary(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{`{"file_path":"/a/b.go","old_string":"x"}`, "/a/b.go"},
		{`{"command":"","pattern":"TODO"}`, "TODO"},
		{`{"zeta":"z","alpha":"a","n":1}`, "a"},
		{`{"n":1}`, ""},
		{`{"prompt":"` + strings.Repeat("ab", 100) + `"}`, strings.Repeat("ab", 60)},
	}
	for _, c := range cases {
		if got := toolSummary(json.RawMessage(c.input)); got != c.want {
			t.Errorf("toolSummary(%s) = %q, want %q", c.input, got, c.want)
		}
	}
}
