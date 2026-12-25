package chat

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// Draft is the reply Claude is writing now: all its complete lines so far,
// as Markdown. It is never an Item, so nothing can file it as a message.
type Draft struct {
	// ID is stable while one message grows. It is not the ID of the Item
	// that replaces the draft: Claude gives the two unrelated ids.
	ID   string `json:"id"`
	Text string `json:"text"`
	Cut  bool   `json:"cut,omitempty"`
}

// Live is where a transcript's replies appear while Claude writes them.
type Live struct {
	// Spool collects Claude Code's MessageDisplay hook payloads.
	Spool string
	// Writing reports whether Claude is still in a turn. It is what ends a
	// draft whose block never reaches the transcript: a killed Claude.
	Writing func() bool
	Close   func()
}

// drafter turns a spool into the draft to show beside the transcript.
type drafter struct {
	live   Live
	off    int64
	id     string
	parts  map[int]string
	text   string    // parts joined from 0 up to the first one missing
	at     time.Time // when the spool last grew
	hidden bool      // ended without a block; new lines show it again
	idle   int       // Writing checks in a row that said no
	// finished holds the newest assistant texts in the transcript. A draft
	// one of them starts with is that message, whichever arrived first.
	finished []string
	sent     *Draft
}

const keepFinished = 8

// poll reads what the hook appended. It is best effort: a payload it can't
// read costs a draft, never the transcript.
func (d *drafter) poll() {
	fi, err := os.Stat(d.live.Spool)
	if err != nil || fi.Size() == d.off {
		return
	}
	if fi.Size() < d.off {
		d.off = 0
	}
	f, err := os.Open(d.live.Spool)
	if err != nil {
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.NewSectionReader(f, d.off, fi.Size()-d.off))
	if err != nil {
		return
	}
	for {
		line, rest, ok := bytes.Cut(data, []byte("\n"))
		if !ok {
			return // half-written: the next poll gets it whole
		}
		d.off += int64(len(line)) + 1
		data = rest
		var p struct {
			MessageID string `json:"message_id"`
			Index     int    `json:"index"`
			Delta     string `json:"delta"`
		}
		if json.Unmarshal(line, &p) != nil || p.MessageID == "" {
			continue
		}
		if p.MessageID != d.id {
			d.id, d.parts, d.text = p.MessageID, map[int]string{}, ""
		}
		d.parts[p.Index] = p.Delta
		var b strings.Builder
		for i := 0; ; i++ {
			s, ok := d.parts[i]
			if !ok {
				break
			}
			b.WriteString(s)
		}
		d.text, d.at, d.hidden, d.idle = b.String(), fi.ModTime(), false, 0
	}
}

// observe notes what the transcript now holds.
func (d *drafter) observe(items []Item) {
	for _, it := range items {
		switch {
		case it.Role == "assistant" && it.Kind == "text":
			d.finished = append(d.finished, it.Text)
		case it.Role == "user" && it.Kind != "tool_result":
			// An interrupt or a new prompt: whatever was being written
			// before it is over.
			if ts, err := time.Parse(time.RFC3339, it.TS); err == nil && ts.After(d.at) {
				d.hidden = true
			}
		}
	}
	d.finished = slices.Clone(d.finished[max(len(d.finished)-keepFinished, 0):])
}

// check hides a draft Claude has stopped writing. It asks twice, because
// Claude can go idle a moment before the finished block is on disk.
func (d *drafter) check() {
	if d.current() == nil || d.live.Writing() {
		d.idle = 0
		return
	}
	if d.idle++; d.idle >= 2 {
		d.hidden = true
	}
}

func (d *drafter) current() *Draft {
	text, cut := capText(d.text)
	if d.hidden || strings.TrimSpace(text) == "" {
		return nil
	}
	for _, f := range d.finished {
		if strings.HasPrefix(strings.TrimSpace(f), strings.TrimSpace(text)) {
			return nil
		}
	}
	return &Draft{ID: d.id, Text: text, Cut: cut}
}

// update is a frame's draft field: nil when nothing changed, a pointer to
// nil to clear the draft, else the draft.
func (d *drafter) update() **Draft {
	now := d.current()
	if now == d.sent || now != nil && d.sent != nil && *now == *d.sent {
		return nil
	}
	d.sent = now
	return &now
}
