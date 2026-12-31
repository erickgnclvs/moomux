package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/codexserver"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/mail"
	"github.com/erickgnclvs/moomux/internal/opencode"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

// Mail is the store of messages between sessions, next to the session store.
func (a *App) Mail() *mail.Store {
	return &mail.Store{Dir: filepath.Join(filepath.Dir(a.Store.Path), "messages")}
}

// MailParty is s as one end of a message.
func MailParty(s session.Session) mail.Party {
	return mail.Party{ID: s.ID, Agent: s.AgentName(), Created: s.CreatedAt}
}

// MailCaller identifies the session a message command runs in. It becomes
// the sender's name, so unlike `moomux tag` it never goes by the working
// directory, which an agent can change, or by a conversation ID in the
// environment alone, which anything can set. The command must run inside the
// session's pane, or be a process that OpenCode's server says one of the
// session's conversations started, or carry the key that moomux handed to the
// session's Codex thread. An agent's shared server serves many conversations,
// so under one the pane is never evidence, even if the server runs in it.
func (a *App) MailCaller(key string) (session.Session, error) {
	return a.mailCaller(key, a.codexShows)
}

// shownThread looks for Codex thread id in a session's pane. It returns the
// thread open there, or none if that is certainly not id. ok is false if it
// can't tell.
type shownThread func(s session.Session, id string) (open codexserver.Target, ok bool)

// callerLine is this process and every one above it. Tests replace it, since
// they may themselves run under an agent's shared server.
var callerLine = func() []int { return tmux.Lineage(os.Getpid()) }

func (a *App) mailCaller(key string, shown shownThread) (session.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	line := callerLine()
	server, err := sharedServer(ctx, line)
	if err != nil {
		return session.Session{}, err
	}
	paneErr := fmt.Errorf("it runs on %s's shared server", server)
	if server == "" {
		var name string
		if name, paneErr = a.Tmux.CallerSession(); paneErr == nil {
			if s, ok := a.SessionForTmuxName(name); ok {
				return s, nil
			}
			return session.Session{}, fmt.Errorf("tmux session %s is not a moomux session", name)
		}
	}
	if id := os.Getenv("CODEX_THREAD_ID"); id != "" && server != "opencode" {
		return a.codexCaller(ctx, id, key, line, shown)
	}
	id := os.Getenv("OPENCODE_SESSION_ID")
	if id == "" {
		return session.Session{}, fmt.Errorf("can't tell which session this is; run this from an agent in a moomux session, outside any sandbox (%w)", paneErr)
	}
	folder := conversation.OpenCodeFolder(id)
	if folder == "" || !opencode.Runs(ctx, folder, id, line) {
		return session.Session{}, fmt.Errorf("can't tell which session this is: opencode does not confirm that conversation %s is running this command; run it in the foreground, outside any sandbox", id)
	}
	for _, s := range a.Store.All() {
		if s.Conversation != nil && s.Conversation.Agent == "opencode" && s.Conversation.ID == id {
			return s, nil
		}
	}
	switch here := a.sessionsAt(folder); len(here) {
	case 0:
		return session.Session{}, fmt.Errorf("this opencode conversation started in %s, which is no moomux session's worktree", folder)
	case 1:
		return here[0], nil
	default:
		return session.Session{}, fmt.Errorf("can't tell which session this is: %d sessions share %s", len(here), folder)
	}
}

// sharedServer names the agent whose shared server is among the processes in
// line, or "". Codex's is also known by the control socket it owns.
func sharedServer(ctx context.Context, line []int) (string, error) {
	agent, ok := tmux.SharedServer(line)
	if !ok {
		return "", errors.New("can't tell which session this is: the processes above this command can't be read")
	}
	if agent == "" && slices.Contains(line, codexserver.ServerPID(ctx)) {
		agent = "codex"
	}
	return agent, nil
}

// codexCaller is the session that has Codex thread id open and whose key for
// it the command carries. Codex's shared server runs the commands of every
// thread and doesn't say which process belongs to which, so id is only a
// claim. A key alone is not enough either, since it can be copied: it counts
// only under that server, and only while the thread is open in that session's
// pane. Without the key, the thread that id names is sent it, and the caller
// learns nothing.
func (a *App) codexCaller(ctx context.Context, id, key string, line []int, shown shownThread) (session.Session, error) {
	s, target, err := a.codexOpenIn(id, shown)
	if err != nil {
		return session.Session{}, fmt.Errorf("can't tell which session this is: %w", err)
	}
	if !slices.Contains(line, target.PID) {
		return session.Session{}, fmt.Errorf("can't tell which session this is: this command names Codex thread %s but does not run on Codex's shared server", id)
	}
	if key != "" {
		if a.Mail().HasKey(MailParty(s), id, key) {
			return s, nil
		}
		return session.Session{}, errors.New("that key is not this conversation's; run the command without -key to be sent the right one")
	}
	how, err := a.keyNote(s, id)
	if err != nil {
		return session.Session{}, err
	}
	if err := deliverCodex(ctx, target, "Moomux: a `moomux msg` command that named this conversation had no key, so it was refused. "+how+" If you ran no such command, ignore this."); err != nil && !errors.Is(err, mail.ErrUnconfirmed) {
		return session.Session{}, fmt.Errorf("this command needs the conversation's key, and it could not be sent there: %w", err)
	}
	return session.Session{}, errors.New("this command needs the conversation's key, which moomux has now sent to the conversation; run it again as the notice there says")
}

// paneRetry is how long a pane gets to finish drawing. Tests shorten it.
var paneRetry = 500 * time.Millisecond

// codexOpenIn is the one session whose pane shows Codex thread id. A thread
// can be resumed in any folder, so every session counts, and one whose pane
// can't be read might be a second. A pane that is being redrawn can't be read
// either, so it looks again before giving up.
func (a *App) codexOpenIn(id string, shown shownThread) (session.Session, codexserver.Target, error) {
	for try := 0; ; try++ {
		var in session.Session
		var target codexserver.Target
		var open, unclear []string
		for _, s := range a.Store.All() {
			if t, ok := shown(s, id); !ok {
				unclear = append(unclear, s.ID)
			} else if t.Thread == id {
				in, target = s, t
				open = append(open, s.ID)
			}
		}
		switch {
		case len(open) > 1:
			return session.Session{}, codexserver.Target{}, fmt.Errorf("thread %s is open in several sessions: %s", id, strings.Join(open, ", "))
		case len(unclear) == 0 && len(open) == 1:
			return in, target, nil
		case len(unclear) == 0:
			return session.Session{}, codexserver.Target{}, fmt.Errorf("thread %s is not open in any session's pane", id)
		case try == 2:
			return session.Session{}, codexserver.Target{}, fmt.Errorf("moomux can't rule out that Codex thread %s is open in %s, whose screen it can't match to a thread; try again when that session is at its prompt", id, strings.Join(unclear, ", "))
		}
		time.Sleep(paneRetry)
	}
}

// codexShows is the shownThread that reads the real pane.
func (a *App) codexShows(s session.Session, id string) (codexserver.Target, bool) {
	none := codexserver.Target{}
	if live, err := a.Tmux.HasSession(s.TmuxSession); err != nil || !live {
		return none, err == nil
	}
	if codex, ok := a.Tmux.ShowsCodex(s.TmuxSession); !ok || !codex {
		return none, ok
	}
	return codexPaneShows(s, a.Tmux.CodexPane(s.TmuxSession), id)
}

func codexPaneShows(s session.Session, pane tmux.CodexPane, id string) (codexserver.Target, bool) {
	none := codexserver.Target{}
	if pane.Rollout != "" {
		// An embedded Codex. If it has id open too, id has two panes.
		other := conversation.CodexRolloutID(pane.Rollout)
		return none, other != "" && other != id
	}
	// A pristine welcome screen can exclude this pane, never identify a sender.
	if pane.ClientPID != "" && pane.DaemonPID > 1 && chat.CodexWelcome(pane.Screen, pane.CursorY) {
		return none, true
	}
	if pane.DaemonPID <= 1 || len(pane.Daemon) == 0 {
		return none, false
	}
	if !slices.ContainsFunc(pane.Daemon, func(file string) bool { return conversation.CodexRolloutID(file) == id }) {
		return none, true // the pane's server doesn't have id loaded
	}
	return codexOnScreen(s, pane, id)
}

// keyNote tells Codex thread id, open in s, how to prove its commands are its.
func (a *App) keyNote(s session.Session, id string) (string, error) {
	key, err := a.Mail().Key(MailParty(s), id)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("In this conversation, start every such command with `moomux msg -key %s`, for example `moomux msg -key %[1]s read`. "+
		"The key shows that a command comes from this session, so never share it.", key), nil
}

func deliverCodex(ctx context.Context, target codexserver.Target, text string) error {
	c, err := codexserver.Open(ctx, target)
	if err != nil {
		return err
	}
	defer c.Close()
	return codexOutcome(c.Deliver(ctx, "moomux_message", text))
}

// sessionsAt lists every session whose worktree is the innermost one around
// path. Projects without worktrees run several sessions in one folder.
func (a *App) sessionsAt(path string) []session.Session {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	path = real(path)
	var out []session.Session
	depth := -1
	for _, s := range a.Store.All() {
		wt := real(s.WorktreePath)
		if s.WorktreePath == "" || path != wt && !pathWithin(wt, path) {
			continue
		}
		switch {
		case len(wt) > depth:
			out, depth = []session.Session{s}, len(wt)
		case len(wt) == depth:
			out = append(out, s)
		}
	}
	return out
}

// MailHookSession is the session agent's hook runs for, given the process
// that started it. That process must be that agent, not just any program
// whose output would then count as a delivered notice. Only the agent the
// user sees in the session's agent pane counts. An agent that same agent started (`claude -p` in a
// shell command, say) inherits the pane's environment and runs the same
// hooks, and must not swallow its messages.
func (a *App) MailHookSession(agent string, agentPID int) (session.Session, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if server, err := sharedServer(ctx, callerLine()); err != nil || server != "" {
		return session.Session{}, false
	}
	name, err := a.Tmux.CallerSession()
	if err != nil {
		return session.Session{}, false
	}
	s, ok := a.SessionForTmuxName(name)
	if !ok || !a.Tmux.IsAgentPane(name, os.Getenv("TMUX_PANE")) || tmux.AgentProcess(agentPID) != agent || !tmux.Foreground(agentPID) {
		return session.Session{}, false
	}
	return s, true
}

// errHeld means nothing can be handed over now; a later attempt may work.
var errHeld = errors.New("not deliverable now")

// DeliverMail tells the agent in s about its new messages through that
// agent's own control API. It never types into the pane, so text the user is
// composing there is safe. Claude Code, Antigravity and an embedded Codex
// have no such API: their hooks collect the notice instead (see
// `moomux hook <agent> mail`), and this leaves the messages for them.
func (a *App) DeliverMail(s session.Session) error {
	if live, err := a.Tmux.HasSession(s.TmuxSession); err != nil || !live {
		return errHeld
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var hand func(string) error
	switch a.Tmux.RunningAgent(s.TmuxSession) {
	case "opencode":
		// Several conversations can share the folder; the pane's title says
		// which one is open. The newest one need not be it.
		id := conversation.OpenCodeShown(s.WorktreePath, a.Tmux.PaneTitle(s.TmuxSession))
		if id == "" {
			return errHeld
		}
		hand = func(notice string) error { return opencode.Notify(ctx, s.WorktreePath, id, notice) }
	case "codex":
		target, ok := a.codexThread(s)
		if !ok {
			return errHeld
		}
		how, err := a.keyNote(s, target.Thread)
		if err != nil {
			return err
		}
		hand = func(notice string) error { return deliverCodex(ctx, target, notice+" "+how) }
	default:
		return errHeld
	}
	_, err := a.Mail().Notify(MailParty(s), hand)
	return err
}

// codexOutcome keeps a notice Codex didn't answer for from counting as
// delivered.
func codexOutcome(err error) error {
	if errors.Is(err, codexserver.ErrUncertain) {
		return mail.ErrUnconfirmed
	}
	return err
}

// codexThread is the thread shown in s's pane on Codex's shared server. An
// embedded Codex has no server to talk to.
func (a *App) codexThread(s session.Session) (codexserver.Target, bool) {
	pane := a.Tmux.CodexPane(s.TmuxSession)
	if pane.DaemonPID <= 1 {
		return codexserver.Target{}, false
	}
	return codexOnScreen(s, pane, "")
}

// codexOnScreen is the one thread of the pane's server whose history is on
// screen. The server has the threads of every folder, and any of them can be
// resumed here. Two that both match prove nothing, and neither does a match
// if the thread asked about, must, couldn't be compared.
func codexOnScreen(s session.Session, pane tmux.CodexPane, must string) (codexserver.Target, bool) {
	var target codexserver.Target
	seen := make(map[string]bool)
	for _, file := range pane.Daemon {
		id := conversation.CodexRolloutID(file)
		if seen[id] {
			return codexserver.Target{}, false
		}
		seen[id] = true
		folder := conversation.CodexRolloutFolder(file)
		page, err := chat.CodexRead{SessionID: s.ID}.DaemonMessages([]string{file}, folder,
			chat.CodexSelection{Screen: pane.Screen, CursorY: pane.CursorY, Columns: pane.Columns})
		if err != nil || page.Thread == "" {
			if id == must && !chat.CodexMismatch(err) {
				return codexserver.Target{}, false
			}
			continue
		}
		if target.Thread != "" {
			return codexserver.Target{}, false
		}
		target = codexserver.Target{PID: pane.DaemonPID, Thread: page.Thread, CWD: folder, Rollout: file}
	}
	return target, target.Thread != ""
}

// CarryMail delivers messages for as long as ctx lives. Only a process that
// owns the core runs it. It is what reaches a session that was parked or
// waiting on a prompt when its message was sent; `moomux msg send` itself
// makes the first attempt.
func (a *App) CarryMail(ctx context.Context) {
	box := a.Mail()
	var pruned time.Time
	_ = box.Until(ctx, func() (bool, error) {
		if time.Since(pruned) > time.Hour {
			box.Prune()
			pruned = time.Now()
		}
		for _, p := range box.Waiting() {
			s, ok := a.mailSession(p)
			if !ok {
				continue
			}
			if err := a.DeliverMail(s); err != nil && !errors.Is(err, errHeld) {
				slog.Warn("message delivery failed; will retry", "session", s.ID, "err", err)
			}
		}
		return false, nil
	})
}

// mailSession is p's session, if that same session still exists.
func (a *App) mailSession(p mail.Party) (session.Session, bool) {
	_ = a.Store.Reload()
	s, ok := a.Store.Get(p.ID)
	return s, ok && MailParty(s).Same(p)
}

// MailStatus says in one phrase where a message stands, and for one not yet
// announced, what it is waiting for.
func (a *App) MailStatus(m mail.Message, live map[string]bool) string {
	const at = "Jan 2 15:04"
	if !m.Read.IsZero() {
		return "read " + m.Read.Local().Format(at)
	}
	s, ok := a.mailSession(m.To)
	switch {
	case !ok:
		return "undeliverable: the session was deleted"
	case !m.Notified.IsZero():
		return "delivered " + m.Notified.Local().Format(at) + ", not read yet"
	case !m.Tried.IsZero():
		return "queued: a notice at " + m.Tried.Local().Format(at) + " was not confirmed; it is tried again after a few minutes"
	case !live[s.TmuxSession]:
		return "queued: the session is parked and gets it after it is reopened"
	case s.AgentName() == "claude":
		return "queued: the session is told within seconds, or at its next turn"
	}
	return "queued: the session is told at its next safe point"
}
