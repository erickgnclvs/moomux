package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
)

// conversation streams session id's Claude transcript as chat.Frame lines
// until the client hangs up: an ok line just before the first frame, or one
// error line and the connection closes. The client writes nothing after its
// request, so r reaching EOF or an error is the hang-up. See
// docs/wire-protocol.md, "Conversation".
//
// It follows the agent running in the session's pane now, not the one the
// session was started with: quit OpenCode and run claude in its pane, and
// the chat is Claude's; quit Claude and run another agent, and the stream
// ends (chat.ErrNotClaude). Claude's own record naming the pane is what
// finds its conversation, whatever the session's agent.
func (s *Server) conversation(c net.Conn, r io.Reader, id string) {
	enc := json.NewEncoder(c)
	// Transcripts are full of code and HTML: escaping <, > and & would
	// send each as six bytes.
	enc.SetEscapeHTML(false)
	fail := func(msg string) { _ = enc.Encode(response{Err: msg}) }
	sessions := s.Backend.Sessions()
	i := slices.IndexFunc(sessions, func(x session.Session) bool { return x.ID == id })
	if i < 0 {
		fail("unknown session")
		return
	}
	sess := sessions[i]
	var pinned string
	if ref := sess.Conversation; ref != nil && ref.Agent == "claude" {
		pinned = ref.ID
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		_, _ = io.Copy(io.Discard, r)
	}()
	opened := false
	err := chat.Follow(ctx,
		func() (string, error) {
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
		},
		func(f chat.Frame) error {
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
