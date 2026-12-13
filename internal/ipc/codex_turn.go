package ipc

import (
	"context"
	"errors"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/codexserver"
)

const (
	stopAction  = "stop"
	steerAction = "steer"
)

var errCodexTurnChanged = errors.New("can’t verify this Codex turn. Check the latest messages in Chat")

type codexTurnTarget struct {
	daemonPID    int
	thread, turn string
}

func (observed codexPageTarget) turnToken(action, turn string) string {
	return codexToken(action, observed.sessionID, observed.tmuxSession, observed.clientPID, observed.target, turn)
}

func (observed codexPageTarget) turnTarget(turn string) codexTurnTarget {
	return codexTurnTarget{daemonPID: observed.target.PID, thread: observed.target.Thread, turn: turn}
}

// Both writes target a specific active turn. Only Stop is available over
// a question or approval. Neither action can start a replacement turn.
func (s *Server) writeChatTurn(a Args, action string) (Result, error) {
	if a.Choice != "" || a.Thread == "" || a.Token == "" ||
		action == steerAction && !validCodexPrompt(a.Prompt) {
		return Result{}, errors.New("invalid Codex turn action")
	}
	read := Args{ID: a.ID, CheckReply: true}
	var observed codexPageTarget
	// Locate the peer first. Its live status must also match the pane.
	var requiredWait string
	locate := func(target codexserver.Target, reason string) bool {
		requiredWait = reason
		return action == stopAction && target.Thread == a.Thread
	}
	if _, err := s.readCodex(read, &observed, chat.CodexRead{}, locate); err != nil || observed.target.Thread != a.Thread {
		return Result{}, errCodexTurnChanged
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	client, err := codexserver.Open(ctx, observed.target)
	if err != nil {
		return Result{}, err
	}
	defer client.Close()
	var reserved codexTurnTarget
	var followUp string
	verify := func(turn string, status codexserver.ThreadStatus) error {
		if observed.turnToken(action, turn) != a.Token || requiredWait != "" && !status.HasWait(requiredWait) {
			return errCodexTurnChanged
		}
		key := observed.turnTarget(turn)
		if _, pending := s.codexTurnWrites.LoadOrStore(key, struct{}{}); pending {
			return errors.New("another action is pending on this turn")
		}
		reserved = key
		if action == steerAction {
			// A turn accepts several messages. Suppress only identical text,
			// even if two clients are looking at the turn in different panes.
			hash := codexToken(steerAction, key.daemonPID, key.thread, key.turn, a.Prompt)
			if _, pending := s.codexSends.LoadOrStore(hash, struct{}{}); pending {
				return errors.New("this follow-up was already sent. Check the conversation")
			}
			followUp = hash
		}
		// Recheck the pane after verifying the turn and just before the write.
		var current codexPageTarget
		confirmWait := func(target codexserver.Target, reason string) bool {
			return action == stopAction && target == observed.target && status.HasWait(reason)
		}
		if _, err := s.readCodex(read, &current, chat.CodexRead{}, confirmWait); err != nil || current.turnToken(action, turn) != a.Token {
			return errCodexTurnChanged
		}
		return nil
	}
	switch action {
	case steerAction:
		err = client.Steer(ctx, a.Prompt, verify)
	case stopAction:
		err = client.Interrupt(ctx, verify)
	default:
		return Result{}, errCodexTurnChanged
	}
	uncertain := errors.Is(err, codexserver.ErrUncertain)
	if followUp != "" {
		s.finishCodexSend(followUp, err == nil || uncertain)
	}
	if reserved.daemonPID != 0 {
		if action == stopAction && (err == nil || uncertain) {
			// The server's active status may lag behind the acknowledgement.
			time.AfterFunc(30*time.Second, func() { s.codexTurnWrites.Delete(reserved) })
		} else {
			s.codexTurnWrites.Delete(reserved)
		}
	}
	if errors.Is(err, codexserver.ErrUnavailable) {
		return Result{}, errCodexTurnChanged
	}
	if err != nil && !uncertain {
		return Result{}, err
	}
	return Result{OK: !uncertain, Unconfirmed: uncertain}, nil
}
