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
		{"isSidechain is skipped", tline(t, "assistant", blocks(map[string]any{"type": "text", "text": "x"}), map[string]any{"isSidechain": true}), nil},
		{"attachment is skipped", tline(t, "attachment", nil, map[string]any{"attachment": map[string]any{"type": "file"}}), nil},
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
