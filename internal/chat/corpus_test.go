package chat

import (
	"bufio"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestCorpus parses every real transcript changed in the last 7 days and
// fails on an item a chat view would have to draw blank. Opt-in, read-only:
//
//	MOOMUX_CHAT_CORPUS=$HOME/.claude/projects go test ./internal/chat -run TestCorpus -v
func TestCorpus(t *testing.T) {
	root := os.Getenv("MOOMUX_CHAT_CORPUS")
	if root == "" {
		t.Skip("set MOOMUX_CHAT_CORPUS to a Claude projects dir to run")
	}
	since := time.Now().Add(-7 * 24 * time.Hour)
	kinds := map[string]int{}
	unknown := map[string]int{} // "version type" -> count
	var files, lines, cut, longest, blanks, patched, more int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return err
		}
		if info, err := d.Info(); err != nil || info.ModTime().Before(since) {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		files++
		r := bufio.NewReader(f)
		for n := 1; ; n++ {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				lines++
				longest = max(longest, len(line))
				for _, it := range Parse(line) {
					kinds[it.Kind]++
					if it.Cut {
						cut++
					}
					if len(it.Patch) > 0 {
						patched++
					}
					if it.MoreFiles > 0 {
						more++
					}
					if it.Kind == "unknown" {
						var v struct{ Version string }
						_ = json.Unmarshal(line, &v)
						unknown[v.Version+" "+it.Summary]++
					}
					if why := blank(it); why != "" {
						if blanks++; blanks <= 20 {
							t.Errorf("%s:%d: %s: %+v", path, n, why, it)
						}
					}
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("files=%d lines=%d longest_line=%d bytes items cut=%d blank=%d patch=%d more_files=%d", files, lines, longest, cut, blanks, patched, more)
	for _, k := range slices.Sorted(maps.Keys(kinds)) {
		t.Logf("kind %-12s %d", k, kinds[k])
	}
	for _, k := range slices.Sorted(maps.Keys(unknown)) {
		t.Logf("unknown (claude version, type) %s: %d", k, unknown[k])
	}
}

// blank says why a chat view would have nothing to draw for it, or "".
func blank(it Item) string {
	switch it.Kind {
	case "text", "thinking":
		if strings.TrimSpace(it.Text) == "" {
			return it.Kind + " without text"
		}
	case "tool_call":
		if it.Tool == "" {
			return "tool_call without tool"
		}
	case "tool_result":
		if it.ToolID == "" {
			return "tool_result without tool_id"
		}
	case "note", "unknown":
		if it.Summary == "" {
			return it.Kind + " without summary"
		}
	default:
		return "kind " + it.Kind
	}
	return ""
}
