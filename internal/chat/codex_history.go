package chat

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	codexRecentBytes  = 4 << 20
	codexHistoryBytes = 16 << 20
	codexPageSize     = 100
	codexCursorPrefix = "codex-v1."
)

// CodexRead carries the Moomux session for a verified transcript read.
// Internal reads that verify an action leave SessionID empty.
type CodexRead struct {
	SessionID string
	// Work also collects tool calls, results and reasoning summaries. They
	// stay apart from the messages until CodexPage.AddWork.
	Work   bool
	cursor *codexCursor
}

func (read CodexRead) Choice() string {
	if read.cursor == nil {
		return ""
	}
	return read.cursor.Choice
}

type codexCursor struct {
	Start    int64  `json:"start"`
	Size     int64  `json:"size"`
	Boundary string `json:"boundary"`
	Choice   string `json:"choice,omitempty"`
}

var codexCursorKey = []byte(rand.Text())
var errInvalidCodexCursor = errors.New("invalid conversation cursor")

// ParseCodexHistory recognizes and authenticates a Codex cursor before its
// optional choice can affect discovery. Claude cursors have a different format.
func ParseCodexHistory(session, before string) (CodexRead, bool, error) {
	if !strings.HasPrefix(before, "codex-") {
		return CodexRead{}, false, nil
	}
	body, ok := strings.CutPrefix(before, codexCursorPrefix)
	if !ok || len(body) > 1024 {
		return CodexRead{}, true, errInvalidCodexCursor
	}
	encoded, tag, ok := strings.Cut(body, ".")
	data, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if !ok || err != nil || base64.RawURLEncoding.EncodeToString(data) != encoded || !hmac.Equal([]byte(tag), []byte(codexHistoryDigest("cursor:"+session, data))) {
		return CodexRead{}, true, errInvalidCodexCursor
	}
	var cursor codexCursor
	if json.Unmarshal(data, &cursor) != nil || cursor.Start <= 0 || cursor.Size <= 0 || cursor.Size > codexHistoryBytes {
		return CodexRead{}, true, errInvalidCodexCursor
	}
	return CodexRead{SessionID: session, cursor: &cursor}, true, nil
}

func codexHistoryDigest(label string, parts ...[]byte) string {
	hash := hmac.New(sha256.New, codexCursorKey)
	hash.Write([]byte(label))
	hash.Write([]byte{0})
	for _, part := range parts {
		hash.Write(part)
	}
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}

func (read CodexRead) page(file *os.File, info os.FileInfo, thread, source, choice string, window codexWindow) (CodexPage, error) {
	if read.SessionID == "" {
		return CodexPage{Thread: thread, More: window.more, Items: window.items}, nil
	}
	// The identity stays fixed even as the writer appends. The cursor carries
	// only its digest, so it cannot name a path or disclose filesystem data.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return CodexPage{}, errUnverified
	}
	key, _ := json.Marshal([]any{file.Name(), stat.Dev, stat.Ino, thread, source})
	if cursor := read.cursor; cursor != nil {
		if cursor.Choice != choice || !cursor.matches(file, key) {
			return CodexPage{}, errHistoryChanged
		}
		var err error
		window, err = earlierCodex(file, thread, cursor.Start, read.Work)
		if err != nil {
			return CodexPage{}, err
		}
		if len(window.items) == 0 {
			return CodexPage{}, errHistoryChanged
		}
	}
	page := CodexPage{Thread: thread, More: window.more, Items: window.items}
	// Steps before the oldest message belong to the page that ends there.
	for _, s := range window.steps {
		if len(window.items) > 0 && s.position > window.first {
			page.steps = append(page.steps, s)
		}
	}
	if read.cursor == nil {
		// A rolling snapshot can overlap the previous one even after the
		// file or core changed and its earlier cursors no longer apply.
		page.Transcript = codexHistoryDigest("transcript:"+read.SessionID, key)
	}
	hasEarlier, err := window.hasEarlier(file, thread)
	if err != nil {
		return CodexPage{}, err
	}
	if hasEarlier {
		cursor := codexCursor{
			Start: window.first, Size: int64(len(window.boundary)),
			Boundary: codexHistoryDigest("boundary", key, window.boundary), Choice: choice,
		}
		data, _ := json.Marshal(cursor)
		page.Before = codexCursorPrefix + base64.RawURLEncoding.EncodeToString(data) + "." + codexHistoryDigest("cursor:"+read.SessionID, data)
	}
	return page, nil
}

func (cursor codexCursor) matches(file *os.File, key []byte) bool {
	data := make([]byte, cursor.Size+1)
	_, err := file.ReadAt(data, cursor.Start-1)
	return err == nil && data[0] == '\n' && codexHistoryDigest("boundary", key, data[1:]) == cursor.Boundary
}

type codexWindow struct {
	items     []Item
	boundary  []byte
	first     int64
	unreadEnd int64
	extra     bool
	more      bool
	haveUser  bool
	work      bool
	steps     []codexStep // newest first
	workSize  int
}

// Recent reads extend their window once if tool output buried the current
// question. History uses the same byte cap until it has a full page.
func recentCodex(file *os.File, thread string, end int64, work bool) (codexWindow, error) {
	return readCodexWindow(file, thread, end, true, work)
}

func earlierCodex(file *os.File, thread string, end int64, work bool) (codexWindow, error) {
	return readCodexWindow(file, thread, end, false, work)
}

func readCodexWindow(file *os.File, thread string, end int64, recent, work bool) (codexWindow, error) {
	window := codexWindow{items: []Item{}, unreadEnd: end, work: work}
	for _, size := range []int64{codexRecentBytes, codexHistoryBytes} {
		start := max(0, end-size)
		if err := window.scan(file, thread, start, codexPageSize); err != nil {
			return codexWindow{}, err
		}
		if window.extra || start == 0 || (recent && window.haveUser) {
			break
		}
	}
	slices.Reverse(window.items)
	return window, nil
}

// Walk complete records backward. The first record may be the header or a
// fragment. Leave it for an extended read, and ignore an unfinished tail.
func (window *codexWindow) scan(file *os.File, thread string, start int64, keep int) error {
	data := make([]byte, window.unreadEnd-start)
	if _, err := file.ReadAt(data, start); err != nil {
		return errUnverified
	}
	window.unreadEnd = start
	window.more = start > 0
	for i := bytes.LastIndexByte(data, '\n'); i >= 0; {
		j := bytes.LastIndexByte(data[:i], '\n')
		if j < 0 {
			window.unreadEnd = start + int64(i) + 1
			break
		}
		line := data[j+1 : i+1]
		i = j
		position := start + int64(j) + 1
		role, message, ts := codexMessage(line, thread)
		if message == "" {
			// One step past the cap is enough for addWork to report the cut.
			if window.work && window.workSize <= maxWork {
				if items := codexWork(line, thread, position); items != nil {
					step := codexStep{position, items}
					window.workSize += step.size()
					window.steps = append(window.steps, step)
				}
			}
			continue
		}
		if len(window.items) == keep {
			window.extra, window.more = true, true
			break
		}
		window.first, window.boundary = position, line
		window.haveUser = window.haveUser || role == "user"
		text, cut := capText(message)
		window.items = append(window.items, Item{ID: strconv.FormatInt(position, 10), TS: ts, Kind: "text", Role: role, Text: text, Cut: cut})
	}
	return nil
}

// Reuse the extra row when one surfaced during the page read. Otherwise
// scan only the part of the next page's window we have not seen. A cursor
// always promises at least one complete text message.
func (window codexWindow) hasEarlier(file *os.File, thread string) (bool, error) {
	if window.extra || !window.more || len(window.items) == 0 {
		return window.extra, nil
	}
	floor := max(0, window.first-codexHistoryBytes)
	probe := codexWindow{unreadEnd: window.unreadEnd}
	if probe.unreadEnd <= floor {
		return false, nil
	}
	start := max(floor, probe.unreadEnd-codexRecentBytes)
	if err := probe.scan(file, thread, start, 0); err != nil {
		return false, err
	}
	if !probe.extra && start > floor {
		if err := probe.scan(file, thread, floor, 0); err != nil {
			return false, err
		}
	}
	return probe.extra, nil
}
