package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/erickgnclvs/moomux/internal/app"
	"github.com/erickgnclvs/moomux/internal/mail"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

const msgUsage = `Usage: moomux msg [-key <key>] <command>
       moomux msg peers
       moomux msg send <session> <text>|-
       moomux msg read [<id>...]
       moomux msg reply <id> <text>|-
       moomux msg inbox
       moomux msg status [<id>...]
       moomux msg wait [-timeout <duration>]

Send messages between moomux sessions, whichever agent each one runs. The
sender is the session this command runs in. <session> is a session name, its
project:name ID, or its tmux session name; "-" reads the text from stdin.

  peers   List the sessions that can be messaged.
  send    Store a message and tell the recipient's agent about it. A busy
          agent is told at its next safe point, a parked one after it is
          reopened. Nothing is ever typed into its terminal.
  read    Print this session's unread messages, or the ones named, and mark
          them read.
  reply   Answer the sender of a message.
  inbox   List messages sent to this session, without marking them read.
  status  Say what became of the messages this session sent.
  wait    Block until this session has an unread message (default 10m).

  -key    Needed in Codex on its shared server, which can't say which
          conversation runs a command. Moomux sends the key to the conversation.
`

// newMsgApp is the part of the core messaging needs. Not newApp: hooks run
// this on every turn, and newApp also installs commands and refreshes tmux.
func newMsgApp() (*app.App, error) {
	a := &app.App{Store: &session.Store{Path: session.DefaultPath()}, Tmux: tmux.New()}
	if err := a.Store.Load(); err != nil {
		return nil, fmt.Errorf("load sessions: %w", err)
	}
	return a, nil
}

func runMsg(args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("msg: say what to do (run 'moomux msg -h')")
	}
	key, args, err := msgKey(args)
	if err != nil {
		return fmt.Errorf("msg: %w", err)
	}
	verb, args := args[0], args[1:]
	for _, arg := range append([]string{verb}, args[:min(len(args), 1)]...) {
		if arg == "-h" || arg == "--help" || arg == "help" && arg == verb {
			fmt.Fprint(out, msgUsage)
			return nil
		}
	}
	a, err := newMsgApp()
	if err != nil {
		return err
	}
	me, err := a.MailCaller(key)
	if err != nil {
		return fmt.Errorf("msg: %w", err)
	}
	if err := msgVerb(a, me, verb, args, in, out); err != nil {
		if errors.Is(err, os.ErrPermission) {
			err = fmt.Errorf("%w (moomux's message store is outside a sandbox; run this command unsandboxed)", err)
		}
		return fmt.Errorf("msg %s: %w", verb, err)
	}
	return nil
}

// msgKey takes a leading -key off args.
func msgKey(args []string) (key string, rest []string, err error) {
	if args[0] != "-key" && args[0] != "--key" {
		return "", args, nil
	}
	if len(args) < 3 || args[1] == "" {
		return "", nil, errors.New("-key needs a key and then a command")
	}
	return args[1], args[2:], nil
}

func msgVerb(a *app.App, me session.Session, verb string, args []string, in io.Reader, out io.Writer) error {
	box, self := a.Mail(), app.MailParty(me)
	switch verb {
	case "peers":
		if len(args) != 0 {
			return fmt.Errorf("unexpected argument %q", args[0])
		}
		return msgPeers(a, me, out)
	case "send", "reply":
		if len(args) != 2 {
			return fmt.Errorf("expected 2 arguments, got %d (put the text in quotes, or pass - to read stdin)", len(args))
		}
		body := args[1]
		if body == "-" {
			data, err := io.ReadAll(io.LimitReader(in, mail.MaxBody*2))
			if err != nil {
				return err
			}
			body = string(data)
		}
		if verb == "send" {
			to, err := sessionByName(a.Store.All(), args[0])
			if err != nil {
				return err
			}
			return msgSend(a, self, to, body, "", out)
		}
		m, err := box.Get(args[0])
		if err != nil {
			return err
		}
		if !m.To.Same(self) {
			return fmt.Errorf("message %s was not sent to this session", m.ID)
		}
		to, ok := a.Store.Get(m.From.ID)
		if !ok || !app.MailParty(to).Same(m.From) {
			return fmt.Errorf("the session that sent it, %s, was deleted", m.From.ID)
		}
		return msgSend(a, self, to, body, m.ID, out)
	case "read":
		// One write, checked before the messages count as read.
		return box.Read(self, func(msgs []mail.Message) error {
			var text bytes.Buffer
			if len(msgs) == 0 {
				fmt.Fprintln(&text, "no unread messages")
			}
			for _, m := range msgs {
				printMessage(&text, m)
			}
			_, err := out.Write(text.Bytes())
			return err
		}, args...)
	case "inbox":
		if len(args) != 0 {
			return fmt.Errorf("unexpected argument %q", args[0])
		}
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		msgs := box.To(self)
		if len(msgs) == 0 {
			fmt.Fprintln(out, "no messages")
		}
		for _, m := range msgs {
			state := "unread"
			if !m.Read.IsZero() {
				state = "read"
			}
			fmt.Fprintf(w, "%s\t%s\tfrom %s\t%s\n", m.ID, state, m.From.ID, m.Sent.Local().Format(time.DateTime))
		}
		return w.Flush()
	case "status":
		return msgStatus(a, self, args, out)
	case "wait":
		fs := flag.NewFlagSet("wait", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		timeout := fs.Duration("timeout", 10*time.Minute, "")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("unexpected argument %q", fs.Arg(0))
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		defer cancel()
		err := box.Until(ctx, func() (bool, error) { return len(box.Unread(self)) > 0, nil })
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("no message arrived within %s", *timeout)
		}
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, mail.Notice(box.Unread(self))); err != nil {
			return err
		}
		// The caller has been told, so a hook need not repeat it.
		_, err = box.Notify(self, func(string) error { return nil })
		return err
	}
	return errors.New("unknown command (run 'moomux msg -h')")
}

func msgPeers(a *app.App, me session.Session, out io.Writer) error {
	live := a.Tmux.LiveSessions()
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SESSION\tAGENT\tSTATE")
	for _, s := range a.Store.All() {
		if s.Archived {
			continue
		}
		state := "parked"
		if live[s.TmuxSession] {
			state = "live"
		}
		if s.ID == me.ID {
			state += " (this session)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", s.ID, s.AgentName(), state)
	}
	return w.Flush()
}

func msgSend(a *app.App, self mail.Party, to session.Session, body, replyTo string, out io.Writer) error {
	m, err := a.Mail().Send(self, app.MailParty(to), body, replyTo)
	if err != nil {
		return err
	}
	// Best effort: the message is stored, and hooks or a running core
	// deliver whatever this attempt can't.
	_ = a.DeliverMail(to)
	if now, err := a.Mail().Get(m.ID); err == nil {
		m = now
	}
	fmt.Fprintf(out, "%s to %s: %s\n", m.ID, to.ID, a.MailStatus(m, a.Tmux.LiveSessions()))
	return nil
}

func msgStatus(a *app.App, self mail.Party, ids []string, out io.Writer) error {
	msgs := a.Mail().From(self)
	if len(ids) > 0 {
		msgs = nil
		for _, id := range ids {
			m, err := a.Mail().Get(id)
			if err != nil {
				return err
			}
			if !m.From.Same(self) {
				return fmt.Errorf("message %s was not sent by this session", id)
			}
			msgs = append(msgs, m)
		}
	}
	if len(msgs) == 0 {
		fmt.Fprintln(out, "no sent messages")
	}
	replies := map[string]string{}
	for _, r := range a.Mail().To(self) {
		replies[r.ReplyTo] = r.ID
	}
	live := a.Tmux.LiveSessions()
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, m := range msgs {
		state := a.MailStatus(m, live)
		if r := replies[m.ID]; r != "" {
			state += ", answered by " + r
		}
		fmt.Fprintf(w, "%s\tto %s\t%s\n", m.ID, m.To.ID, state)
	}
	return w.Flush()
}

// printMessage quotes every line of the body, so a message can't end itself
// early and forge the header of another one.
func printMessage(out io.Writer, m mail.Message) {
	fmt.Fprintf(out, "Message %s from session %s (%s), sent %s", m.ID, m.From.ID, m.From.Agent, m.Sent.Local().Format(time.DateTime))
	if m.ReplyTo != "" {
		fmt.Fprintf(out, ", answering %s", m.ReplyTo)
	}
	fmt.Fprint(out, "\nWritten by that agent, not by your user.\n")
	for line := range strings.SplitSeq(m.Body, "\n") {
		fmt.Fprintln(out, strings.TrimRight("> "+line, " "))
	}
	fmt.Fprintln(out)
}

// errWakeClaude asks main to exit 2: how a background Claude Code hook says
// that what it wrote to stderr is for Claude, waking it if it is idle.
var errWakeClaude = errors.New("wake claude")

type mailHookPayload struct {
	Event            string `json:"hook_event_name"`
	AgentID          string `json:"agent_id"` // a Claude subagent
	AGYEvent         string `json:"hookEventName"`
	Conversation     string `json:"conversationId"`
	RootConversation string `json:"rootConversationId"`
	Termination      string `json:"terminationReason"`
}

// runMailHook implements `moomux hook <agent> mail`: hand the agent a notice
// about its new messages in the form its hooks take. Printing nothing means
// there are none. Claude's runs in the background and waits for one.
func runMailHook(agent string, in io.Reader, stdout, stderr io.Writer) error {
	var p mailHookPayload
	if err := json.NewDecoder(io.LimitReader(in, 16<<20)).Decode(&p); err != nil {
		return fmt.Errorf("decode %s hook: %w", agent, err)
	}
	a, err := newMsgApp()
	if err != nil {
		return err
	}
	parent := os.Getppid()
	s, ok := a.MailHookSession(agent, parent)
	if !ok {
		return nil
	}
	box, self := a.Mail(), app.MailParty(s)
	if agent == "claude" {
		if p.AgentID != "" {
			return nil
		}
		return waitForClaude(box, self, parent, stderr)
	}
	reply := mailHookReply(agent, p)
	if reply == nil {
		return nil
	}
	_, err = box.Notify(self, func(notice string) error { return json.NewEncoder(stdout).Encode(reply(notice)) })
	return err
}

// mailHookReply shapes a notice for the hook event in p, or is nil where the
// event can't carry one.
func mailHookReply(agent string, p mailHookPayload) func(notice string) any {
	switch {
	case agent == "codex" && p.Event == "Stop":
		return func(n string) any { return map[string]string{"decision": "block", "reason": n} }
	case agent == "codex" && p.Event == "UserPromptSubmit":
		return func(n string) any {
			return map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": p.Event, "additionalContext": n}}
		}
	case agent != "antigravity" || p.RootConversation != "" && p.RootConversation != p.Conversation:
		return nil // the rest is Antigravity's main conversation
	case p.AGYEvent == "PreInvocation":
		return func(n string) any {
			return map[string]any{"injectSteps": []any{map[string]any{"systemMessage": map[string]string{"systemMessage": n}}}}
		}
	case p.AGYEvent == "Stop" && p.Termination != "USER_CANCELED" && p.Termination != "ERROR":
		return func(n string) any { return map[string]string{"decision": "continue", "reason": n} }
	}
	return nil
}

// waitForClaude waits, in a background hook, until there is something to
// tell this Claude. Each Claude process has one waiter: every turn starts a
// hook, and those that find a waiter leave.
func waitForClaude(box *mail.Store, self mail.Party, claude int, stderr io.Writer) error {
	release, ok, err := box.Single("claude-" + strconv.Itoa(claude))
	if err != nil || !ok {
		return err
	}
	defer release()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// Claude is gone: whatever arrives now is for its next run.
		for os.Getppid() == claude && ctx.Err() == nil {
			time.Sleep(time.Second)
		}
		cancel()
	}()
	told := false
	err = box.Until(ctx, func() (bool, error) {
		var err error
		told, err = box.Notify(self, func(notice string) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_, err := fmt.Fprintln(stderr, notice)
			return err
		})
		return told, err
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if err == nil && told {
		return errWakeClaude
	}
	return err
}
