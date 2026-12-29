package claudehook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
)

// displayCommand hands Claude Code's MessageDisplay payloads (the lines of a
// reply as they complete) to every core with that conversation open in Chat.
// A spool file exists only while one does, so otherwise the hook is a glob
// and an exit. Claude Code waits for it before drawing, hence plain sh and
// tee rather than a moomux process. It must print nothing: output here would
// replace the text on screen.
const displayCommand = `set -- "$HOME/.local/share/moomux/live/$CLAUDE_CODE_SESSION_ID".*; [ -f "$1" ] && exec tee -a "$@" >/dev/null 2>&1; exit 0`

// spoolDir is where displayCommand looks. The two must agree.
func spoolDir(home string) string {
	return filepath.Join(home, ".local", "share", "moomux", "live")
}

// displaySince is the first Claude Code with the MessageDisplay event.
var displaySince = [3]int{2, 1, 152}

// SupportsDisplay reports whether a Claude Code version has MessageDisplay.
func SupportsDisplay(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	var v [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		v[i] = n
	}
	return slices.Compare(v[:], displaySince[:]) >= 0
}

// EnsureDisplayHook adds displayCommand to the Claude Code settings file at
// path, leaving every other setting's value as it was. A running Claude
// picks the change up without a restart.
func EnsureDisplayHook(path string) error {
	_, err := ensureHook(path, []string{"MessageDisplay"}, map[string]any{"type": "command", "command": displayCommand, "timeout": 5})
	return err
}

// ensureHook adds handler to each event in the settings file at path, unless
// that event already runs the same command.
func ensureHook(path string, events []string, handler map[string]any) (changed bool, err error) {
	unlock, err := atomicfile.Lock(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	settings, hooks := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if len(bytes.TrimSpace(old)) > 0 {
		if err := json.Unmarshal(old, &settings); err != nil {
			return false, fmt.Errorf("%s: %w", path, err)
		}
	}
	if raw, ok := settings["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return false, fmt.Errorf("%s hooks: %w", path, err)
		}
	}
	if settings == nil || hooks == nil {
		return false, fmt.Errorf("%s: null settings or hooks", path)
	}
	for _, event := range events {
		var groups []json.RawMessage
		if raw, ok := hooks[event]; ok {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return false, fmt.Errorf("%s %s: %w", path, event, err)
			}
		}
		if runsCommand(groups, handler["command"]) {
			continue
		}
		entry, err := encode(map[string]any{"hooks": []any{handler}})
		if err != nil {
			return false, err
		}
		if hooks[event], err = encode(append(groups, entry)); err != nil {
			return false, err
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	if settings["hooks"], err = encode(hooks); err != nil {
		return false, err
	}
	data, err := encode(settings)
	if err != nil {
		return false, err
	}
	return true, writeFileAtomic(path, data)
}

func runsCommand(groups []json.RawMessage, command any) bool {
	for _, raw := range groups {
		var g struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
		if json.Unmarshal(raw, &g) != nil {
			continue
		}
		for _, h := range g.Hooks {
			if h.Command == command {
				return true
			}
		}
	}
	return false
}

// encode is indented JSON that leaves &, < and > in commands readable.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(v)
	return b.Bytes(), err
}

const maxSpool = 4 << 20

var (
	// spoolLinger keeps a spool after its last reader leaves, so an app that
	// reconnects mid-reply gets the lines it missed. A var for tests.
	spoolLinger = time.Minute

	spoolMu sync.Mutex
	spools  = map[string]*spool{}

	bareID = regexp.MustCompile(`^[0-9A-Za-z-]+$`)
)

type spool struct {
	readers int
	remove  *time.Timer
}

// OpenSpool makes displayCommand record a conversation's replies, and
// returns the file they are appended to. All readers in this process share
// one file, named for the process so two cores never remove each other's.
// Call release once when done reading.
func OpenSpool(home, sessionID string) (path string, release func(), err error) {
	if !bareID.MatchString(sessionID) {
		return "", nil, errors.New("invalid Claude session id")
	}
	spoolMu.Lock()
	defer spoolMu.Unlock()
	dir := spoolDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	sweepSpools(dir)
	path = filepath.Join(dir, sessionID+"."+strconv.Itoa(os.Getpid()))
	// Reply text: only the user may read it.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > maxSpool {
		// Readers see the shrink and start over; tee appends either way.
		if err := f.Truncate(0); err != nil {
			return "", nil, err
		}
	}
	s := spools[path]
	if s == nil {
		s = &spool{}
		spools[path] = s
	}
	if s.remove != nil {
		s.remove.Stop()
		s.remove = nil
	}
	s.readers++
	return path, sync.OnceFunc(func() { closeSpool(path, s) }), nil
}

func closeSpool(path string, s *spool) {
	spoolMu.Lock()
	defer spoolMu.Unlock()
	if s.readers--; s.readers > 0 {
		return
	}
	var t *time.Timer
	t = time.AfterFunc(spoolLinger, func() {
		spoolMu.Lock()
		defer spoolMu.Unlock()
		if s.remove == t { // not reopened while this waited for the lock
			delete(spools, path)
			_ = os.Remove(path)
		}
	})
	s.remove = t
}

// sweepSpools removes files no reader will come back for: a core that died
// leaves its own, and Claude would go on appending to them.
func sweepSpools(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Ext(e.Name()), "."))
		if err != nil || pid <= 0 {
			continue
		}
		if pid == os.Getpid() && spools[path] == nil || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			_ = os.Remove(path)
		}
	}
}
