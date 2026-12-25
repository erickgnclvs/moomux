package chat

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

const workThread = "019a1234-0000-7000-8000-000000000111"

// done is an item_completed line as Codex 0.180.0 writes it.
func done(item string) string {
	return `{"timestamp":"2025-11-01T12:00:09.000Z","type":"event_msg","payload":{"type":"item_completed","thread_id":"` + workThread +
		`","turn_id":"t","item":` + item + `,"started_at_ms":1762000000120,"completed_at_ms":1762000001340}}`
}

func TestCodexWork(t *testing.T) {
	const call = `{"id":"7:0","ts":"2025-11-01T12:26:40.120Z","role":"assistant","kind":"tool_call","text":%s,"tool":%q,"summary":%q,"tool_id":"x"}`
	const result = `{"id":"7:1","ts":"2025-11-01T12:26:41.340Z","role":"user","kind":"tool_result",%s"tool_id":"x"%s}`
	pair := func(text, tool, summary, before, after string) string {
		quoted, _ := json.Marshal(text)
		return "[" + fmt.Sprintf(call, quoted, tool, summary) + "," + fmt.Sprintf(result, before, after) + "]"
	}
	for name, c := range map[string]struct{ item, want string }{
		"command": {
			`{"type":"CommandExecution","id":"x","command":["/bin/zsh","-lc","ls a && ls b"],"cwd":"file:///w","status":"completed","aggregated_output":"a\nb\n","exit_code":0}`,
			pair(`{"command":"ls a && ls b"}`, "shell", "ls a && ls b", `"text":"a\nb\n",`, "")},
		"failed command": {
			`{"type":"CommandExecution","id":"x","command":["ls","gone"],"status":"failed","aggregated_output":"No such file\n","exit_code":1}`,
			pair(`{"command":"ls gone"}`, "shell", "ls gone", `"text":"No such file\n",`, `,"error":true`)},
		"files": {
			`{"type":"FileChange","id":"x","status":"completed","stdout":"Success","stderr":"","changes":{` +
				`"/w/c.txt":{"type":"delete","content":"gone\n"},` +
				`"/w/a.txt":{"type":"add","content":"one\ntwo"},` +
				`"/w/b.txt":{"type":"update","unified_diff":"@@ -1,2 +1,2 @@\n one\n-two\n+2\n@@ -9 +9 @@\n--- x\n+++ y\n\\ No newline at end of file\n","move_path":"/w/moved.txt"}}}`,
			pair(`{"files":["/w/a.txt","/w/b.txt","/w/c.txt"]}`, "apply_patch", "/w/a.txt and 2 more", "",
				`,"patch":[{"file":"/w/a.txt","hunks":[{"old_start":0,"new_start":1,"lines":["+one","+two"]}]},`+
					`{"file":"/w/moved.txt","hunks":[{"old_start":1,"new_start":1,"lines":[" one","-two","+2"]},{"old_start":9,"new_start":9,"lines":["--- x","+++ y"]}]},`+
					`{"file":"/w/c.txt","hunks":[{"old_start":1,"new_start":0,"lines":["-gone"]}]}]`)},
		"failed patch": {
			`{"type":"FileChange","id":"x","status":"failed","stderr":"no match","changes":{"/w/a.txt":{"type":"add","content":"one"}}}`,
			pair(`{"files":["/w/a.txt"]}`, "apply_patch", "/w/a.txt", `"text":"no match",`, `,"error":true`)},
		"mcp": {
			`{"type":"McpToolCall","id":"x","server":"docs","tool":"find","arguments":{"query":"tea"},"status":"completed","result":{"content":[{"type":"text","text":"found"},{"type":"image"}]}}`,
			pair(`{"query":"tea"}`, "mcp__docs__find", "tea", `"text":"found",`, `,"images":1`)},
		"search": {`{"type":"Extension","kind":"web.search","id":"x","query":"tea","results":[]}`, pair(`{"query":"tea"}`, "web_search", "tea", "", "")},
		"image":  {`{"type":"ImageView","id":"x","path":"/w/a.png"}`, pair(`{"path":"/w/a.png"}`, "view_image", "/w/a.png", "", "")},
		"reasoning": {`{"type":"Reasoning","id":"x","summary_text":["Look","Then act"]}`,
			`[{"id":"7:0","ts":"2025-11-01T12:26:40.120Z","role":"assistant","kind":"thinking","text":"Look\n\nThen act"}]`},
		"empty reasoning": {`{"type":"Reasoning","id":"x","summary_text":[]}`, "null"},
		"sleep":           {`{"type":"Extension","kind":"clock.sleep","id":"x"}`, "null"},
		"unknown":         {`{"type":"Future","id":"x"}`, "null"},
		"message":         {`{"type":"AgentMessage","id":"x","content":[]}`, "null"},
	} {
		got, err := json.Marshal(codexWork([]byte(done(c.item)), workThread, 7))
		if err != nil {
			t.Fatal(err)
		}
		// Marshal escapes & as \u0026; compare decoded.
		if canonical(t, string(got)) != canonical(t, c.want) {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
	}
	line := done(`{"type":"CommandExecution","id":"x","command":["ls"],"status":"completed"}`)
	for why, l := range map[string]string{
		"another thread": strings.Replace(line, workThread, "other", 1),
		"no thread":      strings.Replace(line, `"thread_id":"`+workThread+`",`, "", 1),
		"half a line":    line[:len(line)-4],
	} {
		if codexWork([]byte(l), workThread, 7) != nil {
			t.Errorf("%s was accepted", why)
		}
	}
}

func canonical(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestCodexWorkIsCapped(t *testing.T) {
	big := strings.Repeat("x", maxStepText+100)
	items := codexWork([]byte(done(`{"type":"CommandExecution","id":"x","command":["`+big+`"],"status":"completed","aggregated_output":"`+big+`"}`)), workThread, 7)
	if len(items) != 2 || !items[0].Cut || !items[1].Cut || len(items[0].Text) > maxStepText || len(items[1].Text) != maxStepText {
		t.Fatalf("step not capped: %d items", len(items))
	}
	items = codexWork([]byte(done(`{"type":"FileChange","id":"x","status":"completed","changes":{"/a":{"type":"add","content":"one\n`+big+`"}}}`)), workThread, 7)
	if !items[1].Cut || len(items[1].Patch[0].Hunks[0].Lines) != 1 {
		t.Fatalf("diff not capped: %+v", items[1].Cut)
	}
	var steps []codexStep // newest first, each over a hundredth of the cap
	for i := range 200 {
		pos := int64(1000 - i)
		steps = append(steps, codexStep{pos, []Item{{ID: strconv.FormatInt(pos, 10) + ":0", Text: strings.Repeat("y", maxWork/100)}}})
	}
	got, cut := addWork([]Item{{ID: "5", Kind: "text"}, {ID: "999", Kind: "text"}}, steps)
	if !cut || len(got) > 102 || got[0].ID != "5" || got[len(got)-1].ID != "1000:0" || got[len(got)-3].ID != "999" && got[len(got)-2].ID != "999" {
		t.Fatalf("cut=%v with %d items", cut, len(got))
	}
}
