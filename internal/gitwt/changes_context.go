//lint:file-ignore ST1005 User-facing error messages must match the desktop wording and punctuation.

package gitwt

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const changesContextLimit = 1 << 20

var errChangesContextTooLarge = errors.New("File is too large to reveal context.")
var errChangesWorktreeFile = errors.New("Worktree file is unavailable.")

type changesContext struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

func validChangesContextPath(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return false
		}
	}
	return true
}

func (r changeRepo) fileContext(q ChangeRequest) (changesContext, error) {
	if !changeHash.MatchString(q.Base) ||
		(q.Revision != nil && !changeHash.MatchString(*q.Revision)) ||
		!validChangesContextPath(q.OldPath) || !validChangesContextPath(q.Path) {
		return changesContext{}, errors.New("Invalid context file or revision.")
	}
	// A validated hash starts the argument; everything after ':' is a literal
	// tree entry name, even if the path begins with '-' or ':'.
	before, err := r.contextBlob(q.Base + ":" + q.OldPath)
	if err != nil {
		return changesContext{}, err
	}
	var after []byte
	if q.Revision == nil {
		after, err = r.workingContextBlob(q.Path)
	} else {
		after, err = r.contextBlob(*q.Revision + ":" + q.Path)
	}
	if err != nil {
		return changesContext{}, err
	}
	if !utf8.Valid(before) || !utf8.Valid(after) {
		return changesContext{}, errors.New("Context is only available for UTF-8 text.")
	}
	return changesContext{Before: string(before), After: string(after)}, nil
}

func (r changeRepo) contextBlob(object string) ([]byte, error) {
	out, err := r.output("cat-file", "-s", object)
	if err != nil {
		return nil, err
	}
	size, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return nil, err
	}
	if size > changesContextLimit {
		return nil, errChangesContextTooLarge
	}
	text, over, err := r.run(nil, nil, int(size)+1, "cat-file", "blob", object)
	if over {
		return nil, errChangesContextTooLarge
	}
	return text, err
}

func (r changeRepo) workingContextBlob(path string) ([]byte, error) {
	canonical, err := filepath.EvalSymlinks(string(r))
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	raw, err := readChangesContextFile(root, path)
	if err != nil {
		return nil, err
	}
	// Let Git apply attributes for this name to the bytes already read. Passing
	// the name as a file argument would let Git reopen it outside the confined root.
	out, over, err := changeRepo(canonical).run(bytes.NewReader(raw), nil, 66,
		"hash-object", "-w", "--path="+path, "--stdin")
	if err != nil {
		return nil, err
	}
	hash := strings.TrimSpace(string(out))
	if over || !changeHash.MatchString(hash) {
		return nil, errors.New("Git returned an invalid object ID.")
	}
	return changeRepo(canonical).contextBlob(hash)
}

func readChangesContextFile(root *os.Root, path string) ([]byte, error) {
	// Reject symlinks even if they resolve inside the worktree. Root also
	// confines the open if any component changes after these checks.
	for end, c := range path {
		if c != '/' {
			continue
		}
		dir, err := root.Lstat(path[:end])
		if err != nil || !dir.IsDir() {
			return nil, errChangesWorktreeFile
		}
	}
	entry, err := root.Lstat(path)
	if err != nil || !entry.Mode().IsRegular() {
		return nil, errChangesWorktreeFile
	}
	// O_NONBLOCK prevents a FIFO substituted after Lstat from blocking open.
	file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errChangesWorktreeFile
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(entry, info) {
		return nil, errChangesWorktreeFile
	}
	if info.Size() > changesContextLimit {
		return nil, errChangesContextTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(file, changesContextLimit+1))
	if len(raw) > changesContextLimit {
		return nil, errChangesContextTooLarge
	}
	return raw, err
}
