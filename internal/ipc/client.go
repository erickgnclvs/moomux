package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/tui"
)

// Client speaks to a Server over a unix socket. It implements tui.Backend,
// so the TUI runs against a remote core with no other changes, and
// sessionview.Source, so the derived per-session state streams from the same
// place — already joined, labelled and status-checked by the core.
type Client struct {
	// Socket is a unix socket path, or a host:port for the tailnet
	// listener — see dial.
	Socket string
	// Timeout bounds one pull call end to end (dial, write, read) when
	// non-zero; zero means no deadline, which is the right default for the
	// TUI's own client since CreateSession legitimately takes as long as a
	// `git worktree add` plus an agent launch. Set it for probes, where a
	// serve that is listening but wedged has to be told apart from a
	// healthy one. Does not touch Run/stream — a snapshot stream is
	// supposed to stay open and idle between ticks.
	Timeout time.Duration

	nudgeOnce sync.Once
	nudgeCh   chan struct{}

	// mu guards the last-good cache below. tui.Backend's Sessions has no
	// error return — it's called from rendering paths, which have nowhere
	// to put one — so a failed call would
	// otherwise return nil and read as "everything was deleted" — the list
	// would empty out mid-render on one failed call. Returning the last
	// known-good answer keeps the UI stale-but-true; Run is what tells the
	// user the connection is down.
	mu           sync.Mutex
	lastSessions []session.Session
	lastCfg      config.Config
}

var (
	_ tui.Backend        = (*Client)(nil)
	_ sessionview.Source = (*Client)(nil)
)

// call dials, sends one request, reads one response, closes. No pooling and
// no multiplexing: a unix connect is tens of microseconds, and independent
// connections mean a slow CreateSession never queues behind a status poll.
//
// ponytail: connection-per-call. Pool it if profiling ever shows the dial
// cost mattering.
func (c *Client) call(method string, a Args) (Result, error) {
	conn, err := c.dial()
	if err != nil {
		return Result{}, err
	}
	defer conn.Close()
	if c.Timeout > 0 {
		// One deadline for the whole exchange, not per-syscall: the failure
		// being bounded here is a server that accepts and then never
		// answers, which a write deadline alone would sail straight past.
		if err := conn.SetDeadline(time.Now().Add(c.Timeout)); err != nil {
			return Result{}, err
		}
	}
	if err := json.NewEncoder(conn).Encode(request{Method: method, Args: a}); err != nil {
		return Result{}, err
	}
	var res response
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&res); err != nil {
		return Result{}, err
	}
	if res.Err != "" {
		return res.Result, wireErr{msg: res.Err, sentinel: sentinels[res.Code]}
	}
	return res.Result, nil
}

// dial reaches the core. A unix socket path is the local case and the
// default; a "host:port" is the tailnet listener, which is the only way in
// for a client that has no filesystem in common with the core. A socket path
// is a path, and a slash settles it before anything else is considered: a
// host:port never contains one, while net.SplitHostPort does not validate
// the port and will happily read "run:1/moomux.sock" as host "run". The
// port has to parse as a number for the same reason, for the slashless
// version of that path: a relative socket name like "moomux:1.sock" splits
// cleanly and would be dialed as TCP host "moomux".
//
// Timeout bounds the connect too, and over TCP that is the difference
// between a 3s "is moomux serve running?" and a minute of nothing: a core
// that is asleep or off the tailnet black-holes the SYN, and a bare
// net.Dial sits on the OS connect timeout (~75s on macOS) before the
// deadline in call() has anything to apply to.
func (c *Client) dial() (net.Conn, error) {
	d := net.Dialer{Timeout: c.Timeout}
	if !strings.ContainsRune(c.Socket, '/') {
		if _, port, err := net.SplitHostPort(c.Socket); err == nil {
			if _, err := strconv.Atoi(port); err == nil {
				return d.Dial("tcp", c.Socket)
			}
		}
	}
	return d.Dial("unix", c.Socket)
}

// mut wraps the calls that change server-side config. The server attaches
// its post-mutation config snapshot to the same response (see
// Server.mutResult), which mut caches into lastCfg for ConfigSnapshot to
// hand back — that's the TUI's own job to apply, on its own Update()
// goroutine (see tui.Backend.ConfigSnapshot's doc comment), so this must
// never refresh a shared *config.Config pointer in place itself.
func (c *Client) mut(method string, a Args) error {
	_, err := c.mutResult(method, a)
	return err
}

// mutResult is mut, keeping the response so a caller that needs more than
// "did it work" (AddProject's path warning) can read it.
func (c *Client) mutResult(method string, a Args) (Result, error) {
	r, err := c.call(method, a)
	if r.Cfg != nil {
		c.mu.Lock()
		c.lastCfg = *r.Cfg
		c.mu.Unlock()
	}
	return r, err
}

// err0 is for the many methods whose only return is an error.
func (c *Client) err0(method string, a Args) error {
	_, err := c.call(method, a)
	return err
}

// sess is for the methods returning (session.Session, error).
func (c *Client) sess(method string, a Args) (session.Session, error) {
	r, err := c.call(method, a)
	if r.Session == nil {
		return session.Session{}, err
	}
	return *r.Session, err
}

// Config fetches the server's config so a client can render without reading
// the config file itself. Not part of tui.Backend — the TUI takes *Config
// separately at construction.
func (c *Client) Config() (*config.Config, error) {
	r, err := c.call("Config", Args{})
	if err != nil {
		return nil, err
	}
	if r.Cfg == nil {
		// Result.Cfg is omitempty, so a server with no config (or any other
		// implementation of this protocol) would otherwise hand back a nil
		// the TUI immediately dereferences.
		return nil, errors.New("server returned no config")
	}
	// Cached here (not just in ConfigSnapshot) so main.go's initial fetch
	// already seeds lastCfg — otherwise a transient failure on the very
	// first post-mutation ConfigSnapshot call would fall back to a
	// still-zero-value config and wipe every project/setting from the TUI.
	c.mu.Lock()
	c.lastCfg = *r.Cfg
	c.mu.Unlock()
	return r.Cfg, nil
}

// ConfigSnapshot implements tui.Backend — see that interface's doc comment.
// Every mutator already caches the server's post-mutation config into
// lastCfg via mut (see Server.mutResult) — that's the whole point of the
// server attaching it to the same response, rather than requiring a second
// "Config" round trip here — so this just hands that back.
func (c *Client) ConfigSnapshot() config.Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastCfg
}

// AgentOptions fetches the server's agent/model/thinking-level tables. Not
// part of tui.Backend — like Config, the TUI fetches it once at startup
// rather than on every render.
func (c *Client) AgentOptions() ([]config.AgentOption, error) {
	r, err := c.call("AgentOptions", Args{})
	if err != nil {
		return nil, err
	}
	return r.Agents, nil
}

func (c *Client) OpenCodeOptions(project string) (config.OpenCodeOptions, error) {
	r, err := c.call("OpenCodeOptions", Args{Project: project})
	if r.OpenCode == nil {
		return config.OpenCodeOptions{}, err
	}
	return *r.OpenCode, err
}

func (c *Client) OpenCodeModelCatalog() config.OpenCodeModelCatalog {
	r, err := c.call("OpenCodeModelCatalog", Args{})
	if err != nil || r.OpenCodeCatalog == nil {
		return config.OpenCodeModelCatalog{Models: []string{}, Status: config.OpenCodeCatalogUnavailable}
	}
	return *r.OpenCodeCatalog
}

// Themes fetches the server's color palettes — the agent-state colors a
// front end renders, and the list a theme picker offers. Like AgentOptions,
// it isn't part of tui.Backend: fetched once at startup, not per render.
func (c *Client) Themes() ([]config.Theme, error) {
	r, err := c.call("Themes", Args{})
	if err != nil {
		return nil, err
	}
	return r.Themes, nil
}

func (c *Client) CheckTmux() ([]string, error) {
	r, err := c.call("CheckTmux", Args{})
	return r.TmuxMismatches, err
}

// SaveFile uploads a file to the server's machine and returns the path it
// was written to — how a remote front end puts a local file in a prompt.
func (c *Client) SaveFile(name string, data []byte) (string, error) {
	r, err := c.call("SaveFile", Args{Name: name, Data: data})
	return r.Path, err
}

// ReadFile fetches a file a path in session id's pane names, from the
// server's machine: its resolved path and its bytes. Only files inside the
// session's worktree, SaveFile's directory or /tmp are served.
func (c *Client) ReadFile(id, path string) (string, []byte, error) {
	r, err := c.call("ReadFile", Args{ID: id, Path: path})
	return r.Path, r.Data, err
}

// ResolveFile answers the absolute path a path in session id's pane names,
// by ReadFile's rules, without reading it — for a front end on the server's
// own machine, which opens the file itself.
func (c *Client) ResolveFile(id, path string) (string, error) {
	r, err := c.call("ResolveFile", Args{ID: id, Path: path})
	return r.Path, err
}

// Pair asks the core to listen on the tailnet, if it isn't already, and
// answers what a phone needs to reach it. The core serves it on the unix
// socket only. Its errors are the core's own user-facing copy, meant to be
// shown as they are.
func (c *Client) Pair() (Pairing, error) {
	r, err := c.call("Pair", Args{})
	if err != nil {
		return Pairing{}, err
	}
	if r.Pairing == nil {
		return Pairing{}, errors.New("server returned no pairing")
	}
	return *r.Pairing, nil
}

func (c *Client) Sessions() []session.Session {
	r, err := c.call("Sessions", Args{})
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		return c.lastSessions
	}
	c.lastSessions = r.Sessions
	return r.Sessions
}

// SuggestedProject asks the core, not this process: over the socket the repo
// path has to exist on the server's machine.
func (c *Client) SuggestedProject() (string, string) {
	r, err := c.call("SuggestedProject", Args{})
	if err != nil {
		return "", ""
	}
	return r.Name, r.Hint
}

func (c *Client) CreateSession(req session.CreateRequest) (session.Session, string, error) {
	r, err := c.call("CreateSession", Args{Req: &req})
	if r.Session == nil {
		return session.Session{}, r.Hint, err
	}
	return *r.Session, r.Hint, err
}

// OpenSession is EnsureTmux over the wire: there is no OpenSession method
// any more, because the core does not open terminals — a front end does
// (see main.go's terminalBackend, which overrides this). It stays only so
// Client satisfies tui.Backend and can be wrapped.
func (c *Client) OpenSession(id string) (string, error) {
	return c.EnsureTmux(id)
}

func (c *Client) EnsureTmux(id string) (string, error) {
	r, err := c.call("EnsureTmux", Args{ID: id})
	return r.Hint, err
}

func (c *Client) StartFresh(id, agent string) (string, error) {
	r, err := c.call("StartFresh", Args{ID: id, Agent: agent})
	return r.Hint, err
}

func (c *Client) DeleteSession(id string) (string, error) {
	r, err := c.call("DeleteSession", Args{ID: id})
	return r.Hint, err
}

func (c *Client) KillTmux(id string) error { return c.err0("KillTmux", Args{ID: id}) }

func (c *Client) WorktreeStatus(id string) (dirty, unpushed, ok bool) {
	r, err := c.call("WorktreeStatus", Args{ID: id})
	if err != nil {
		return false, false, false
	}
	return r.Dirty, r.Unpushed, r.OK
}

func (c *Client) ChangeSummary(id string) (filesChanged, unpushedCommits int, ok bool) {
	r, err := c.call("ChangeSummary", Args{ID: id})
	if err != nil {
		return 0, 0, false
	}
	return r.Files, r.Commits, r.OK
}

// Capture returns each session's pane text, keyed by session id. A failed
// call is an empty map, not nil-with-error, for the same reason the core
// drops uncapturable ids: the caller redraws a grid from it.
func (c *Client) Capture(ids []string) map[string]string {
	r, err := c.call("Capture", Args{IDs: ids})
	// Screens is omitempty, so a successful call that captured nothing
	// decodes to nil — which a caller merging into the result writes to.
	if err != nil || r.Screens == nil {
		return map[string]string{}
	}
	return r.Screens
}

func (c *Client) Review(id string) (string, error) {
	r, err := c.call("Review", Args{ID: id})
	return r.Hint, err
}

func (c *Client) SelectWindow(id string, delta int) error {
	return c.err0("SelectWindow", Args{ID: id, Delta: delta})
}

func (c *Client) Diff(id string) (gitwt.Patch, bool, error) {
	r, err := c.call("Diff", Args{ID: id})
	return gitwt.Patch{Text: r.Patch, Base: r.Base, Commit: r.Commit, Truncated: r.Truncated, Uncommitted: r.Uncommitted}, r.OK, err
}

// ReadBaseFile fetches a repo-relative path's content at session id's diff
// base: commit (a Diff's Patch.Commit), or the base resolved afresh when
// it's empty. It answers the commit read; ok is false for a file the base
// doesn't have.
func (c *Client) ReadBaseFile(id, path, commit string) ([]byte, string, bool, error) {
	r, err := c.call("ReadBaseFile", Args{ID: id, Path: path, Commit: commit})
	return r.Data, r.Commit, r.OK, err
}

func (c *Client) SetSessionTags(id, ticket, pr string) (session.Session, error) {
	return c.sess("SetSessionTags", Args{ID: id, Ticket: ticket, PR: pr})
}

func (c *Client) SetSessionPrompt(id, prompt string) (session.Session, error) {
	return c.sess("SetSessionPrompt", Args{ID: id, Prompt: prompt})
}

func (c *Client) SetSessionAgent(id, agent string, dangerous bool) (session.Session, error) {
	return c.sess("SetSessionAgent", Args{ID: id, Agent: agent, Dangerous: &dangerous})
}

func (c *Client) RenameSession(id, newName string) (session.Session, error) {
	return c.sess("RenameSession", Args{ID: id, Name: newName})
}

func (c *Client) SetSessionArchived(id string, archived bool) (session.Session, error) {
	return c.sess("SetSessionArchived", Args{ID: id, On: archived})
}

func (c *Client) SetSessionPinned(id string, pinned bool) (session.Session, error) {
	return c.sess("SetSessionPinned", Args{ID: id, On: pinned})
}

func (c *Client) SetSessionProtected(id string, protected bool) (session.Session, error) {
	return c.sess("SetSessionProtected", Args{ID: id, On: protected})
}

func (c *Client) ReorderSessions(ids []string) error {
	return c.err0("ReorderSessions", Args{IDs: ids})
}

func (c *Client) MoveProject(name string, delta int) error {
	return c.mut("MoveProject", Args{Name: name, Delta: delta})
}

func (c *Client) CreateFolder(name string) error {
	return c.mut("CreateFolder", Args{Name: name})
}

// SetSessionFolder can create a new folder on its first use (mutating
// server-side config, same as CreateFolder), so — unlike sess()'s other
// callers — it must also cache the response's Cfg the way mut does, or a
// folder created this way would never show up in ConfigSnapshot until some
// unrelated mutator happened to refresh it.
func (c *Client) SetSessionFolder(id, folder string) (session.Session, error) {
	r, err := c.call("SetSessionFolder", Args{ID: id, Name: folder})
	if r.Cfg != nil {
		c.mu.Lock()
		c.lastCfg = *r.Cfg
		c.mu.Unlock()
	}
	if r.Session == nil {
		return session.Session{}, err
	}
	return *r.Session, err
}

func (c *Client) RenameFolder(oldName, newName string) error {
	return c.mut("RenameFolder", Args{Name: oldName, NewName: newName})
}

func (c *Client) SetFolderCollapsed(name string, collapsed bool) error {
	return c.mut("SetFolderCollapsed", Args{Name: name, On: collapsed})
}

func (c *Client) DeleteFolder(name string) error {
	return c.mut("DeleteFolder", Args{Name: name})
}

// ReorderFolders persists the folder-first view's top-level order. mut, not
// err0: it writes FolderMeta.Order in config, so the response's config
// snapshot is what keeps ConfigSnapshot from serving the pre-move order.
func (c *Client) ReorderFolders(names []string) error {
	return c.mut("ReorderFolders", Args{Names: names})
}

// SetProjectCollapsed persists a project group's own collapsed state, for
// a front end that renders projects as collapsible groups. The TUI has no
// caller for it — see config.Project.Collapsed.
func (c *Client) SetProjectCollapsed(project string, collapsed bool) error {
	return c.mut("SetProjectCollapsed", Args{Project: project, On: collapsed})
}

func (c *Client) AddProject(name string, p config.Project) (string, error) {
	r, err := c.mutResult("AddProject", Args{Name: name, Proj: p})
	return r.Hint, err
}

func (c *Client) InitProjectAndAdd(name string, p config.Project) error {
	return c.mut("InitProjectAndAdd", Args{Name: name, Proj: p})
}

func (c *Client) AddPlainProject(name string, p config.Project) error {
	return c.mut("AddPlainProject", Args{Name: name, Proj: p})
}

func (c *Client) UpdateProject(name string, p config.Project) error {
	return c.mut("UpdateProject", Args{Name: name, Proj: p})
}

func (c *Client) RemoveProject(name string) error {
	return c.mut("RemoveProject", Args{Name: name})
}

func (c *Client) SetTheme(theme, appearance string) error {
	return c.mut("SetTheme", Args{Theme: theme, Appearance: appearance})
}

func (c *Client) SetAutoSubmitDefault(autoSubmit bool) error {
	return c.mut("SetAutoSubmitDefault", Args{On: autoSubmit})
}

func (c *Client) SetSortRecentFirst(recentFirst bool) error {
	return c.mut("SetSortRecentFirst", Args{On: recentFirst})
}

func (c *Client) SetAutoTmux(autoTmux bool) error {
	return c.mut("SetAutoTmux", Args{On: autoTmux})
}

func (c *Client) SetCompactDetail(compact bool) error {
	return c.mut("SetCompactDetail", Args{On: compact})
}

func (c *Client) SetTerminalPane(on bool) error {
	return c.mut("SetTerminalPane", Args{On: on})
}

func (c *Client) SetModelExcluded(agent, id string, excluded bool) error {
	return c.mut("SetModelExcluded", Args{Agent: agent, Model: id, On: excluded})
}

func (c *Client) SetAgentExcluded(agent string, excluded bool) error {
	return c.mut("SetAgentExcluded", Args{Agent: agent, On: excluded})
}

// Nudge implements sessionview.Source, asking the server for a snapshot now
// instead of at its next tick. Handed to the live stream goroutine rather
// than written to the connection here, so it can't race that goroutine's
// own writes; dropped on the floor when no stream is connected, since a
// reconnect re-emits everything anyway.
func (c *Client) Nudge() {
	c.nudgeOnce.Do(func() { c.nudgeCh = make(chan struct{}, 1) })
	select {
	case c.nudgeCh <- struct{}{}:
	default:
	}
}

func (c *Client) nudges() chan struct{} {
	c.nudgeOnce.Do(func() { c.nudgeCh = make(chan struct{}, 1) })
	return c.nudgeCh
}

// Run implements sessionview.Source, forwarding the server's snapshot stream
// and reconnecting until ctx is done. Each disconnect emits a snapshot
// carrying only an error, which update.go flashes once — without it the TUI
// keeps rendering the last views forever, which reads as live rather than
// frozen.
func (c *Client) Run(ctx context.Context, out chan<- sessionview.Snapshot) {
	const maxBackoff = 5 * time.Second
	backoff := 200 * time.Millisecond
	for ctx.Err() == nil {
		got, err := c.stream(ctx, out)
		if ctx.Err() != nil {
			return
		}
		if got {
			backoff = 200 * time.Millisecond // a working connection earns a fast retry
		}
		select {
		case out <- sessionview.Snapshot{PollTime: time.Now(), Err: fmt.Sprintf("status stream lost (%v); reconnecting", err)}:
		case <-ctx.Done():
			return
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		if backoff *= 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// stream holds one connection open, forwarding snapshots. got reports
// whether any snapshot arrived, so Run can tell a healthy connection that
// dropped from one that never worked.
func (c *Client) stream(ctx context.Context, out chan<- sessionview.Snapshot) (got bool, err error) {
	conn, err := c.dial()
	if err != nil {
		return false, err
	}
	defer conn.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()
	enc := json.NewEncoder(conn)
	if err := enc.Encode(request{Method: "Watch"}); err != nil {
		return false, err
	}
	// Forward nudges on this connection. Only this goroutine ever writes to
	// conn after the request above, so Nudge itself never touches it.
	go func() {
		nudges := c.nudges()
		for {
			select {
			case <-nudges:
				if err := enc.Encode(nudgeRequest{Nudge: true}); err != nil {
					return
				}
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	dec := json.NewDecoder(bufio.NewReader(conn))
	for {
		var snap sessionview.Snapshot
		if err := dec.Decode(&snap); err != nil {
			return got, err
		}
		got = true
		if snap.PollTime.IsZero() {
			snap.PollTime = time.Now()
		}
		select {
		case out <- snap:
		case <-ctx.Done():
			return got, ctx.Err()
		}
	}
}
