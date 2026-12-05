//lint:file-ignore ST1005 User-facing Changes errors must match the desktop messages exactly.

package gitwt

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ChangeRequest selects one view of a session's Git worktree. The optional
// strings distinguish JSON null (use the worktree/current HEAD) from "".
type ChangeRequest struct {
	Kind         string           `json:"kind"`
	Offset       *uint64          `json:"offset"`
	Head         *string          `json:"head"`
	UnpushedBase *comparisonInput `json:"unpushed_base"`
	Hash         string           `json:"hash"`
	Base         string           `json:"base"`
	Revision     *string          `json:"revision"`
	Path         string           `json:"path"`
	OldPath      string           `json:"old_path"`
}

type comparisonInput struct {
	Kind   string          `json:"kind"`
	Hashes json.RawMessage `json:"hashes"`
}

const (
	changesPatchLimit = 4 << 20
	changesMessageMax = 8000
)

var changeHash = regexp.MustCompile(`^(?:[[:xdigit:]]{40}|[[:xdigit:]]{64})$`)

type changeRepo string

func (r changeRepo) run(input io.Reader, env []string, limit int, args ...string) ([]byte, bool, error) {
	return r.read(input, env, func(stdout io.Reader) ([]byte, bool, error) {
		return readGitOutput(stdout, limit)
	}, args...)
}

func (r changeRepo) read(input io.Reader, env []string, read func(io.Reader) ([]byte, bool, error), args ...string) ([]byte, bool, error) {
	args = append([]string{"--no-pager", "--no-optional-locks"}, args...)
	env = append(env, "GIT_NO_LAZY_FETCH=1")
	out, over, err := gitOutInput(string(r), env, input, read, args...)
	var ge *gitError
	if errors.As(err, &ge) && ge.stderr != "" {
		err = errors.New("Git: " + ge.stderr)
	}
	return out, over, err
}

func (r changeRepo) output(args ...string) ([]byte, error) {
	out, _, err := r.run(nil, nil, 0, args...)
	return out, err
}

func (r changeRepo) resolve(ref string) string {
	out, err := r.output("rev-parse", "--verify", "--quiet", "--end-of-options", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Changes returns a method-specific result, not the legacy Diff/ChangeSummary
// union: clients distinguish absent fields, explicit nulls, and empty arrays.
func Changes(dir string, q ChangeRequest) (any, error) {
	r := changeRepo(dir)
	if !filepath.IsAbs(dir) {
		return nil, errors.New("The local worktree is unavailable.")
	}
	// Git normally searches parent directories. A deleted .git file in a
	// nested worktree must not silently switch this session to its parent's repo.
	prefix, err := r.output("rev-parse", "--show-prefix", "--is-inside-work-tree")
	if err != nil || string(prefix) != "\ntrue\n" {
		return nil, errors.New("The local worktree is unavailable.")
	}
	switch q.Kind {
	case "working":
		return r.working()
	case "history", "unpushed":
		return r.page(q)
	case "commit":
		return r.commitPatch(q.Hash)
	case "context":
		return r.fileContext(q)
	default:
		return nil, errors.New("Unknown changes request.")
	}
}

type changesPatch struct {
	OK         bool    `json:"ok"`
	Patch      string  `json:"patch"`
	Truncated  bool    `json:"truncated"`
	BaseCommit string  `json:"base_commit"`
	Revision   *string `json:"revision"`
	Message    *string `json:"message,omitempty"`
}

func (r changeRepo) patch(base string, revision *string, env []string) (changesPatch, error) {
	args := []string{"-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false",
		"diff", "--patch", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/",
		"--no-relative", "--find-renames", "--submodule=short", "--ignore-submodules=none", "--unified=3", base}
	if revision != nil {
		args = append(args, *revision)
	}
	raw, _, err := r.run(nil, env, changesPatchLimit+len(diffFileMarker)-1, append(args, "--")...)
	if err != nil {
		return changesPatch{}, err
	}
	over := len(raw) > changesPatchLimit
	text := string(raw)
	if over {
		text = cutAtFile(text, changesPatchLimit)
	}
	return changesPatch{OK: true, Patch: text, Truncated: over, BaseCommit: base, Revision: revision}, nil
}

func (r changeRepo) emptyTree() (string, error) {
	hash, err := r.output("hash-object", "-t", "tree", "--stdin")
	return strings.TrimSpace(string(hash)), err
}

func (r changeRepo) working() (changesPatch, error) {
	base := r.resolve("HEAD^{commit}")
	if base == "" {
		var err error
		base, err = r.emptyTree()
		if err != nil {
			return changesPatch{}, err
		}
	}
	names, err := r.output("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return changesPatch{}, err
	}
	// Compact the NUL-delimited list in place as embedded repositories
	// (reported by Git as a directory entry) and special files are omitted.
	paths := names[:0]
	for name := range bytes.SplitSeq(names, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		fi, err := os.Lstat(filepath.Join(string(r), string(name)))
		if err == nil && (fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0) {
			paths = append(paths, name...)
			paths = append(paths, 0)
		}
	}
	if len(paths) == 0 {
		return r.patch(base, nil, nil)
	}
	index, err := scratchIndex(string(r))
	if err != nil {
		return changesPatch{}, err
	}
	defer os.Remove(index)
	defer os.Remove(index + ".lock")
	env := []string{"GIT_INDEX_FILE=" + index}
	_, _, err = r.run(bytes.NewReader(paths), env, 0, "--literal-pathspecs", "-c", "core.splitIndex=false",
		"add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul", "--")
	if err != nil {
		return changesPatch{}, err
	}
	return r.patch(base, nil, env)
}

func (r changeRepo) commitPatch(hash string) (changesPatch, error) {
	if !changeHash.MatchString(hash) {
		return changesPatch{}, errors.New("Invalid commit ID.")
	}
	commit := r.resolve(hash + "^{commit}")
	if commit == "" {
		return changesPatch{}, errors.New("Commit unavailable.")
	}
	base := r.resolve(commit + "^1")
	if base == "" {
		// A commit starts with its tree followed by its parent list. The
		// first two lines fit in this prefix in both object formats.
		object, _, err := r.run(nil, nil, 256, "cat-file", "commit", commit)
		if err != nil {
			return changesPatch{}, err
		}
		_, afterTree, _ := bytes.Cut(object, []byte("\n"))
		if bytes.HasPrefix(afterTree, []byte("parent ")) {
			return changesPatch{}, errors.New("The commit’s parent is unavailable in this repository.")
		}
		base, err = r.emptyTree()
		if err != nil {
			return changesPatch{}, err
		}
	}
	p, err := r.patch(base, &commit, nil)
	if err != nil {
		return changesPatch{}, err
	}
	body, _, err := r.read(nil, nil, readCommitMessage,
		"log", "-1", "--no-show-signature", "--no-notes", "--no-patch", "--no-color",
		"--no-ext-diff", "--no-textconv", "--encoding=UTF-8", "--format=%b", commit, "--")
	if err != nil {
		return changesPatch{}, err
	}
	message := string(body)
	p.Message = &message
	return p, nil
}

// Trim surrounding whitespace before applying the character limit, without
// retaining an arbitrarily large commit body or cutting a UTF-8 character.
func readCommitMessage(stdout io.Reader) ([]byte, bool, error) {
	reader := bufio.NewReader(stdout)
	var text []byte
	count, lastNonSpace := 0, 0
	for {
		ch, _, err := reader.ReadRune()
		if err == io.EOF {
			return text[:lastNonSpace], false, nil
		}
		if err != nil {
			return nil, false, err
		}
		space := unicode.IsSpace(ch)
		if count == 0 && space {
			continue
		}
		if count == changesMessageMax {
			// Our prefix ends in whitespace. It remains in the result
			// only if there is a later non-whitespace character.
			if !space {
				return text, true, nil
			}
			continue
		}
		text = utf8.AppendRune(text, ch)
		count++
		if !space {
			lastNonSpace = len(text)
			if count == changesMessageMax {
				return text, true, nil
			}
		}
	}
}
