package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fastPolls shortens Follow's intervals for one test.
func fastPolls(t *testing.T) {
	t.Helper()
	p, r := pollEvery, resolveEvery
	pollEvery, resolveEvery = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { pollEvery, resolveEvery = p, r })
}

// say is one assistant text line with entry uuid id.
func say(t *testing.T, id, text string) string {
	t.Helper()
	return string(tline(t, "assistant", blocks(map[string]any{"type": "text", "text": text}), map[string]any{"uuid": id})) + "\n"
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

// follow runs Follow on the path resolve gives and returns its frames.
func follow(t *testing.T, resolve func() (string, error)) <-chan Frame {
	t.Helper()
	fastPolls(t)
	ctx, cancel := context.WithCancel(context.Background())
	frames := make(chan Frame, 16)
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, resolve, nil, func(f Frame) error { frames <- f; return nil })
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Follow returned %v, want context.Canceled", err)
		}
	})
	return frames
}

func fixed(path string) func() (string, error) { return func() (string, error) { return path, nil } }

func next(t *testing.T, frames <-chan Frame) Frame {
	t.Helper()
	select {
	case f := <-frames:
		return f
	// Generous: only a failure waits it out, and a 2 MiB line under -race,
	// with the rest of the suite running beside it, has taken over 2 s.
	case <-time.After(10 * time.Second):
		t.Fatal("no frame")
		return Frame{}
	}
}

func quiet(t *testing.T, frames <-chan Frame) {
	t.Helper()
	select {
	case f := <-frames:
		t.Fatalf("unexpected frame %+v", f)
	case <-time.After(50 * time.Millisecond):
	}
}

func ids(f Frame) string {
	var s []string
	for _, it := range f.Items {
		s = append(s, it.ID)
	}
	return strings.Join(s, ",")
}

func TestFollowTranscriptKey(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	line := say(t, "same", "shared message")
	appendFile(t, a, line)
	appendFile(t, b, line)
	first := func(path string) string {
		var key string
		stop := errors.New("got reset")
		err := Follow(t.Context(), fixed(path), nil, func(frame Frame) error {
			raw, err := json.Marshal(frame)
			if err != nil {
				return err
			}
			var wire struct {
				Key string `json:"transcript"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				return err
			}
			key = wire.Key
			return stop
		})
		if !errors.Is(err, stop) || key == "" || strings.Contains(key, dir) {
			t.Fatalf("expected an opaque transcript key, got %q, %v", key, err)
		}
		return key
	}
	key := first(a)
	appendFile(t, a, say(t, "later", "new message"))
	if first(a) != key || first(b) == key {
		t.Fatal("a reconnect must retain the key and a fork must change it")
	}
}

func TestFollowResetThenAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, say(t, "a", "one")+say(t, "b", "two"))
	frames := follow(t, fixed(path))
	if f := next(t, frames); !f.Reset || f.More || ids(f) != "a:0,b:0" {
		t.Fatalf("first frame = %+v, want a reset with a and b", f)
	}
	appendFile(t, path, say(t, "c", "three"))
	if f := next(t, frames); f.Reset || ids(f) != "c:0" {
		t.Fatalf("second frame = %+v, want an append of c", f)
	}
}

func TestFollowEmptyFileResetsWithNoItems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, "")
	f := next(t, follow(t, fixed(path)))
	if !f.Reset || f.Items == nil || len(f.Items) != 0 {
		t.Fatalf("frame = %+v, want a reset with an empty, non-nil list", f)
	}
}

// A fresh Claude's transcript does not exist until its first prompt: the
// chat starts empty and fills in once Claude writes it.
func TestFollowWaitsForTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	frames := follow(t, fixed(path))
	if f := next(t, frames); !f.Reset || f.Items == nil || len(f.Items) != 0 {
		t.Fatalf("first frame = %+v, want a reset with an empty, non-nil list", f)
	}
	appendFile(t, path, say(t, "a", "one"))
	if f := next(t, frames); f.Reset || ids(f) != "a:0" {
		t.Fatalf("frame = %+v, want a appended", f)
	}
}

func TestFollowPartialLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, say(t, "a", "one"))
	frames := follow(t, fixed(path))
	next(t, frames)
	line := say(t, "b", "two")
	appendFile(t, path, line[:len(line)/2])
	quiet(t, frames)
	appendFile(t, path, line[len(line)/2:])
	if f := next(t, frames); f.Reset || ids(f) != "b:0" || f.Items[0].Text != "two" {
		t.Fatalf("frame = %+v, want b once complete", f)
	}
}

func TestFollowPartialLineAtOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	line := say(t, "b", "two")
	appendFile(t, path, say(t, "a", "one")+line[:10])
	frames := follow(t, fixed(path))
	if f := next(t, frames); ids(f) != "a:0" {
		t.Fatalf("reset = %+v, want only a", f)
	}
	appendFile(t, path, line[10:])
	if f := next(t, frames); ids(f) != "b:0" {
		t.Fatalf("frame = %+v, want b", f)
	}
}

func TestFollowLongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, say(t, "a", strings.Repeat("x", 2<<20)))
	f := next(t, follow(t, fixed(path)))
	if len(f.Items) != 1 || !f.Items[0].Cut || len(f.Items[0].Text) > maxText {
		t.Fatalf("got %d items, want one cut to %d bytes", len(f.Items), maxText)
	}
}

func TestFollowBacklog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	var b strings.Builder
	for i := range backlog + 10 {
		b.WriteString(say(t, fmt.Sprint(i), "x"))
	}
	appendFile(t, path, b.String())
	f := next(t, follow(t, fixed(path)))
	if !f.Reset || !f.More || len(f.Items) != backlog || f.Items[0].ID != "10:0" || f.Items[backlog-1].ID != "309:0" {
		t.Fatalf("reset more=%v with %d items (%s..%s), want the newest %d and more", f.More, len(f.Items), f.Items[0].ID, f.Items[len(f.Items)-1].ID, backlog)
	}
}

func TestFollowSwitchesConversation(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	appendFile(t, a, say(t, "a", "old"))
	appendFile(t, b, say(t, "b", "new"))
	var cur atomic.Value
	cur.Store(a)
	frames := follow(t, func() (string, error) { return cur.Load().(string), nil })
	if f := next(t, frames); ids(f) != "a:0" {
		t.Fatalf("first = %+v", f)
	}
	cur.Store(b) // /clear: Claude starts a new conversation file
	if f := next(t, frames); !f.Reset || ids(f) != "b:0" {
		t.Fatalf("after switch = %+v, want a reset with only b", f)
	}
}

func TestEarlierRepeatedIDsAndTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	var log strings.Builder
	for i := range backlog + 4 {
		log.WriteString(say(t, "", fmt.Sprint(i)))
	}
	// A partial line must not shift the first page.
	log.WriteString(`{"type":"assistant"`)
	appendFile(t, path, log.String())
	f := next(t, follow(t, fixed(path)))
	p, err := Earlier(path, f.Before)
	if err != nil || len(p.Items) != 4 || p.Items[3].Text != "3" || p.More || f.Items[0].Text != "4" {
		t.Fatalf("page = %+v, %v", p, err)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if page, err := Earlier(path, f.Before); !errors.Is(err, errHistoryChanged) || len(page.Items) > 0 {
		t.Fatalf("truncated transcript: %+v, %v", page, err)
	}
}

func TestRecapTracksExcerptsAndRecentPatches(t *testing.T) {
	var recap Recap
	recap.observe(Item{Role: "user", Kind: "note", Text: "command"})
	recap.observe(Item{Role: "user", Kind: "text", Text: "initial question"})
	recap.observe(Item{Role: "user", Kind: "text", Text: "follow up"})
	recap.observe(Item{Role: "assistant", Kind: "text", Text: strings.Repeat("界", 300)})
	recap.observe(Item{Kind: "tool_result", Patch: []Patch{{File: "a"}, {File: "b"}, {File: "c"}}})
	first := recap.snapshot()
	recap.observe(Item{Kind: "tool_result", Patch: []Patch{{File: "d"}, {File: "b"}}})
	recap.observe(Item{Kind: "tool_result", Error: true, Patch: []Patch{{File: "failed"}}})
	recap.observe(Item{Role: "assistant", Kind: "text", Text: "next answer"})
	if first.Request != "initial question" || first.Latest != strings.Repeat("界", 280)+"…" || strings.Join(first.Files, ",") != "c,b,a" {
		t.Fatalf("opening recap = %+v", first)
	}
	if recap.Latest != "next answer" || strings.Join(recap.Files, ",") != "b,d,c" {
		t.Fatalf("live recap = %+v", recap)
	}
}

func TestFollowKeepsPathOnResolveError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, say(t, "a", "one"))
	var calls atomic.Int32
	frames := follow(t, func() (string, error) {
		if calls.Add(1) == 1 {
			return path, nil
		}
		return "", errors.New("claude quit")
	})
	next(t, frames)
	time.Sleep(3 * resolveEvery)
	appendFile(t, path, say(t, "b", "two"))
	if f := next(t, frames); f.Reset || ids(f) != "b:0" {
		t.Fatalf("frame = %+v, want b appended on the same path", f)
	}
}

func TestFollowShrinkResets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, say(t, "a", "one")+say(t, "b", "two"))
	frames := follow(t, fixed(path))
	next(t, frames)
	if err := os.WriteFile(path, []byte(say(t, "c", "3")), 0o600); err != nil {
		t.Fatal(err)
	}
	if f := next(t, frames); !f.Reset || ids(f) != "c:0" {
		t.Fatalf("frame = %+v, want a reset with c", f)
	}
}

func TestFollowResolveError(t *testing.T) {
	want := errors.New("no claude conversation found for this session")
	err := Follow(context.Background(), func() (string, error) { return "", want }, nil,
		func(Frame) error { t.Fatal("emit called"); return nil })
	if err != want {
		t.Fatalf("Follow = %v, want %v", err, want)
	}
}

func TestFollowReturnsEmitError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	appendFile(t, path, say(t, "a", "one"))
	want := errors.New("peer gone")
	if err := Follow(context.Background(), fixed(path), nil, func(Frame) error { return want }); err != want {
		t.Fatalf("Follow = %v, want %v", err, want)
	}
}

// Quit Claude and start another agent in its pane: the chat must not keep
// showing the conversation that agent replaced. Follow clears it with an
// empty reset and ends, so the client reconnects and hears why.
func TestFollowEndsWhenClaudeIsReplaced(t *testing.T) {
	fastPolls(t)
	path := filepath.Join(t.TempDir(), "c1.jsonl")
	appendFile(t, path, say(t, "u1", "hi"))
	var replaced atomic.Bool
	gone := fmt.Errorf("opencode is running in this session; %w", ErrNotClaude)
	resolve := func() (string, error) {
		if replaced.Load() {
			return "", gone
		}
		return path, nil
	}
	frames := make(chan Frame, 16)
	done := make(chan error, 1)
	go func() {
		done <- Follow(context.Background(), resolve, nil, func(f Frame) error { frames <- f; return nil })
	}()
	if f := next(t, frames); ids(f) != "u1:0" {
		t.Fatalf("first frame = %+v, want u1", f)
	}
	replaced.Store(true)
	if f := next(t, frames); !f.Reset || f.Items == nil || len(f.Items) != 0 {
		t.Fatalf("frame = %+v, want an empty reset", f)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotClaude) {
			t.Fatalf("Follow returned %v, want ErrNotClaude", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Follow kept streaming after Claude was replaced")
	}
}
