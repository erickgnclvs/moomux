// Package session persists moomux session metadata to JSON.
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
	"github.com/erickgnclvs/moomux/internal/conversation"
)

type Session struct {
	ID           string    `json:"id"`
	Project      string    `json:"project"`
	Name         string    `json:"name"`
	Branch       string    `json:"branch"`
	WorktreePath string    `json:"worktree_path"`
	TmuxSession  string    `json:"tmux_session"`
	CreatedAt    time.Time `json:"created_at"`
	Agent        string    `json:"agent,omitempty"`       // "claude", "codex", "opencode", "antigravity"; empty = "claude"
	Dangerous    bool      `json:"dangerous,omitempty"`   // run Agent with its permission-skipping flag (claude/antigravity: --dangerously-skip-permissions, codex: --yolo); no-op for opencode
	AgentPort    int       `json:"agent_port,omitempty"`  // legacy OpenCode port, retained for stored sessions
	Ticket       string    `json:"ticket,omitempty"`      // ticket URL (e.g. Asana, Jira, Linear)
	PR           string    `json:"pr,omitempty"`          // pull request URL (e.g. GitHub, GitLab)
	Order        int64     `json:"order,omitempty"`       // manual sort position within a project; 0 = unset, falls back to CreatedAt
	LastOpened   time.Time `json:"last_opened,omitempty"` // when OpenSession last attached to this session; zero if never opened
	Archived     bool      `json:"archived,omitempty"`    // hidden from the default list, but not deleted
	Pinned       bool      `json:"pinned,omitempty"`      // listed first within its project or folder; display only, Order is untouched
	Protected    bool      `json:"protected,omitempty"`   // App.DeleteSession refuses it until this is cleared
	NewBranch    bool      `json:"new_branch,omitempty"`  // true if moomux created Branch fresh (vs. checking out an existing one); safe to delete on session delete
	BaseBranch   string    `json:"base_branch,omitempty"` // the branch Branch was cut from, when NewBranch; empty for a resumed branch or a no-worktree project, where there is none to diff against
	Prompt       string    `json:"prompt,omitempty"`      // first prompt typed into the agent at creation time, captured directly rather than relying on the agent's own log
	Folder       string    `json:"folder,omitempty"`      // name of a collapsible group (config.Config.Folders) this session is filed under; the namespace is global, not scoped to this session's project, so the same name groups sessions across projects; "" = top-level

	// Identity established by StartFresh; nil preserves legacy launch behavior.
	Conversation *conversation.Reference `json:"conversation,omitempty"`
	// ClaudeSessionID is the conversation this session's Claude last had
	// open, copied from Claude's own process record while it runs (Claude
	// deletes that record on exit), so a revive can resume it by ID.
	ClaudeSessionID string `json:"claude_session_id,omitempty"`
}

// CreateRequest is everything one "new session" action carries.
//
// It's a struct rather than a parameter list because creating a session is a
// transaction, not a single call: the worktree and tmux pane come up, the PR
// tag is attached, the first prompt is composed and stored, and finally the
// prompt is typed into the agent's pane. That sequence — and the rule that a
// failure after the pane exists degrades to a hint rather than a failed
// create — used to live in the TUI, which meant every front end had to
// replay it exactly. It had already drifted: `moomux spawn` composed the
// prompt differently and skipped two of the steps.
type CreateRequest struct {
	OpenCodeAgent string `json:",omitempty"` // Native primary agent selected within OpenCode.
	Project       string
	Name          string
	Agent         string
	// Branch is an existing branch to check out; empty means cut a new one.
	Branch     string
	BaseBranch string
	Ticket     string
	PR         string
	Model      string
	Thinking   string
	// Prompt is the first task to hand the agent. Empty means don't type
	// anything into the pane.
	Prompt string
	// AutoSubmit presses Enter after typing Prompt.
	AutoSubmit bool
	// OpenTerminal says the front end is opening a terminal on the new
	// session. The core never opens one itself — that's the front end's
	// job, since it's the one with a terminal (see main.go's
	// terminalBackend) — so this only tells the core to treat the session
	// as opened now, and to skip the "attach with…" hint nobody needs.
	OpenTerminal bool
	// Dangerous runs the agent with its permission-skipping flag. nil means
	// "use the project's own default" — a plain bool can't express that,
	// since an explicit false and an unset field would be identical.
	Dangerous *bool
	// Spawned marks a create made by `moomux spawn` — some agent delegating
	// work, not the user choosing — so it doesn't change the remembered
	// default agent (config.Config.LastAgent).
	Spawned bool
	// Folder files the new session under this folder, creating it on first
	// use, same as SetSessionFolder. Empty leaves it top-level.
	Folder string
}

// AgentName returns the effective agent name, defaulting to "claude" for legacy sessions.
func (s Session) AgentName() string {
	if s.Agent == "" {
		return "claude"
	}
	if s.Agent == "agy" {
		return "antigravity"
	}
	return s.Agent
}

type fileShape struct {
	Version  int                `json:"version"`
	Sessions map[string]Session `json:"sessions"`
}

type Store struct {
	Path string

	mu       sync.Mutex
	sessions map[string]Session
	// extraTop and extraSessions hold the keys of the file that this build
	// has no field for, top level and per session, so save writes them back.
	// Without them a binary older than some field (say Protected) erased it
	// from every session on its first save. Reloaded with sessions on every
	// mutation; a session dropped from sessions drops its extras with it.
	extraTop      map[string]json.RawMessage
	extraSessions map[string]map[string]json.RawMessage
}

// sessionKeys is every JSON key Session itself encodes. These are never kept
// as extras, so a field this build clears (omitempty leaves it out) stays
// cleared instead of coming back from the copy read at load.
var sessionKeys = func() map[string]bool {
	keys := map[string]bool{}
	t := reflect.TypeFor[Session]()
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		keys[name] = true
	}
	return keys
}()

// lock takes the in-process mutex and then the cross-process file lock, so a
// reload-modify-save cycle cannot interleave with another moomux process's.
// The returned func releases both. Load and Reload only read, and save
// replaces the file atomically, so they need no file lock.
func (s *Store) lock() (func(), error) {
	s.mu.Lock()
	unlock, err := atomicfile.Lock(s.Path)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return func() { unlock(); s.mu.Unlock() }, nil
}

func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]Session{}
	return s.reloadLocked()
}

// reloadLocked re-reads the store file into memory. Every mutating method
// calls this first so its write lands on top of whatever other moomux
// processes (e.g. a `moomux spawn` sharing this same sessions.json) have
// saved since this Store last loaded, instead of overwriting their changes
// with a stale in-memory snapshot. Caller must hold mu.
func (s *Store) reloadLocked() error {
	if s.sessions == nil {
		s.sessions = map[string]Session{}
	}
	data, err := os.ReadFile(s.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var f fileShape
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	var top map[string]json.RawMessage
	var raw struct {
		Sessions map[string]map[string]json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal(data, &top); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	delete(top, "version")
	delete(top, "sessions")
	s.extraTop = top
	s.extraSessions = map[string]map[string]json.RawMessage{}
	for id, rec := range raw.Sessions {
		for k := range rec {
			if sessionKeys[k] {
				delete(rec, k)
			}
		}
		if len(rec) > 0 {
			s.extraSessions[id] = rec
		}
	}
	if f.Sessions != nil {
		s.sessions = f.Sessions
	}
	return nil
}

func (s *Store) save() error {
	out := map[string]json.RawMessage{}
	for k, v := range s.extraTop {
		out[k] = v
	}
	sessions := make(map[string]json.RawMessage, len(s.sessions))
	for id, sess := range s.sessions {
		rec, err := json.Marshal(sess)
		if err != nil {
			return err
		}
		if extra := s.extraSessions[id]; len(extra) > 0 {
			merged := map[string]json.RawMessage{}
			if err := json.Unmarshal(rec, &merged); err != nil {
				return err
			}
			for k, v := range extra {
				merged[k] = v
			}
			if rec, err = json.Marshal(merged); err != nil {
				return err
			}
		}
		sessions[id] = rec
	}
	var err error
	if out["version"], err = json.Marshal(1); err != nil {
		return err
	}
	if out["sessions"], err = json.Marshal(sessions); err != nil {
		return err
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	// 0600: sessions hold first prompts and ticket/PR URLs.
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(s.Path, data, 0o600)
}

func (s *Store) Put(sess Session) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	s.sessions[sess.ID] = sess
	return s.save()
}

func (s *Store) Delete(id string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	delete(s.sessions, id)
	return s.save()
}

// SetArchived flips a session's Archived flag and persists it. The session
// itself (worktree, tmux entry, metadata) is left untouched — archiving only
// hides it from the default list.
func (s *Store) SetArchived(id string, archived bool) (Session, error) {
	return s.Update(id, func(sess *Session) { sess.Archived = archived })
}

// SetPinned flips a session's Pinned flag and persists it. Like archiving,
// it only changes where the session is listed (sessionview floats pinned
// sessions to the top of their group); its Order is left alone, so
// unpinning puts it back exactly where it was.
func (s *Store) SetPinned(id string, pinned bool) (Session, error) {
	return s.Update(id, func(sess *Session) { sess.Pinned = pinned })
}

// SetProtected flips a session's Protected flag and persists it.
func (s *Store) SetProtected(id string, protected bool) (Session, error) {
	return s.Update(id, func(sess *Session) { sess.Protected = protected })
}

// Update applies edit to the freshly reloaded session id and persists it.
// Prefer it to Get-then-Put for any change to a few fields: Put writes the
// whole record, so a copy read earlier would revert whatever another caller
// or process changed in between (Protected, tags, or a deleted session
// coming back).
func (s *Store) Update(id string, edit func(*Session)) (Session, error) {
	unlock, err := s.lock()
	if err != nil {
		return Session{}, err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return Session{}, err
	}
	sess, ok := s.sessions[id]
	if !ok {
		return Session{}, fmt.Errorf("unknown session %q", id)
	}
	edit(&sess)
	s.sessions[id] = sess
	if err := s.save(); err != nil {
		return Session{}, err
	}
	return sess, nil
}

// RenameProject moves every session of project from to project to, in one
// locked save. IDs, worktree paths, branches and tmux names stay as they
// are: like a renamed session's, an ID is only a key after creation.
func (s *Store) RenameProject(from, to string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	for id, sess := range s.sessions {
		if sess.Project == from {
			sess.Project = to
			s.sessions[id] = sess
		}
	}
	return s.save()
}

// Reload re-reads the store file from disk, picking up sessions written by
// another moomux process (e.g. `moomux spawn`) since this Store last loaded.
func (s *Store) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reloadLocked()
}

func (s *Store) Get(id string) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	return sess, ok
}

// All returns every session ordered by manual Order ascending (0 = unset,
// so unordered sessions sort first — matching where a freshly created
// session should land), falling back to CreatedAt descending among
// sessions with equal Order, and finally to ID so the order is total: the
// input is a map, so any pair that ties on every other field would come
// back in a different order on every call, and clients (the Mac app's
// sidebar) re-diff their whole list when it changes.
func (s *Store) All() []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Session, 0, len(s.sessions))
	for _, v := range s.sessions {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// SortByRecent reorders sessions most-recently-touched first: the later of
// LastOpened and CreatedAt, so a session created without a terminal (moomux
// spawn) counts as new rather than sinking below every session ever opened.
// Ties fall back to CreatedAt descending, then ID so the order is total.
// Used in place of the manual Order sort when Config.SortRecentFirst is on.
func SortByRecent(sessions []Session) {
	recent := func(s Session) time.Time {
		if s.CreatedAt.After(s.LastOpened) {
			return s.CreatedAt
		}
		return s.LastOpened
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		if ri, rj := recent(sessions[i]), recent(sessions[j]); !ri.Equal(rj) {
			return ri.After(rj)
		}
		if !sessions[i].CreatedAt.Equal(sessions[j].CreatedAt) {
			return sessions[i].CreatedAt.After(sessions[j].CreatedAt)
		}
		return sessions[i].ID < sessions[j].ID
	})
}

func (s *Store) ByProject(project string) []Session {
	all := s.All()
	out := make([]Session, 0, len(all))
	for _, sess := range all {
		if sess.Project == project {
			out = append(out, sess)
		}
	}
	return out
}

// Reorder assigns sequential Order values (1..N) to the given sessions, in
// the order given, and persists the store in a single write. Callers pass a
// full project's sessions (e.g. from ByProject) after rearranging them, so
// the rest of that project's ordering stays self-consistent; sessions
// outside the given slice are left untouched.
func (s *Store) Reorder(sessions []Session) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	// sessions may be a snapshot the caller fetched before this reload;
	// writing it back wholesale would clobber any other field a concurrent
	// process changed since (e.g. a tag set from another moomux process).
	// Apply only the Order change, to the freshly reloaded session.
	for i, sess := range sessions {
		current, ok := s.sessions[sess.ID]
		if !ok {
			continue
		}
		current.Order = int64(i + 1)
		s.sessions[sess.ID] = current
	}
	return s.save()
}

func MakeID(project, name string) string { return project + ":" + name }

func DefaultPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "moomux", "sessions.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "moomux", "sessions.json")
}
