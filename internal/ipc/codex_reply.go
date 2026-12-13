package ipc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/codexserver"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

type codexReply struct {
	target codexserver.Target
	token  string
}

// A picker choice grants read access only. For replies, the core must find
// the displayed thread independently on the pane's own connected server.
func replyForPage(sess session.Session, pane tmux.CodexPane, page chat.CodexPage) codexReply {
	if pane.ClientPID == "" || pane.DaemonPID <= 1 || page.Thread == "" || len(page.Items) == 0 {
		return codexReply{}
	}
	for _, file := range pane.Daemon {
		if conversation.CodexRolloutID(file) != page.Thread {
			continue
		}
		target := codexserver.Target{PID: pane.DaemonPID, Thread: page.Thread, CWD: sess.WorktreePath, Rollout: file}
		// A new job, even in the same pane, or a newer message invalidates
		// the draft's destination. Never put local paths in the wire token.
		last := page.Items[len(page.Items)-1]
		revision, _ := json.Marshal([]any{sess.ID, sess.TmuxSession, pane.ClientPID, target, last.ID, last.Role, last.Text})
		sum := sha256.Sum256(revision)
		return codexReply{target, hex.EncodeToString(sum[:])}
	}
	return codexReply{}
}

func (s *Server) codexMessages(a Args) (chat.CodexPage, error) {
	var reply codexReply
	page, err := s.readCodex(a, &reply)
	if err != nil || reply.token == "" {
		return page, err
	}
	// A slow, incompatible or absent control socket must not prevent reading.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	client, err := codexserver.Open(ctx, reply.target)
	if err != nil {
		return page, nil
	}
	defer client.Close()
	state, err := client.Status(ctx)
	if err != nil {
		return page, nil
	}
	if _, pending := s.codexSends.Load(reply.token); pending || state == "active" {
		page.ReplyBusy = true
	} else {
		page.ReplyToken = reply.token
	}
	return page, nil
}

var errCodexChanged = errors.New("can’t verify this Codex conversation. Check the latest messages before sending again")

func (s *Server) checkCodexReply(a Args) (codexserver.Target, error) {
	var reply codexReply
	_, err := s.readCodex(Args{ID: a.ID, CheckReply: true}, &reply)
	if err != nil || reply.token == "" || reply.token != a.Token || reply.target.Thread != a.Thread {
		return codexserver.Target{}, errCodexChanged
	}
	return reply.target, nil
}

func (s *Server) sendCodexReply(a Args) (Result, error) {
	if a.Choice != "" || a.Thread == "" || a.Token == "" || strings.TrimSpace(a.Prompt) == "" || strings.ContainsRune(a.Prompt, 0) {
		return Result{}, errors.New("invalid Codex reply")
	}
	target, err := s.checkCodexReply(a)
	if err != nil {
		return Result{}, err
	}
	token := a.Token
	if _, pending := s.codexSends.LoadOrStore(token, struct{}{}); pending {
		return Result{}, errors.New("a reply is already pending")
	}
	written := false
	defer func() {
		// Acknowledgement and the rollout update can arrive in either order.
		// Suppress a repeated send of the same revision through that gap.
		if written {
			time.AfterFunc(30*time.Second, func() { s.codexSends.Delete(token) })
		} else {
			s.codexSends.Delete(token)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	client, err := codexserver.Open(ctx, target)
	if err != nil {
		return Result{}, err
	}
	defer client.Close()
	if _, err = s.checkCodexReply(a); err != nil {
		return Result{}, err
	}
	err = client.Start(ctx, a.Prompt)
	if errors.Is(err, codexserver.ErrUncertain) {
		written = true
		return Result{Unconfirmed: true}, nil
	}
	if err != nil {
		return Result{}, err
	}
	written = true
	return Result{OK: true}, nil
}
