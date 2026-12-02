package watcher

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyBusy(t *testing.T) {
	b := true
	if classify(rawSession{Busy: &b}) != Working {
		t.Fatal("busy=true should be Working")
	}
	bf := false
	if classify(rawSession{Busy: &bf}) != Done {
		t.Fatal("busy=false should be Done")
	}
}

func TestClassifyStatusFields(t *testing.T) {
	if classify(rawSession{Status: "idle"}) != Done {
		t.Fatal("status idle")
	}
	if classify(rawSession{Status: "busy"}) != Working {
		t.Fatal("status busy")
	}
	if classify(rawSession{State: "busy"}) != Working {
		t.Fatal("state busy")
	}
	// Claude Code's own "blocked on a dialog" status (permission prompt,
	// AskUserQuestion, …) — not an idle synonym.
	if got := classify(rawSession{Status: "waiting"}); got != NeedsInput {
		t.Fatalf("status waiting: got %v, want NeedsInput", got)
	}
}

func TestWatcherTickEmitsSnapshot(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, "1.json"), map[string]any{
		"cwd":    "/tmp/wt-a",
		"status": "busy",
	})
	writeJSON(t, filepath.Join(dir, "2.json"), map[string]any{
		"cwd":    "/tmp/wt-b",
		"status": "idle",
	})

	w := &DirWatcher{Dir: dir, Interval: 10 * time.Millisecond}
	ch := make(chan Snapshot, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	go w.Run(ctx, ch)

	select {
	case snap := <-ch:
		if snap.States["/tmp/wt-a"] != Working {
			t.Fatalf("wt-a = %v", snap.States["/tmp/wt-a"])
		}
		if snap.States["/tmp/wt-b"] != Done {
			t.Fatalf("wt-b = %v", snap.States["/tmp/wt-b"])
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for snapshot")
	}
}

func TestWatcherRunDoesNotMutateReceiverInterval(t *testing.T) {
	// Run defaulted a zero Interval by writing back to w.Interval, which is
	// racy if the same *DirWatcher were ever shared across goroutines (and
	// is inconsistent with SQLiteWatcher.Run, which already uses a local).
	w := &DirWatcher{Dir: t.TempDir()}
	ch := make(chan Snapshot, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go w.Run(ctx, ch)

	// Waiting for the first snapshot guarantees Run has already run past
	// its interval-defaulting step (any receiver write already happened
	// before this channel send) without racing the check against it.
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("timed out waiting for snapshot")
	}
	if w.Interval != 0 {
		t.Fatalf("Interval = %v, want unchanged zero value", w.Interval)
	}
}

func TestWatcherMissingDir(t *testing.T) {
	w := &DirWatcher{Dir: "/nonexistent/moomux/test", Interval: 10 * time.Millisecond}
	ch := make(chan Snapshot, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	go w.Run(ctx, ch)
	select {
	case snap := <-ch:
		if len(snap.States) != 0 {
			t.Fatalf("expected empty snapshot, got %v", snap.States)
		}
		// No ~/.claude/sessions yet is a fresh install, not a failure.
		if snap.Err != nil || snap.Incomplete {
			t.Fatalf("missing dir reported as an error: err=%v incomplete=%v", snap.Err, snap.Incomplete)
		}
	case <-ctx.Done():
		t.Fatal("timed out")
	}
}

func TestStateString(t *testing.T) {
	if Working.String() != "working" {
		t.Fatal()
	}
	if Done.String() != "done" {
		t.Fatal()
	}
	if Parked.String() != "parked" {
		t.Fatal()
	}
}

func TestClassifyNeedsInput(t *testing.T) {
	if got := classify(rawSession{Status: "needs-input"}); got != NeedsInput {
		t.Fatalf("status needs-input: got %v", got)
	}
}

// Older moomux versions wrote needs-input markers into Claude's session dir
// from hooks, and nothing removed one when its session ended. A leftover
// must not pin the worktree at NeedsInput while a new session there works.
func TestWatcherIgnoresLeftoverClaudeMarkers(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, "pid.json"), map[string]any{
		"cwd":    "/tmp/wt-a",
		"status": "busy",
	})
	writeJSON(t, filepath.Join(dir, "old-sess.notify.json"), map[string]any{
		"cwd":    "/tmp/wt-a",
		"status": "needs-input",
	})

	w := &DirWatcher{Dir: dir, Interval: 10 * time.Millisecond}
	ch := make(chan Snapshot, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	go w.Run(ctx, ch)

	select {
	case snap := <-ch:
		if got := snap.States["/tmp/wt-a"]; got != Working {
			t.Fatalf("got %v, want Working", got)
		}
	case <-ctx.Done():
		t.Fatal("no snapshot received")
	}
}

// Claude Code writes "shell" while a background shell outlives the turn.
func TestClassifyShellIsBackground(t *testing.T) {
	if got := classify(rawSession{Status: "shell"}); got != Background {
		t.Fatalf("status shell: got %v", got)
	}
}

func TestClassifyUnrecognizedIsUnknown(t *testing.T) {
	// A status we don't recognize is not evidence of idleness; Unknown loses
	// the max-merge against any real signal instead of masquerading as Done.
	if got := classify(rawSession{Status: "garbled"}); got != Unknown {
		t.Fatalf("got %v", got)
	}
	if got := classify(rawSession{}); got != Unknown {
		t.Fatalf("empty session: got %v", got)
	}
}

func TestWatcherSurfacesParseErrors(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, "ok.json"), map[string]any{
		"cwd": "/tmp/wt-a", "status": "busy",
	})
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{half-writ"), 0o644); err != nil {
		t.Fatal(err)
	}

	w := &DirWatcher{Dir: dir, Interval: 10 * time.Millisecond}
	ch := make(chan Snapshot, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	go w.Run(ctx, ch)

	select {
	case snap := <-ch:
		if snap.Err == nil {
			t.Fatal("unparsable file did not surface in Snapshot.Err")
		}
		if snap.States["/tmp/wt-a"] != Working {
			t.Fatalf("valid file not classified: %v", snap.States)
		}
	case <-ctx.Done():
		t.Fatal("timed out")
	}
}

// TestStateJSONRoundTrip guards the wire contract: State is serialized by
// name, so re-ranking the iota (which the enum invites — see NeedsInput's
// comment) can't silently reassign what a second front end renders.
func TestStateJSONRoundTrip(t *testing.T) {
	for _, st := range []State{Unknown, Parked, Done, Background, Working, NeedsInput} {
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal %v: %v", st, err)
		}
		if want := `"` + st.String() + `"`; string(b) != want {
			t.Errorf("marshal %v = %s, want %s", st, b, want)
		}
		var got State
		if err := json.Unmarshal(b, &got); err != nil || got != st {
			t.Errorf("round trip %v -> %s -> %v (err %v)", st, b, got, err)
		}
	}
	var got State
	if err := json.Unmarshal([]byte(`"bogus"`), &got); err == nil {
		t.Error("unmarshaling an unknown state name succeeded; want an error")
	}
}

// Concurrent ticks (the fsevents path fires them from timer goroutines) must
// reach the channel in scan order, or an older scan lands last and wins.
func TestDirWatcherTicksAreOrdered(t *testing.T) {
	dir := t.TempDir()
	w := &DirWatcher{Dir: dir}
	out := make(chan Snapshot)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() { defer wg.Done(); w.tick(ctx, out) }()
	}
	var last time.Time
	for range 200 {
		snap := <-out
		if snap.PollTime.Before(last) {
			t.Fatalf("snapshot from %v delivered after one from %v", snap.PollTime, last)
		}
		last = snap.PollTime
	}
	wg.Wait()
}
