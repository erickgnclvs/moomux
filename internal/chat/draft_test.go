package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// flush is one MessageDisplay payload as Claude Code 2.1.358 sends it.
func flush(id string, index int, final bool, delta string) string {
	d, _ := json.Marshal(delta)
	return fmt.Sprintf(`{"session_id":"c","hook_event_name":"MessageDisplay","turn_id":"t","message_id":%q,"index":%d,"final":%t,"delta":%s}`+"\n", id, index, final, d)
}

// userLine is a prompt, or Claude Code's interrupt marker, written now.
func userLine(t *testing.T, id, text string) string {
	t.Helper()
	return string(tline(t, "user", blocks(map[string]any{"type": "text", "text": text}),
		map[string]any{"uuid": id, "timestamp": time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)})) + "\n"
}

type liveChat struct {
	path, spool string
	stopped     atomic.Bool // Claude is no longer writing
	closed      atomic.Int32
}

func newLiveChat(t *testing.T) *liveChat {
	t.Helper()
	fastPolls(t)
	d, w := draftEvery, writingEvery
	draftEvery, writingEvery = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { draftEvery, writingEvery = d, w })
	dir := t.TempDir()
	c := &liveChat{path: filepath.Join(dir, "c.jsonl"), spool: filepath.Join(dir, "spool")}
	appendFile(t, c.path, say(t, "a", "Earlier reply."))
	appendFile(t, c.spool, "")
	return c
}

// watch opens one app's stream and returns its frames after the reset.
func (c *liveChat) watch(t *testing.T) (first Frame, frames chan Frame, hangUp func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	frames = make(chan Frame, 32)
	done := make(chan struct{})
	live := func(string) *Live {
		return &Live{Spool: c.spool, Writing: func() bool { return !c.stopped.Load() }, Close: func() { c.closed.Add(1) }}
	}
	go func() {
		defer close(done)
		_ = Follow(ctx, fixed(c.path), live, func(f Frame) error { frames <- f; return nil })
	}()
	hangUp = func() { cancel(); <-done }
	t.Cleanup(hangUp)
	return next(t, frames), frames, hangUp
}

// draftOf is a frame's draft as a client sees it: "absent", "null" or text.
func draftOf(t *testing.T, f Frame) string {
	t.Helper()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["items"]) == "null" {
		t.Fatalf("items must be a list: %s", raw)
	}
	d, ok := wire["draft"]
	if !ok {
		return "absent"
	}
	if string(d) == "null" {
		return "null"
	}
	var draft struct{ ID, Text string }
	if err := json.Unmarshal(d, &draft); err != nil || draft.ID == "" {
		t.Fatalf("draft %s: %v", d, err)
	}
	return draft.Text
}

func want(t *testing.T, f Frame, items, draft string) {
	t.Helper()
	if got := draftOf(t, f); ids(f) != items || got != draft {
		t.Fatalf("frame has items %q and draft %q, want %q and %q", ids(f), got, items, draft)
	}
}

func TestDraftGrowsThenItsBlockReplacesIt(t *testing.T) {
	c := newLiveChat(t)
	first, frames, _ := c.watch(t)
	want(t, first, "a:0", "absent")
	appendFile(t, c.spool, flush("m1", 0, false, "## Tea\n\n"))
	want(t, next(t, frames), "", "## Tea\n\n")
	appendFile(t, c.spool, flush("m1", 1, false, "It is old.\n"))
	want(t, next(t, frames), "", "## Tea\n\nIt is old.\n")
	// The block can land before the hook's last payload.
	appendFile(t, c.path, say(t, "b", "## Tea\n\nIt is old.\nVery."))
	want(t, next(t, frames), "b:0", "null")
	appendFile(t, c.spool, flush("m1", 2, true, "Very."))
	quiet(t, frames)
	// A whole short message can arrive after its block, too.
	appendFile(t, c.path, say(t, "c", "Done."))
	want(t, next(t, frames), "c:0", "absent")
	appendFile(t, c.spool, flush("m2", 0, true, "Done."))
	quiet(t, frames)
	// The next message starts like the last one: shown once it differs.
	appendFile(t, c.spool, flush("m3", 0, false, "## Tea\n\n"))
	quiet(t, frames)
	appendFile(t, c.spool, flush("m3", 1, false, "More.\n"))
	want(t, next(t, frames), "", "## Tea\n\nMore.\n")
}

func TestDraftNextMessageSharesTheFrame(t *testing.T) {
	c := newLiveChat(t)
	d := &drafter{live: Live{Spool: c.spool}}
	appendFile(t, c.spool, flush("m1", 0, false, "One.\n"))
	d.poll()
	d.update()
	appendFile(t, c.spool, flush("m1", 1, true, "")+flush("m2", 0, false, "Two.\n"))
	d.poll()
	d.observe([]Item{{ID: "b:0", Role: "assistant", Kind: "text", Text: "One.\n"}})
	if u := d.update(); u == nil || *u == nil || (*u).ID != "m2" || (*u).Text != "Two.\n" {
		t.Fatalf("update = %v, want the second message's draft", u)
	}
}

func TestDraftInterrupted(t *testing.T) {
	c := newLiveChat(t)
	_, frames, _ := c.watch(t)
	appendFile(t, c.spool, flush("m1", 0, false, "Paper is\n"))
	want(t, next(t, frames), "", "Paper is\n")
	// Claude files what it had, then the marker.
	appendFile(t, c.path, say(t, "b", "Paper is\nold and")+userLine(t, "i", "[Request interrupted by user]"))
	want(t, next(t, frames), "b:0,i:0", "null")
	// Or only the marker, when it had filed nothing.
	appendFile(t, c.spool, flush("m2", 0, false, "Glass is\n"))
	want(t, next(t, frames), "", "Glass is\n")
	appendFile(t, c.path, userLine(t, "j", "[Request interrupted by user]"))
	want(t, next(t, frames), "j:0", "null")
	// An app that opens now must not be shown the dead draft either.
	first, _, _ := c.watch(t)
	want(t, first, "a:0,b:0,i:0,j:0", "absent")
}

func TestDraftEndsWithItsClaude(t *testing.T) {
	c := newLiveChat(t)
	_, frames, _ := c.watch(t)
	appendFile(t, c.spool, flush("m1", 0, false, "Half a\n"))
	want(t, next(t, frames), "", "Half a\n")
	quiet(t, frames)
	c.stopped.Store(true)
	want(t, next(t, frames), "", "null")
	quiet(t, frames)
}

func TestDraftReconnectAndTwoApps(t *testing.T) {
	c := newLiveChat(t)
	_, one, hangUp := c.watch(t)
	appendFile(t, c.spool, flush("m1", 0, false, "First.\n"))
	want(t, next(t, one), "", "First.\n")
	hangUp()
	if c.closed.Load() != 1 {
		t.Fatal("a hang-up must release the spool")
	}
	appendFile(t, c.spool, flush("m1", 1, false, "Second.\n"))
	first, one, _ := c.watch(t)
	want(t, first, "a:0", "First.\nSecond.\n")
	first, two, _ := c.watch(t)
	want(t, first, "a:0", "First.\nSecond.\n")
	appendFile(t, c.path, say(t, "b", "First.\nSecond.\n"))
	for _, frames := range []chan Frame{one, two} {
		want(t, next(t, frames), "b:0", "null")
		quiet(t, frames)
	}
	first, _, _ = c.watch(t)
	want(t, first, "a:0,b:0", "absent")
}

func TestDraftIncompletePayloads(t *testing.T) {
	c := newLiveChat(t)
	// Joined mid-message: the start is unknown, so there is no draft.
	appendFile(t, c.spool, flush("m0", 3, false, "tail\n"))
	first, frames, _ := c.watch(t)
	want(t, first, "a:0", "absent")
	appendFile(t, c.spool, "not json\n")
	line := flush("m1", 0, false, "Whole.\n")
	appendFile(t, c.spool, line[:20])
	quiet(t, frames)
	appendFile(t, c.spool, line[20:])
	want(t, next(t, frames), "", "Whole.\n")
	appendFile(t, c.spool, flush("m1", 2, false, "Three.\n"))
	quiet(t, frames)
	appendFile(t, c.spool, flush("m1", 1, false, "Two.\n"))
	want(t, next(t, frames), "", "Whole.\nTwo.\nThree.\n")
	// Emptied by the core because it grew too big: reading starts over.
	if err := os.Truncate(c.spool, 0); err != nil {
		t.Fatal(err)
	}
	quiet(t, frames)
	appendFile(t, c.spool, flush("m2", 0, false, "New.\n"))
	want(t, next(t, frames), "", "New.\n")
}

func TestDraftKeepsItsStartWhenCut(t *testing.T) {
	c := newLiveChat(t)
	long := strings.Repeat("x", maxText+10) + "\n"
	appendFile(t, c.spool, flush("m1", 0, false, long))
	first, frames, _ := c.watch(t)
	if d := *first.Draft; !d.Cut || d.Text != long[:maxText] {
		t.Fatalf("draft cut=%v with %d bytes, want the first %d", d.Cut, len(d.Text), maxText)
	}
	appendFile(t, c.path, say(t, "b", long+"end"))
	want(t, next(t, frames), "b:0", "null")
}

func TestNoDraftsUnlessAsked(t *testing.T) {
	fastPolls(t)
	c := newLiveChat(t)
	appendFile(t, c.spool, flush("m1", 0, false, "Secret.\n"))
	frames := follow(t, fixed(c.path))
	want(t, next(t, frames), "a:0", "absent")
	appendFile(t, c.spool, flush("m1", 1, false, "More.\n"))
	quiet(t, frames)
}
