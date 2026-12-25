package chat

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"time"
)

// Vars, not consts, so tests can shorten them.
var (
	// pollEvery is how often the transcript is checked for new lines.
	pollEvery = 500 * time.Millisecond
	// draftEvery replaces pollEvery on a stream with drafts, and so caps
	// draft frames at ten a second. The transcript is read on the same tick:
	// the finished block and the end of its draft share a frame.
	draftEvery = 100 * time.Millisecond
	// writingEvery is how often a shown draft's Claude is checked on.
	writingEvery = time.Second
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
	Transcript string `json:"transcript,omitempty"`
	Reset      bool   `json:"reset"`
	More       bool   `json:"more"`
	Items      []Item `json:"items"`
	Before     string `json:"before,omitempty"`
	Recap      *Recap `json:"recap,omitempty"`
	// Draft is absent when unchanged, null when there is none now, else the
	// whole text so far. Only a stream that asked for drafts has it.
	Draft **Draft `json:"draft,omitempty"`
	// WorkCut is CodexPage's, on an earlier Codex page.
	WorkCut bool `json:"work_cut,omitempty"`
}

// TranscriptID is the opaque identity of one Conversation stream. A fork can
// share every item ID with its parent. Do not expose the file path to clients.
func TranscriptID(path string) string {
	digest := sha256.Sum256([]byte(path))
	return hex.EncodeToString(digest[:])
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
//
// live, if not nil, adds drafts: it names where the replies of a transcript
// appear as Claude writes them, or nil when that Claude offers none.
func Follow(ctx context.Context, resolve func() (string, error), live func(path string) *Live, emit func(Frame) error) error {
	path, err := resolve()
	if err != nil {
		return err
	}
	var off int64
	var recap Recap
	var showRecap bool
	var draft *drafter
	closeDraft := func() {
		if draft != nil {
			draft.live.Close()
			draft = nil
		}
	}
	defer func() { closeDraft() }()
	attach := func() {
		if live == nil || draft != nil {
			return
		}
		if l := live(path); l != nil {
			draft = &drafter{live: *l}
		}
	}
	open := func(p string) error {
		recap = Recap{}
		frame, end, err := read(p, 0, backlog, "", &recap)
		if err != nil {
			return err
		}
		if p != path {
			closeDraft()
		}
		path, off = p, end
		attach()
		if draft != nil {
			// A reset clears the client's draft, so what was sent is moot.
			draft.sent, draft.finished = nil, nil
			draft.poll()
			draft.observe(frame.Items)
			frame.Draft = draft.update()
		}
		frame.Transcript = TranscriptID(p)
		frame.Reset = true
		showRecap = frame.More
		if showRecap {
			frame.Recap = recap.snapshot()
		}
		return emit(frame)
	}
	if err := open(path); err != nil {
		return err
	}
	every := pollEvery
	if live != nil {
		every = min(every, draftEvery)
	}
	poll := time.NewTicker(every)
	defer poll.Stop()
	again := time.NewTicker(resolveEvery)
	defer again.Stop()
	writing := time.NewTicker(writingEvery)
	defer writing.Stop()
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
			// Claude may have started, or its hook been added, since.
			attach()
		case <-writing.C:
			if draft != nil {
				draft.check() // the next poll sends what this changed
			}
		case <-poll.C:
			// Before the transcript: a draft read after it could be of a
			// block this tick missed, and show the text twice.
			if draft != nil {
				draft.poll()
			}
			fi, err := os.Stat(path)
			if err != nil && !os.IsNotExist(err) {
				continue
			}
			var frame Frame
			switch {
			case err != nil:
				// Not written yet, or gone for now; resolve may name another.
			case fi.Size() < off:
				if err := open(path); err != nil {
					return err
				}
				continue
			case fi.Size() > off:
				var end int64
				frame, end, err = read(path, off, 0, "", &recap)
				if err != nil {
					return err
				}
				off = end
			}
			if draft != nil {
				draft.observe(frame.Items)
				frame.Draft = draft.update()
			}
			if len(frame.Items) == 0 && frame.Draft == nil {
				continue
			}
			if frame.Items == nil {
				frame.Items = []Item{}
			}
			if showRecap && len(frame.Items) > 0 {
				frame.Recap = recap.snapshot()
			}
			if err := emit(frame); err != nil {
				return err
			}
		}
	}
}

// The transcript path distinguishes forks with identical item IDs. The
// ordinal also distinguishes repeated IDs, including entries without UUIDs.
func cursor(path string, ordinal int, id string) string {
	sum := sha256.Sum256([]byte(path + "\x00" + strconv.Itoa(ordinal) + "\x00" + id))
	return hex.EncodeToString(sum[:])
}

// Earlier returns the page strictly before a cursor issued for this transcript.
// The server resolves path anew. A client cannot choose a file with a cursor.
func Earlier(path, before string) (Frame, error) {
	if len(before) != 2*sha256.Size {
		return Frame{}, errors.New("invalid conversation cursor")
	}
	page, _, err := read(path, 0, backlog, before, nil)
	return page, err
}

// read parses complete lines from off up to the requested block (or EOF).
// A positive keep bounds the opening frame and older pages. Appends are
// uncapped and resume at the byte just past the last complete line.
//
// A bufio.Reader and not a Scanner: one line has reached 1.3 MB, past
// Scanner's default cap, and a line has no upper bound to raise it to.
func read(path string, off int64, keep int, before string, recap *Recap) (Frame, int64, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		if before != "" {
			return Frame{}, off, errHistoryChanged
		}
		return Frame{Items: []Item{}}, off, nil
	}
	if err != nil {
		return Frame{}, off, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return Frame{}, off, err
	}
	r := bufio.NewReader(f)
	items, end, count := []Item{}, off, 0
page:
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			// What is left without a newline is Claude mid-write: the
			// next read starts at end and gets it whole.
			if before != "" {
				return Frame{}, off, errHistoryChanged
			}
			break
		}
		if err != nil {
			return Frame{}, off, err
		}
		end += int64(len(line))
		for _, item := range Parse(line) {
			if before != "" && cursor(path, count, item.ID) == before {
				break page
			}
			if recap != nil {
				recap.observe(item)
			}
			count++
			items = append(items, item)
			if keep > 0 && len(items) > 2*keep {
				items = slices.Clone(items[len(items)-keep:])
			}
		}
	}
	frame := Frame{Items: items}
	if keep > 0 && count > keep {
		frame.Items = items[len(items)-keep:]
		frame.More = true
		frame.Before = cursor(path, count-keep, frame.Items[0].ID)
	}
	return frame, end, nil
}

var errHistoryChanged = errors.New("conversation changed, reopen chat to load earlier messages")
