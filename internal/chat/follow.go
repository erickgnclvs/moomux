package chat

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"time"
)

// Vars, not consts, so tests can shorten them.
var (
	// pollEvery is how often the transcript is checked for new lines.
	pollEvery = 500 * time.Millisecond
	// resolveEvery is how often the transcript's path is asked for again:
	// /clear starts a new conversation file.
	resolveEvery = 2 * time.Second
)

// ErrNotClaude, wrapped, is resolve's answer when another agent runs in the
// session now. Other resolve errors keep the current transcript; this one
// ends Follow, so the Claude conversation that agent replaced is not left
// on screen.
var ErrNotClaude = errors.New("chat works with claude sessions only, for now")

// Frame is one line of the Conversation stream. Frames are appends, not
// absolute state: a transcript reaches 24 MB, too much to resend on every
// change. Reset says Items replaces what the client holds rather than
// extending it; More says older items exist that were not sent.
type Frame struct {
	Reset bool   `json:"reset"`
	More  bool   `json:"more"`
	Items []Item `json:"items"`
}

// Follow streams the transcript resolve names to emit: first a reset with
// the newest backlog items, then each batch of complete lines Claude
// appends. A half-written line is left until its newline arrives. A file
// that shrank, or a new path from resolve, is sent again as a reset; a
// resolve error keeps the current path, except ErrNotClaude, which clears
// the client's list with an empty reset and ends the stream. A path that
// does not exist yet is an empty transcript until it does: a fresh Claude
// writes its file only with the first prompt. Follow returns resolve's
// first error before any emit, a later ErrNotClaude, a read error, emit's
// error, or ctx.Err().
func Follow(ctx context.Context, resolve func() (string, error), emit func(Frame) error) error {
	path, err := resolve()
	if err != nil {
		return err
	}
	var off int64
	open := func(p string) error {
		items, more, end, err := read(p, 0, backlog)
		if err != nil {
			return err
		}
		path, off = p, end
		return emit(Frame{Reset: true, More: more, Items: items})
	}
	if err := open(path); err != nil {
		return err
	}
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	again := time.NewTicker(resolveEvery)
	defer again.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-again.C:
			p, err := resolve()
			if errors.Is(err, ErrNotClaude) {
				if err := emit(Frame{Reset: true, Items: []Item{}}); err != nil {
					return err
				}
				return err
			}
			if err == nil && p != path {
				if err := open(p); err != nil {
					return err
				}
			}
		case <-poll.C:
			fi, err := os.Stat(path)
			if err != nil {
				continue // gone for now; resolve may name another
			}
			if fi.Size() < off {
				if err := open(path); err != nil {
					return err
				}
				continue
			}
			if fi.Size() == off {
				continue
			}
			items, _, end, err := read(path, off, 0)
			if err != nil {
				return err
			}
			off = end
			if len(items) > 0 {
				if err := emit(Frame{Items: items}); err != nil {
					return err
				}
			}
		}
	}
}

// read parses the complete lines of path from off on and returns their
// items, never nil, and the offset just past the last complete line. With
// keep > 0 only the newest keep items are kept, and more says some were
// dropped.
//
// A bufio.Reader and not a Scanner: one line has reached 1.3 MB, past
// Scanner's default cap, and a line has no upper bound to raise it to.
func read(path string, off int64, keep int) (items []Item, more bool, end int64, err error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return []Item{}, false, off, nil
	}
	if err != nil {
		return nil, false, off, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, false, off, err
	}
	r := bufio.NewReader(f)
	items, end = []Item{}, off
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			// What is left without a newline is Claude mid-write: the
			// next read starts at end and gets it whole.
			if keep > 0 && len(items) > keep {
				items, more = items[len(items)-keep:], true
			}
			return items, more, end, nil
		}
		if err != nil {
			return nil, false, off, err
		}
		end += int64(len(line))
		items = append(items, Parse(line)...)
		// Bounded while reading, so a 24 MB transcript never holds more
		// than 2*keep items.
		if keep > 0 && len(items) > 2*keep {
			items, more = slices.Clone(items[len(items)-keep:]), true
		}
	}
}
