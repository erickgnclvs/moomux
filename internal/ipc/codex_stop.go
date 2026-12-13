package ipc

import (
	"context"
	"errors"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/codexserver"
)

const stopAction = "stop"

var errCodexTurnChanged = errors.New("can’t verify this Codex turn. Refresh the conversation before stopping it")
var errCodexStopPending = errors.New("a Stop action is already pending")

type codexStopTarget struct {
	daemonPID    int
	thread, turn string
}

func (observed codexPageTarget) stopToken(turn string) string {
	return codexToken(stopAction, observed.sessionID, observed.tmuxSession, observed.clientPID, observed.target, turn)
}

func (observed codexPageTarget) stopTarget(turn string) codexStopTarget {
	return codexStopTarget{daemonPID: observed.target.PID, thread: observed.target.Thread, turn: turn}
}

func (s *Server) stopChatTurn(a Args) (Result, error) {
	if a.Choice != "" || a.Thread == "" || a.Token == "" {
		return Result{}, errors.New("invalid Stop action")
	}
	read := Args{ID: a.ID, CheckReply: true}
	var observed codexPageTarget
	if _, err := s.readCodex(read, &observed, chat.CodexRead{}); err != nil || observed.target.Thread != a.Thread {
		return Result{}, errCodexTurnChanged
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	client, err := codexserver.Open(ctx, observed.target)
	if err != nil {
		return Result{}, err
	}
	defer client.Close()
	var reserved codexStopTarget
	err = client.Interrupt(ctx, func(turn string) error {
		if observed.stopToken(turn) != a.Token {
			return errCodexTurnChanged
		}
		key := observed.stopTarget(turn)
		if _, pending := s.codexStops.LoadOrStore(key, struct{}{}); pending {
			return errCodexStopPending
		}
		reserved = key
		// Recheck the pane after verifying the turn and just before the write.
		var current codexPageTarget
		if _, err := s.readCodex(read, &current, chat.CodexRead{}); err != nil || current.stopToken(turn) != a.Token {
			return errCodexTurnChanged
		}
		return nil
	})
	uncertain := errors.Is(err, codexserver.ErrUncertain)
	if reserved.daemonPID != 0 {
		if err == nil || uncertain {
			// The server's active status may lag behind the acknowledgement.
			time.AfterFunc(30*time.Second, func() { s.codexStops.Delete(reserved) })
		} else {
			s.codexStops.Delete(reserved)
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
