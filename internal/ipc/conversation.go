package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/claudehook"
	"github.com/erickgnclvs/moomux/internal/codexserver"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
)

// Live and historical reads must agree on the agent running in the pane
// now, even when the session was started with a different agent.
func (s *Server) transcriptResolver(id string) (func() (string, error), error) {
	sessions := s.Backend.Sessions()
	i := slices.IndexFunc(sessions, func(x session.Session) bool { return x.ID == id })
	if i < 0 {
		return nil, errors.New("unknown session")
	}
	sess := sessions[i]
	var pinned string
	if ref := sess.Conversation; ref != nil && ref.Agent == "claude" {
		pinned = ref.ID
	}
	return func() (string, error) {
		if s.RunningAgent != nil {
			// A record a crashed Claude left behind still names the pane.
			if agent := s.RunningAgent(sess.TmuxSession); agent != "" && agent != "claude" {
				return "", fmt.Errorf("%s is running in this session; %w", agent, chat.ErrNotClaude)
			}
		}
		var panes []string
		if s.Panes != nil {
			// A parked session has none; the recorded name still counts.
			panes, _ = s.Panes(sess.TmuxSession)
		}
		return conversation.ClaudeTranscript(sess.WorktreePath, sess.TmuxSession, panes, pinned)
	}, nil
}

func (s *Server) conversationHistory(a Args) (chat.Frame, error) {
	id, before := a.ID, a.Before
	reader, codex, err := chat.ParseCodexHistory(id, before)
	if err != nil {
		return chat.Frame{}, err
	}
	if codex {
		choice := reader.Choice()
		reader.Work = a.Work
		page, err := s.readCodex(Args{ID: id, AllowChoices: choice != "", Choice: choice}, nil, reader, nil)
		if err != nil {
			return chat.Frame{}, err
		}
		page.AddWork()
		return chat.Frame{Items: page.Items, More: page.More, Before: page.Before, WorkCut: page.WorkCut}, nil
	}
	resolve, err := s.transcriptResolver(id)
	if err != nil {
		return chat.Frame{}, err
	}
	path, err := resolve()
	if err != nil {
		return chat.Frame{}, err
	}
	return chat.Earlier(path, before)
}

// A saved binding always wins. For ordinary launches without one, resolve
// the foreground process on each read without changing the session.
func (s *Server) readCodex(a Args, target *codexPageTarget, reader chat.CodexRead, acceptWait func(codexserver.Target, string) bool) (chat.CodexPage, error) {
	for _, sess := range s.Backend.Sessions() {
		if sess.ID != a.ID {
			continue
		}
		ref := sess.Conversation
		if sess.Agent != "codex" || sess.Archived || s.RunningAgent == nil || s.RunningAgent(sess.TmuxSession) != "codex" {
			return chat.CodexPage{}, errors.New("no live Codex session")
		}
		if a.Choice != "" && (!a.AllowChoices || ref != nil) {
			return chat.CodexPage{}, errors.New("selected conversation no longer available")
		}
		if ref == nil && s.CodexPane != nil {
			pane := s.CodexPane(sess.TmuxSession)
			if pane.Rollout != "" {
				if a.Choice != "" {
					return chat.CodexPage{}, errors.New("selected conversation no longer available")
				}
				return reader.RolloutMessages(pane.Rollout, sess.WorktreePath)
			}
			if len(pane.Daemon) > 0 {
				selection := chat.CodexSelection{
					Screen: pane.Screen, CursorY: pane.CursorY, Columns: pane.Columns,
					AllowChoices: a.AllowChoices, Choice: a.Choice,
				}
				check := target != nil && a.CheckReply && a.Choice == ""
				if check && acceptWait != nil {
					selection.AcceptWaitCandidate = func(thread, reason string) bool {
						peer := codexThreadTarget(sess, pane, thread)
						return peer.Thread != "" && acceptWait(peer, reason)
					}
				}
				page, err := reader.DaemonMessages(pane.Daemon, sess.WorktreePath, selection)
				if err == nil && check {
					*target = targetForCodexPage(sess, pane, page)
				}
				return page, err
			}
		}
		if ref == nil || ref.Agent != "codex" || ref.ID == "" {
			return chat.CodexPage{}, errors.New("no saved Codex thread")
		}
		return reader.PinnedMessages(ref.ID, sess.WorktreePath)
	}
	return chat.CodexPage{}, errors.New("unknown session")
}

// claudeLive starts recording the replies of the Claude that has the
// transcript at path open. Nil means no drafts, never an error: the chat
// works without them.
func claudeLive(path string) *chat.Live {
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	find := func() (conversation.ClaudeRecord, bool) {
		running := conversation.ClaudeRunning()
		// A crashed Claude's record can outlive it beside its successor's.
		i := slices.IndexFunc(running, func(r conversation.ClaudeRecord) bool { return r.SessionID == id && r.InTurn() })
		if i < 0 {
			i = slices.IndexFunc(running, func(r conversation.ClaudeRecord) bool { return r.SessionID == id })
		}
		if i < 0 {
			return conversation.ClaudeRecord{}, false
		}
		return running[i], true
	}
	if r, ok := find(); !ok || !claudehook.SupportsDisplay(r.Version) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	settings, err := conversation.ClaudeSettings()
	if err == nil {
		err = claudehook.EnsureDisplayHook(settings)
	}
	if err != nil {
		slog.Warn("chat: live text hook not installed", "err", err)
		return nil
	}
	spool, release, err := claudehook.OpenSpool(home, id)
	if err != nil {
		slog.Warn("chat: live text unavailable", "err", err)
		return nil
	}
	return &chat.Live{Spool: spool, Close: release, Writing: func() bool {
		r, ok := find()
		return ok && r.InTurn()
	}}
}

// conversation streams session id's Claude transcript as chat.Frame lines
// until the client hangs up: an ok line just before the first frame, or one
// error line and the connection closes. The client writes nothing after its
// request, so r reaching EOF or an error is the hang-up. See
// docs/wire-protocol.md, "Conversation".
func (s *Server) conversation(c net.Conn, r io.Reader, a Args) {
	enc := json.NewEncoder(c)
	// Transcripts are full of code and HTML: escaping <, > and & would
	// send each as six bytes.
	enc.SetEscapeHTML(false)
	fail := func(msg string) { _ = enc.Encode(response{Err: msg}) }
	resolve, err := s.transcriptResolver(a.ID)
	if err != nil {
		fail(err.Error())
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		_, _ = io.Copy(io.Discard, r)
	}()
	var live func(string) *chat.Live
	if a.Draft {
		live = claudeLive
	}
	opened := false
	err = chat.Follow(ctx, resolve, live, func(f chat.Frame) error {
		// A client that stops reading must not hold this goroutine
		// and its descriptor forever, as in stream.
		_ = c.SetWriteDeadline(time.Now().Add(s.timeout()))
		if !opened {
			opened = true
			if err := enc.Encode(response{Result: Result{OK: true}}); err != nil {
				return err
			}
		}
		return enc.Encode(f)
	})
	if err != nil && !opened {
		fail(err.Error())
	}
}
