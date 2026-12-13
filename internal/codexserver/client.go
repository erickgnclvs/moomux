// Package codexserver submits plain text to an already loaded Codex thread.
// It never starts a server, resumes a thread or changes its permissions.
package codexserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"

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
	conn   *websocket.Conn
	target Target
}

var (
	ErrUnavailable = errors.New("cannot verify this Codex conversation")
	ErrRejected    = errors.New("message declined by Codex")
	ErrUncertain   = errors.New("delivery to Codex unconfirmed")
)

// Connect only to the control socket owned by the same process to which
// the foreground Codex client is connected. A PID file alone is insufficient.
func Open(ctx context.Context, target Target) (*Client, error) {
	home, err := conversation.CodexHome()
	if err != nil || target.PID <= 1 || target.Thread == "" {
		return nil, ErrUnavailable
	}
	address := filepath.Join(home, "app-server-control", "app-server-control.sock")
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "unix", address)
		if err != nil {
			return nil, err
		}
		raw, err := conn.(*net.UnixConn).SyscallConn()
		var pid int
		if err == nil {
			err = raw.Control(func(fd uintptr) { pid, _ = peerPID(int(fd)) })
		}
		if err != nil || pid != target.PID {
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
	if c.call(ctx, 1, "initialize", params, nil) != nil || wsjson.Write(ctx, conn, map[string]string{"method": "initialized"}) != nil {
		c.Close()
		return nil, ErrUnavailable
	}
	return c, nil
}

func (c *Client) Close() { _ = c.conn.CloseNow() }

// Status uses thread/read without history or subscriptions. A transcript
// can exist on disk after the server has unloaded the thread.
func (c *Client) Status(ctx context.Context) (string, error) {
	var result struct {
		Thread struct {
			ID, Path, CWD, Originator string
			Ephemeral                 bool
			Status                    struct{ Type string }
		}
	}
	params := map[string]any{"threadId": c.target.Thread, "includeTurns": false}
	if err := c.call(ctx, 2, "thread/read", params, &result); err != nil {
		return "", ErrUnavailable
	}
	t := result.Thread
	if t.ID != c.target.Thread || t.Originator != "codex-tui" || t.Ephemeral ||
		!sameFile(t.CWD, c.target.CWD) || !sameFile(t.Path, c.target.Rollout) {
		return "", ErrUnavailable
	}
	switch t.Status.Type {
	case "idle", "active":
		return t.Status.Type, nil
	default:
		return "", ErrUnavailable
	}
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

// Start sends exactly one request. Once the write begins, only an explicit
// server refusal proves a failed exchange is safe for the user to retry.
func (c *Client) Start(ctx context.Context, text string) error {
	state, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if state != "idle" {
		return errors.New("wait for Codex to finish")
	}
	var result struct{ Turn struct{ ID string } }
	params := map[string]any{"threadId": c.target.Thread, "input": []map[string]string{{"type": "text", "text": text}}}
	err = c.call(ctx, 3, "turn/start", params, &result)
	if errors.Is(err, ErrRejected) {
		return ErrRejected
	}
	if err != nil || result.Turn.ID == "" {
		return ErrUncertain
	}
	return nil
}

// Codex also emits notifications on a fresh connection. Only a response
// carrying this request's numeric ID can settle it.
func (c *Client) call(ctx context.Context, id int, method string, params, result any) error {
	request := map[string]any{"id": id, "method": method, "params": params}
	if err := wsjson.Write(ctx, c.conn, request); err != nil {
		return err
	}
	for {
		var msg struct {
			ID     int
			Method string
			Result json.RawMessage
			Error  *struct{}
		}
		if err := wsjson.Read(ctx, c.conn, &msg); err != nil {
			return err
		}
		if msg.Method != "" || msg.ID != id {
			continue
		}
		if msg.Error != nil {
			return ErrRejected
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
