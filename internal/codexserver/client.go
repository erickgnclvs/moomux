// Package codexserver controls an already loaded Codex thread.
// It never starts a server or changes thread permissions.
package codexserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

// Target comes from the live pane and its verified rollout, never a client path.
type Target struct {
	PID                  int
	Thread, CWD, Rollout string
}

type Client struct {
	conn               *websocket.Conn
	target             Target
	requestID          uint64
	targetedInterrupt  bool
	steeringSupported  bool
	deliverySupported  bool
	questionsSupported bool
	question           *questionJoin
}

var (
	ErrUnavailable = errors.New("cannot verify this Codex conversation")
	ErrRejected    = errors.New("request declined by Codex")
	ErrUncertain   = errors.New("delivery to Codex unconfirmed")
)

const steerMethod = "turn/steer"

type rpcError int

func (rpcError) Error() string { return ErrRejected.Error() }
func (rpcError) Unwrap() error { return ErrRejected }

// dialServer connects to Codex's control socket and says which process owns it.
func dialServer(ctx context.Context) (net.Conn, int, error) {
	home, err := conversation.CodexHome()
	if err != nil {
		return nil, 0, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(home, "app-server-control", "app-server-control.sock"))
	if err != nil {
		return nil, 0, err
	}
	raw, err := conn.(*net.UnixConn).SyscallConn()
	var pid int
	if err == nil {
		var peerErr error
		err = errors.Join(raw.Control(func(fd uintptr) { pid, peerErr = peerPID(int(fd)) }), peerErr)
	}
	if err != nil {
		conn.Close()
		return nil, 0, err
	}
	return conn, pid, nil
}

// ServerPID is the process of Codex's shared server, or 0 if none answers.
func ServerPID(ctx context.Context) int {
	conn, pid, err := dialServer(ctx)
	if err != nil {
		return 0
	}
	conn.Close()
	return pid
}

// Connect only to the control socket owned by the same process to which
// the foreground Codex client is connected. A PID file alone is insufficient.
func Open(ctx context.Context, target Target) (*Client, error) {
	if target.PID <= 1 || target.Thread == "" {
		return nil, ErrUnavailable
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, pid, err := dialServer(ctx)
		if err != nil {
			return nil, err
		}
		if pid != target.PID {
			conn.Close()
			return nil, ErrUnavailable
		}
		return conn, nil
	}}
	httpClient := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, _, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		return nil, ErrUnavailable
	}
	conn.SetReadLimit(1 << 20)
	c := &Client{conn: conn, target: target}
	params := map[string]any{"clientInfo": map[string]string{"name": "moomux", "title": "Moomux", "version": "1"}}
	var initialized json.RawMessage
	if c.call(ctx, "initialize", params, &initialized) != nil || wsjson.Write(ctx, conn, map[string]string{"method": "initialized"}) != nil {
		c.Close()
		return nil, ErrUnavailable
	}
	var identity struct{ UserAgent string }
	if json.Unmarshal(initialized, &identity) == nil {
		c.targetedInterrupt = supportsTargetedInterrupt(identity.UserAgent)
		c.steeringSupported = supportsTurnSteering(identity.UserAgent)
		c.deliverySupported = supportsDelivery(identity.UserAgent)
		c.questionsSupported = supportsQuestions(identity.UserAgent)
	}
	return c, nil
}

// Codex 0.171.0 added a runtime turn ID check. The older listener-only
// check could accept a stale ID while a different turn was starting.
func supportsTargetedInterrupt(userAgent string) bool {
	version, ok := stableVersion(userAgent)
	return ok && (version[0] > 0 || version[1] >= 171)
}

// Codex 0.177.4 supports targeted steering from an initialized connection
// to the local daemon without joining the thread.
func supportsTurnSteering(userAgent string) bool {
	version, ok := stableVersion(userAgent)
	return ok && (version[0] > 0 || version[1] > 177 || version[1] == 177 && version[2] >= 4)
}

// Codex 0.180.0 is the first release checked to take a tool's output as a
// turn of its own. An older one might start a turn on nothing.
func supportsDelivery(userAgent string) bool {
	version, ok := stableVersion(userAgent)
	return ok && (version[0] > 0 || version[1] >= 180)
}

func stableVersion(userAgent string) ([3]uint64, bool) {
	var version [3]uint64
	product, _, _ := strings.Cut(userAgent, " (")
	slash := strings.LastIndexByte(product, '/')
	if slash <= 0 {
		return version, false
	}
	parts := strings.Split(product[slash+1:], ".")
	if len(parts) != 3 {
		return version, false
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return version, false
		}
		version[i] = value
	}
	return version, true
}

func (c *Client) Close() { _ = c.conn.CloseNow() }

// ThreadStatus describes a verified, loaded Codex thread.
type ThreadStatus struct {
	Active                            bool
	CanSteer                          bool
	CanOpenQuestion                   bool
	waitingOnInput, waitingOnApproval bool
}

// HasWait matches the prompt shown in the pane. Both flags can be set.
func (s ThreadStatus) HasWait(reason string) bool {
	return reason == "input" && s.waitingOnInput || reason == "approval" && s.waitingOnApproval
}

// WaitReason picks a single hint for display, independent of flag order.
func (s ThreadStatus) WaitReason() string {
	switch {
	case s.waitingOnInput:
		return "input"
	case s.waitingOnApproval:
		return "approval"
	}
	return ""
}

// Status uses thread/read without history or subscriptions. A transcript
// can exist on disk after the server has unloaded the thread.
func (c *Client) Status(ctx context.Context) (ThreadStatus, error) {
	t, err := c.readThread(ctx)
	if err != nil {
		return ThreadStatus{}, err
	}
	switch t.Status.Type {
	case "idle":
		return ThreadStatus{}, nil
	case "active":
		status := activeStatus(t.Status.ActiveFlags, c.steeringSupported)
		// Optional flags can inform the UI. Only an unambiguous input
		// wait on a supported server permits an explicit question lookup.
		status.CanOpenQuestion = c.SupportsQuestions() && inputOnly(t.Status)
		return status, nil
	default:
		return ThreadStatus{}, ErrUnavailable
	}
}

func (c *Client) readThread(ctx context.Context) (serverThread, error) {
	var result struct{ Thread serverThread }
	params := map[string]any{"threadId": c.target.Thread, "includeTurns": false}
	if err := c.call(ctx, "thread/read", params, &result); err != nil || !c.matchesThread(result.Thread) {
		return serverThread{}, ErrUnavailable
	}
	return result.Thread, nil
}

type serverThread struct {
	ID, Path, CWD, Originator string
	Ephemeral                 bool
	Status                    serverThreadStatus
}

type serverThreadStatus struct {
	Type        string
	ActiveFlags json.RawMessage
}

func (c *Client) matchesThread(t serverThread) bool {
	return t.ID == c.target.Thread && t.Originator == "codex-tui" && !t.Ephemeral &&
		sameFile(t.CWD, c.target.CWD) && sameFile(t.Path, c.target.Rollout)
}

// Flags are optional. An unfamiliar shape or flag leaves the thread status usable.
func activeStatus(raw json.RawMessage, steeringSupported bool) ThreadStatus {
	status := ThreadStatus{Active: true}
	var flags []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &flags) != nil {
		return status
	}
	// A missing or null array leaves the wait status unknown.
	status.CanSteer = steeringSupported && flags != nil && len(flags) == 0
	for _, value := range flags {
		var flag string
		if json.Unmarshal(value, &flag) != nil {
			continue
		}
		switch flag {
		case "waitingOnUserInput":
			status.waitingOnInput = true
		case "waitingOnApproval":
			status.waitingOnApproval = true
		}
	}
	return status
}

func sameFile(actual, expected string) bool {
	if !filepath.IsAbs(actual) || !filepath.IsAbs(expected) {
		return false
	}
	a, err := os.Stat(actual)
	if err != nil {
		return false
	}
	b, err := os.Stat(expected)
	return err == nil && os.SameFile(a, b)
}

// ActiveTurn reads the newest turn's identity after Status has verified the
// thread and reported it active. Missing live history grants no turn action.
func (c *Client) ActiveTurn(ctx context.Context) (string, error) {
	if !c.targetedInterrupt {
		return "", ErrUnavailable
	}
	var result struct {
		Data []struct{ ID, Status string }
	}
	params := map[string]any{"threadId": c.target.Thread, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"}
	if err := c.call(ctx, "thread/turns/list", params, &result); err != nil || len(result.Data) != 1 {
		return "", ErrUnavailable
	}
	turn := result.Data[0]
	if turn.Status != "inProgress" || strings.TrimSpace(turn.ID) == "" {
		return "", ErrUnavailable
	}
	return turn.ID, nil
}

// Interrupt reads the current turn and sends exactly one request for that ID
// after verify confirms it matches the caller's original target.
func (c *Client) Interrupt(ctx context.Context, verify func(turnID string, status ThreadStatus) error) error {
	if !c.targetedInterrupt || verify == nil {
		return ErrUnavailable
	}
	status, err := c.Status(ctx)
	if err != nil || !status.Active {
		return ErrUnavailable
	}
	turnID, err := c.ActiveTurn(ctx)
	if err != nil {
		return ErrUnavailable
	}
	if err := verify(turnID, status); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	params := map[string]string{"threadId": c.target.Thread, "turnId": turnID}
	var receipt struct{}
	err = c.call(ctx, "turn/interrupt", params, &receipt)
	if declinedTurnAction(err) {
		return ErrRejected
	}
	if err != nil {
		return ErrUncertain
	}
	return nil
}

// An internal error can follow admission of a turn action.
func declinedTurnAction(err error) bool {
	var refused rpcError
	if !errors.As(err, &refused) {
		return false
	}
	switch refused {
	case -32600, -32601, -32602: // Invalid request, unknown method, invalid params.
		return true
	}
	return false
}

// Steer sends one message to the verified active turn. Its receipt confirms
// admission. The message can appear in the transcript later.
func (c *Client) Steer(ctx context.Context, prompt string, verify func(turnID string, status ThreadStatus) error) error {
	if !c.steeringSupported || verify == nil {
		return ErrUnavailable
	}
	status, err := c.Status(ctx)
	if err != nil || !status.CanSteer {
		return ErrUnavailable
	}
	turnID, err := c.ActiveTurn(ctx)
	if err != nil {
		return ErrUnavailable
	}
	if err := verify(turnID, status); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	params := map[string]any{
		"threadId": c.target.Thread, "expectedTurnId": turnID,
		"input": []map[string]string{{"type": "text", "text": prompt}},
	}
	var receipt json.RawMessage
	err = c.call(ctx, steerMethod, params, &receipt)
	if declinedTurnAction(err) {
		return ErrRejected
	}
	fields := uniqueFields(receipt)
	if err != nil || !exactFieldNames(fields, "turnId") || readString(fields["turnId"]) != turnID {
		return ErrUncertain
	}
	return nil
}

// Start sends exactly one request. Once the write begins, only an explicit
// server refusal proves a failed exchange is safe for the user to retry.
func (c *Client) Start(ctx context.Context, text string) error {
	status, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if status.Active {
		return errors.New("wait for Codex to finish")
	}
	var result struct{ Turn struct{ ID string } }
	params := map[string]any{"threadId": c.target.Thread, "input": []map[string]string{{"type": "text", "text": text}}}
	err = c.call(ctx, "turn/start", params, &result)
	if errors.Is(err, ErrRejected) {
		return ErrRejected
	}
	if err != nil || result.Turn.ID == "" {
		return ErrUncertain
	}
	return nil
}

// Deliver hands text to the verified thread as the output of a tool called
// name, not as user input: Codex shows it as an ordinary tool result rather
// than a prompt, and gives it no user authority. An idle thread starts a
// turn; a running one takes the text into its current turn. The input box is
// not involved.
func (c *Client) Deliver(ctx context.Context, name, text string) error {
	if !c.deliverySupported {
		return ErrUnavailable
	}
	status, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if status.waitingOnInput || status.waitingOnApproval {
		return ErrUnavailable // the user is answering a prompt; try later
	}
	var result struct{ Turn struct{ ID string } }
	params := map[string]any{
		"threadId": c.target.Thread, "input": []any{},
		"toolOutput": map[string]any{"name": name, "namespace": nil, "output": text, "kind": "toolResult"},
	}
	err = c.call(ctx, "turn/start", params, &result)
	if declinedTurnAction(err) {
		return ErrRejected
	}
	if err != nil || result.Turn.ID == "" {
		return ErrUncertain
	}
	return nil
}

// Requests on this connection are sequential, with a fresh ID for each call.
// Codex also emits notifications and server requests, which may have string IDs.
func (c *Client) call(ctx context.Context, method string, params, result any) error {
	c.requestID++
	id := strconv.FormatUint(c.requestID, 10)
	request := map[string]any{"id": c.requestID, "method": method, "params": params}
	if err := wsjson.Write(ctx, c.conn, request); err != nil {
		return err
	}
	for {
		msg, err := c.read(ctx)
		if err != nil {
			return err
		}
		if string(msg.ID) != id {
			continue
		}
		if len(msg.Method) != 0 {
			// Reverse requests can use the same numeric ID. A message
			// that also carries an outcome cannot confirm this write.
			if method == steerMethod && (len(msg.Result) != 0 || len(msg.Error) != 0) {
				return ErrUnavailable
			}
			continue
		}
		if method == steerMethod && !validSteerReply(msg) {
			return ErrUnavailable
		}
		if len(msg.Error) != 0 && string(msg.Error) != "null" {
			var refusal struct {
				Code    *int
				Message *string
			}
			if len(msg.Result) != 0 || json.Unmarshal(msg.Error, &refusal) != nil || refusal.Code == nil || refusal.Message == nil {
				return ErrUnavailable
			}
			return rpcError(*refusal.Code)
		}
		if len(msg.Result) == 0 || string(msg.Result) == "null" {
			return ErrUnavailable
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(msg.Result, result)
	}
}

func validSteerReply(msg rpcMessage) bool {
	if !exactFieldNames(uniqueFields(msg.raw), "jsonrpc", "id", "method", "params", "result", "error") {
		return false
	}
	return len(msg.Error) == 0 || len(msg.Result) == 0 &&
		exactFieldNames(uniqueFields(msg.Error), "code", "message", "data")
}

// The decoder accepts case-insensitive struct fields. A receipt must use
// the exact protocol spelling for the fields we interpret.
func exactFieldNames(fields map[string]json.RawMessage, names ...string) bool {
	if fields == nil {
		return false
	}
	for field := range fields {
		for _, name := range names {
			if field != name && strings.EqualFold(field, name) {
				return false
			}
		}
	}
	return true
}

type rpcMessage struct {
	ID     json.RawMessage
	Method json.RawMessage
	Params json.RawMessage
	Result json.RawMessage
	Error  json.RawMessage
	raw    json.RawMessage
}

func (c *Client) read(ctx context.Context) (rpcMessage, error) {
	var msg rpcMessage
	if err := wsjson.Read(ctx, c.conn, &msg.raw); err != nil {
		return msg, err
	}
	if err := json.Unmarshal(msg.raw, &msg); err != nil {
		if c.question != nil {
			return msg, ErrUnavailable
		}
		return msg, err
	}
	if c.question != nil && len(msg.Method) > 0 {
		c.observeQuestion(msg)
	}
	return msg, nil
}
