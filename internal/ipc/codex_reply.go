package ipc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/codexserver"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

type codexPageTarget struct {
	target      codexserver.Target
	replyToken  string
	sessionID   string
	tmuxSession string
	clientPID   string
}

// A picker choice grants read access only. The core must verify the displayed
// thread independently on the pane's own connected server before mutating it.
func codexThreadTarget(sess session.Session, pane tmux.CodexPane, thread string) codexserver.Target {
	if pane.ClientPID == "" || pane.DaemonPID <= 1 || thread == "" {
		return codexserver.Target{}
	}
	for _, file := range pane.Daemon {
		if conversation.CodexRolloutID(file) == thread {
			return codexserver.Target{PID: pane.DaemonPID, Thread: thread, CWD: sess.WorktreePath, Rollout: file}
		}
	}
	return codexserver.Target{}
}

func targetForCodexPage(sess session.Session, pane tmux.CodexPane, page chat.CodexPage) codexPageTarget {
	target := codexThreadTarget(sess, pane, page.Thread)
	if target.Thread == "" || len(page.Items) == 0 {
		return codexPageTarget{}
	}
	// A new job, even in the same pane, or a newer message invalidates
	// the draft's destination. Never put local paths in the wire token.
	last := page.Items[len(page.Items)-1]
	token := codexToken(sess.ID, sess.TmuxSession, pane.ClientPID, target, last.ID, last.Role, last.Text)
	return codexPageTarget{target: target, replyToken: token, sessionID: sess.ID, tmuxSession: sess.TmuxSession, clientPID: pane.ClientPID}
}

func codexToken(parts ...any) string {
	revision, _ := json.Marshal(parts)
	sum := sha256.Sum256(revision)
	return hex.EncodeToString(sum[:])
}

type codexChecks struct {
	stop, question, steer bool
}

func codexTurnStatus(target codexserver.Target, requiredWait string, checks codexChecks) (codexserver.ThreadStatus, string, bool) {
	// A slow, incompatible or absent control socket must not prevent reading.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	client, err := codexserver.Open(ctx, target)
	if err != nil {
		return codexserver.ThreadStatus{}, "", false
	}
	defer client.Close()
	status, err := client.Status(ctx)
	if err != nil || requiredWait != "" && !status.HasWait(requiredWait) {
		return codexserver.ThreadStatus{}, "", false
	}
	var turn string
	if status.Active && (checks.stop || checks.question && status.CanOpenQuestion || checks.steer && status.CanSteer) {
		turn, _ = client.ActiveTurn(ctx)
	}
	return status, turn, true
}

func (s *Server) codexMessages(a Args) (chat.CodexPage, error) {
	page, err := s.checkedCodexPage(a)
	page.AddWork() // last: tokens name the newest message, not a step
	if err == nil && a.Work {
		page.Revise(a.Revision)
	}
	return page, err
}

func (s *Server) checkedCodexPage(a Args) (chat.CodexPage, error) {
	var observed codexPageTarget
	var status codexserver.ThreadStatus
	var turn string
	var verified bool
	checks := codexChecks{
		stop:     slices.Contains(a.CheckActions, stopAction),
		question: slices.Contains(a.CheckActions, questionAction),
		steer:    slices.Contains(a.CheckActions, steerAction),
	}
	// A prompt covering the input box needs the live status before we
	// display the page. Reuse that check for the draft and Stop.
	verify := func(target codexserver.Target, requiredWait string) bool {
		status, turn, verified = codexTurnStatus(target, requiredWait, checks)
		return verified
	}
	page, err := s.readCodex(a, &observed, chat.CodexRead{SessionID: a.ID, Work: a.Work}, verify)
	if err != nil || observed.replyToken == "" {
		return page, err
	}
	if !verified && !verify(observed.target, "") {
		return page, nil
	}
	if _, pending := s.codexSends.Load(observed.replyToken); pending || status.Active {
		page.ReplyBusy = true
		page.WaitingFor = status.WaitReason()
	} else {
		page.ReplyToken = observed.replyToken
	}
	if turn != "" {
		if _, pending := s.codexTurnWrites.Load(observed.turnTarget(turn)); !pending {
			page.Actions = make(map[string]chat.TurnAction)
			if checks.stop {
				page.Actions[stopAction] = chat.TurnAction{Token: observed.turnToken(stopAction, turn)}
			}
			if checks.steer && status.CanSteer {
				page.Actions[steerAction] = chat.TurnAction{Token: observed.turnToken(steerAction, turn)}
			}
			if checks.question && status.CanOpenQuestion {
				page.Actions[questionAction] = chat.TurnAction{Token: observed.questionToken(turn)}
			}
		}
	}
	return page, nil
}

var errCodexChanged = errors.New("can’t verify this Codex conversation. Check the latest messages before sending again")

func (s *Server) checkCodexReply(a Args) (codexserver.Target, error) {
	var observed codexPageTarget
	_, err := s.readCodex(Args{ID: a.ID, CheckReply: true}, &observed, chat.CodexRead{}, nil)
	if err != nil || observed.replyToken == "" || observed.replyToken != a.Token || observed.target.Thread != a.Thread {
		return codexserver.Target{}, errCodexChanged
	}
	return observed.target, nil
}

func validCodexPrompt(prompt string) bool {
	return strings.TrimSpace(prompt) != "" && !strings.ContainsRune(prompt, 0)
}

// The transcript can lag the receipt. Suppress another copy through that
// gap, including when delivery is uncertain.
func (s *Server) finishCodexSend(key string, written bool) {
	if written {
		time.AfterFunc(30*time.Second, func() { s.codexSends.Delete(key) })
	} else {
		s.codexSends.Delete(key)
	}
}

func (s *Server) sendCodexReply(a Args) (Result, error) {
	if a.Choice != "" || a.Thread == "" || a.Token == "" || !validCodexPrompt(a.Prompt) {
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
	defer func() { s.finishCodexSend(token, written) }()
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
