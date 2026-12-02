// Package watcher polls agent session state and emits Snapshots.
package watcher

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// State describes what a session is doing.
type State int

const (
	Unknown State = iota
	Parked
	Done
	// Background is a finished turn with a shell the agent started still
	// running — Claude Code's "shell" status. Not waiting on the user, so a
	// front end treats it like Working (no banner, no badge); ranked between
	// Done and Working because it is more than idle and less than a turn.
	Background
	Working
	// NeedsInput means the agent is waiting on the user: a permission prompt
	// or other dialog, or a finished turn that ended by asking a question.
	// Ranked above Working so a stale "busy" write from the agent's own
	// status file never hides a needs-input marker (see codexhook).
	NeedsInput
)

// MarshalJSON writes the name, not the iota.
//
// State crosses the socket on every snapshot (see internal/sessionview), and
// these values are deliberately *ranked* — see NeedsInput above — so the
// numbers exist to be reordered. As bare ints, one re-rank for a reason that
// has nothing to do with the wire would silently reassign every state a
// second front end shows, with no compile error on either side. The names
// are also what config.Themes keys its per-state colors by, so a client gets
// one vocabulary instead of two.
func (s State) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

func (s *State) UnmarshalJSON(b []byte) error {
	name := strings.Trim(string(b), `"`)
	for _, st := range []State{Unknown, Parked, Done, Background, Working, NeedsInput} {
		if st.String() == name {
			*s = st
			return nil
		}
	}
	return fmt.Errorf("unknown session state %q", name)
}

func (s State) String() string {
	switch s {
	case Parked:
		return "parked"
	case Done:
		return "done"
	case Background:
		return "background"
	case Working:
		return "working"
	case NeedsInput:
		return "needs-input"
	}
	return "unknown"
}

// Snapshot maps worktree path → state observed at PollTime.
//
// Err is set (non-nil) when this tick failed to fully determine state for
// one or more paths (e.g. a subprocess failure, unreadable directory, or an
// unparsable file). When Err is set, States may be incomplete for affected
// paths — callers should treat this as "unknown, not necessarily unchanged"
// rather than silently trusting the last-known state forever.
//
// Incomplete is the narrower claim: States is missing paths it would
// normally hold (a directory or database that could not be read), so a
// consumer should carry its previous answer forward. An unparsable file is
// not Incomplete: the scanner keeps that file's last good state itself, and
// a permanent parse error must not pin every vanished path forever.
type Snapshot struct {
	States     map[string]State
	PollTime   time.Time
	Err        error
	Incomplete bool
}

// Watcher is implemented by every agent-specific watcher.
type Watcher interface {
	Run(ctx context.Context, out chan<- Snapshot)
}

// DirWatcher watches a directory of JSON session files (used by Claude and
// Codex) for changes. Run is implemented per-platform: dirwatcher_fsevents.go
// (darwin) watches the directory for filesystem events instead of polling it
// on a timer; dirwatcher_poll.go (everywhere else) ticks Interval (default
// 2s) as before.
type DirWatcher struct {
	Dir      string
	Interval time.Duration
	// Transcripts is Claude Code's ~/.claude/projects. When set, an idle
	// session whose last message asks a question reads NeedsInput rather
	// than Done (see dirScanner.scan).
	Transcripts string

	scanner dirScanner
	// tickMu keeps scan-then-send atomic: the fsevents path ticks from timer
	// goroutines too, and an older scan could otherwise land after a newer one.
	tickMu sync.Mutex
}

func (w *DirWatcher) tick(ctx context.Context, out chan<- Snapshot) {
	w.tickMu.Lock()
	defer w.tickMu.Unlock()
	snap := Snapshot{PollTime: time.Now()}
	states, readErr, parseErr := w.scanner.scan(w.Dir, w.Transcripts)
	if os.IsNotExist(readErr) {
		// Claude Code hasn't run here yet: no sessions, not an error.
		snap.States = map[string]State{}
		send(ctx, out, snap)
		return
	}
	if readErr != nil {
		snap.States = map[string]State{}
		snap.Err = fmt.Errorf("read %s: %w", w.Dir, readErr)
		snap.Incomplete = true
		send(ctx, out, snap)
		return
	}
	snap.States = states
	snap.Err = parseErr
	send(ctx, out, snap)
}

func send(ctx context.Context, out chan<- Snapshot, snap Snapshot) {
	select {
	case out <- snap:
	case <-ctx.Done():
	}
}
