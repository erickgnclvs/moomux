//lint:file-ignore ST1005 User-facing error messages must match the desktop wording and punctuation.

package gitwt

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const changesPageSize = 40

type changesCommit struct {
	Hash      string   `json:"hash"`
	Parents   []string `json:"parents"`
	Refs      []string `json:"refs"`
	Author    string   `json:"author"`
	Email     string   `json:"email"`
	Timestamp string   `json:"timestamp"`
	Subject   string   `json:"subject"`
}

type changesPage struct {
	Commits []changesCommit `json:"commits"`
	More    bool            `json:"more"`
	Basis   string          `json:"basis"`
	*changesPagePins
}

// Only an unborn HEAD omits both pins; nonempty repositories always report
// head, and history reports an explicit null comparison.
type changesPagePins struct {
	Head         string             `json:"head"`
	UnpushedBase *changesComparison `json:"unpushed_base"`
}

type changesComparison struct {
	Kind   string `json:"kind"`
	Hashes any    `json:"hashes"` // a string for upstream, a slice for remotes
}

func (c *changesComparison) exclusions() []string {
	if c.Kind == "upstream" {
		return []string{c.Hashes.(string)}
	}
	return c.Hashes.([]string)
}

const (
	historyBasis      = "Commits reachable from this worktree’s HEAD."
	upstreamBasis     = "Commits absent from the configured upstream, as of the last fetch."
	remoteRefsBasis   = "No upstream is available. Showing commits absent from all local remote-tracking refs."
	noRemoteRefsBasis = "No remote-tracking refs. Showing all local commits."
)

func (r changeRepo) page(q ChangeRequest) (changesPage, error) {
	ref := "HEAD"
	if q.Head != nil {
		ref = *q.Head
		if !changeHash.MatchString(ref) {
			return changesPage{}, errors.New("Invalid history revision.")
		}
	}
	if q.Offset == nil {
		return changesPage{}, errors.New("Invalid history offset.")
	}
	var base *changesComparison
	if q.Kind == "unpushed" && q.UnpushedBase != nil {
		var err error
		base, err = decodeUnpushedComparison(q.UnpushedBase)
		if err != nil {
			return changesPage{}, err
		}
	}
	head := r.resolve(ref + "^{commit}")
	page := changesPage{Commits: make([]changesCommit, 0, changesPageSize), Basis: historyBasis}
	if head == "" {
		if q.Head != nil {
			return changesPage{}, errors.New("History revision is no longer available.")
		}
		page.Basis = "No commits yet."
		return page, nil
	}
	page.changesPagePins = &changesPagePins{Head: head}
	var exclude []string
	if q.Kind == "unpushed" {
		if base == nil {
			var err error
			base, err = r.discoverUnpushedComparison()
			if err != nil {
				return changesPage{}, err
			}
		}
		page.UnpushedBase = base
		exclude = base.exclusions()
		switch {
		case base.Kind == "upstream":
			page.Basis = upstreamBasis
		case len(exclude) == 0:
			page.Basis = noRemoteRefsBasis
		default:
			page.Basis = remoteRefsBasis
		}
	}

	// Put exclusions on stdin so even a repository with many remote refs
	// does not hit the operating system's argument length limit.
	var revisions strings.Builder
	for _, hash := range exclude {
		revisions.WriteByte('^')
		revisions.WriteString(hash)
		revisions.WriteByte('\n')
	}
	log, _, err := r.run(strings.NewReader(revisions.String()), nil, 0,
		"log", "--no-show-signature", "--no-notes", "--no-patch", "--no-color",
		"--no-ext-diff", "--no-textconv", "--topo-order", "--decorate=full", "--encoding=UTF-8", "-z",
		"--format=%H%x00%P%x00%D%x00%an%x00%ae%x00%at%x00%s",
		"--skip="+strconv.FormatUint(*q.Offset, 10), "--max-count="+strconv.Itoa(changesPageSize+1),
		head, "--stdin", "--")
	if err != nil {
		return changesPage{}, err
	}
	if len(log) == 0 {
		return page, nil
	}
	text, terminated := strings.CutSuffix(string(log), "\x00")
	fields := strings.Split(text, "\x00")
	const fieldsPerCommit = 7
	if !terminated || len(fields)%fieldsPerCommit != 0 {
		return changesPage{}, errors.New("Git returned malformed commit history.")
	}
	for record := range slices.Chunk(fields, fieldsPerCommit) {
		if len(page.Commits) == changesPageSize {
			page.More = true
			break
		}
		parents := strings.Fields(record[1])
		if parents == nil {
			parents = []string{}
		}
		refs := []string{}
		if record[2] != "" {
			refs = strings.Split(record[2], ", ")
		}
		page.Commits = append(page.Commits, changesCommit{
			Hash: record[0], Parents: parents, Refs: refs, Author: record[3],
			Email: record[4], Timestamp: record[5], Subject: record[6],
		})
	}
	return page, nil
}

func decodeUnpushedComparison(pin *comparisonInput) (*changesComparison, error) {
	invalid := errors.New("Invalid unpushed comparison revision.")
	base := &changesComparison{Kind: pin.Kind}
	switch pin.Kind {
	case "upstream":
		var hash string
		if err := json.Unmarshal(pin.Hashes, &hash); err != nil {
			return nil, invalid
		}
		base.Hashes = hash
	case "remotes":
		var hashes []string
		if err := json.Unmarshal(pin.Hashes, &hashes); err != nil || hashes == nil {
			return nil, invalid
		}
		base.Hashes = hashes
	default:
		return nil, invalid
	}
	for _, hash := range base.exclusions() {
		if !changeHash.MatchString(hash) {
			return nil, invalid
		}
	}
	return base, nil
}

func (r changeRepo) discoverUnpushedComparison() (*changesComparison, error) {
	if upstream := r.resolve("@{upstream}"); upstream != "" {
		return &changesComparison{"upstream", upstream}, nil
	}
	refs, err := r.output("for-each-ref", "--format=%(objectname)", "refs/remotes")
	if err != nil {
		return nil, err
	}
	hashes := strings.Fields(string(refs))
	slices.Sort(hashes)
	return &changesComparison{"remotes", slices.Compact(hashes)}, nil
}
