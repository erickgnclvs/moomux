package ipc

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/chat"
	"github.com/erickgnclvs/moomux/internal/codexserver"
)

const questionAction = "question"

var (
	errQuestionChanged = errors.New("can’t verify this question. Check the latest messages in Chat")
	questionKey        = []byte(rand.Text())
)

// The app can display the choices. It returns only an opaque token for
// the selected option, never a daemon request ID or an answer string.
type chatQuestion struct {
	Header   string       `json:"header"`
	Question string       `json:"question"`
	Options  []chatOption `json:"options"`
}

type chatOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Token       string `json:"token"`
}

// A passive offer authorizes looking up a question on this turn only.
// Restarting the core invalidates all offers and options.
func (p codexPageTarget) questionToken(turn string) string {
	return questionMAC(questionAction, p.sessionID, p.tmuxSession, p.clientPID, p.target, turn)
}

func questionMAC(parts ...any) string {
	mac := hmac.New(sha256.New, questionKey)
	_ = json.NewEncoder(mac).Encode(parts)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Verify the turn seal before joining, then verify the exact request and
// option against the replay. No pending connection or question is cached.
func optionToken(offer, request string, index int) string {
	option := questionMAC("option", request, index)
	return option + "." + questionMAC("answer", offer, option)
}

func validQuestionToken(token, offer string, answer bool) bool {
	if !answer {
		return hmac.Equal([]byte(token), []byte(offer))
	}
	option, seal, ok := strings.Cut(token, ".")
	return ok && len(option) == len(offer) && hmac.Equal([]byte(seal), []byte(questionMAC("answer", offer, option)))
}

func (s *Server) questionTarget(id, thread string) (codexPageTarget, bool) {
	var observed codexPageTarget
	locate := func(peer codexserver.Target, wait string) bool { return peer.Thread == thread && wait == "input" }
	_, err := s.readCodex(Args{ID: id, CheckReply: true}, &observed, chat.CodexRead{}, locate)
	return observed, err == nil && observed.target.Thread == thread && observed.replyToken != ""
}

// Only these two explicit actions can join the live thread. Each must
// verify the foreground client and turn again before it asks for a replay.
func (s *Server) chatQuestion(a Args, answer bool) (any, error) {
	if a.ID == "" || a.Thread == "" || a.Token == "" || len(a.Token) > 128 || a.Choice != "" || a.Text != "" || a.Prompt != "" || a.Key != "" || len(a.Keys) > 0 {
		return nil, errQuestionChanged
	}
	observed, ok := s.questionTarget(a.ID, a.Thread)
	if !ok {
		return nil, errQuestionChanged
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	client, err := codexserver.Open(ctx, observed.target)
	if err != nil {
		return nil, errQuestionChanged
	}
	defer client.Close()
	status, err := client.Status(ctx)
	if err != nil || !status.CanOpenQuestion {
		return nil, errQuestionChanged
	}
	turn, err := client.ActiveTurn(ctx)
	if err != nil {
		return nil, errQuestionChanged
	}
	offer := observed.questionToken(turn)
	verify := func() bool {
		if _, pending := s.codexTurnWrites.Load(observed.turnTarget(turn)); pending {
			return false
		}
		current, ok := s.questionTarget(a.ID, a.Thread)
		return ok && current == observed
	}
	if !validQuestionToken(a.Token, offer, answer) || !verify() {
		return nil, errQuestionChanged
	}
	question, err := client.Question(ctx, turn)
	if err != nil {
		return nil, errQuestionChanged
	}
	fingerprint := question.Fingerprint()
	if !answer {
		if _, sent := s.codexAnswers.Load(fingerprint); sent || !verify() {
			return nil, errQuestionChanged
		}
		card := chatQuestion{Header: question.Header, Question: question.Text}
		for i, opt := range question.Options {
			card.Options = append(card.Options, chatOption{Label: opt.Label, Description: opt.Description, Token: optionToken(offer, fingerprint, i)})
		}
		return card, nil
	}
	for i := range question.Options {
		if hmac.Equal([]byte(a.Token), []byte(optionToken(offer, fingerprint, i))) {
			return s.submitAnswer(ctx, client, question, i, verify)
		}
	}
	return nil, errQuestionChanged
}

func (s *Server) submitAnswer(ctx context.Context, client *codexserver.Client, question codexserver.Question, index int, verify func() bool) (any, error) {
	key := question.Fingerprint()
	if _, pending := s.codexAnswers.LoadOrStore(key, struct{}{}); pending {
		return nil, errQuestionChanged
	}
	err := client.Answer(ctx, question, index, verify)
	if err != nil && !errors.Is(err, codexserver.ErrUncertain) {
		s.codexAnswers.Delete(key)
		return nil, errQuestionChanged
	}
	// A second device may still show this question after the owner answered.
	time.AfterFunc(30*time.Second, func() { s.codexAnswers.Delete(key) })
	if err != nil {
		return Result{Unconfirmed: true}, nil
	}
	// Codex confirms closure without identifying the winning subscriber.
	return struct {
		Resolved bool `json:"resolved"`
	}{true}, nil
}
