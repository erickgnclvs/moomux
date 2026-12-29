package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/erickgnclvs/moomux/internal/codexhook"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

type hookPayload struct {
	CWD string `json:"cwd"`
}

// runHook implements `moomux hook <agent> set|clear`, invoked by the hooks
// an agent's package (internal/codexhook) installs into the agent's config.
// The agent segment lets each backend define its own payload shape and
// marker mechanism without the others — or main.go's dispatch — needing to
// change.
func runHook(args []string) error {
	if len(args) == 2 && args[1] == "bind" && (args[0] == "codex" || args[0] == "antigravity") {
		return bindConversationHook(args[0], os.Stdin)
	}
	if len(args) == 2 && args[1] == "mail" && (args[0] == "claude" || args[0] == "codex" || args[0] == "antigravity") {
		return runMailHook(args[0], os.Stdin, os.Stdout, os.Stderr)
	}
	if (len(args) == 3 || len(args) == 4) && args[0] == "opencode" && args[1] == "launch-model" {
		var agent string
		if len(args) == 4 {
			agent = args[3]
		}
		return launchOpenCodeModel(args[2], agent)
	}
	if len(args) == 4 && tmux.ReportsTerminalState(args[0]) && args[1] == "terminal" {
		return tmux.ReportTerminalState(os.Stdin, args[0], args[2], args[3])
	}
	if len(args) != 2 || (args[1] != "set" && args[1] != "clear") {
		return fmt.Errorf("usage: moomux hook <agent> set|clear")
	}
	agent, action := args[0], args[1]
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	switch agent {
	case "claude":
		// moomux no longer installs Claude hooks (see claudehook.RemoveHooks),
		// but a session started before the upgrade keeps calling the ones it
		// loaded until it restarts. Succeed quietly rather than show it a hook
		// error on every tool call.
		return nil
	case "codex":
		return handleCodexHook(action, os.Stdin, home)
	default:
		return fmt.Errorf("unsupported agent %q", agent)
	}
}

func bindConversationHook(agent string, input io.Reader) error {
	storePath, id, generation := os.Getenv("MOOMUX_FRESH_STORE"), os.Getenv("MOOMUX_FRESH_ID"), os.Getenv("MOOMUX_FRESH_GENERATION")
	if storePath == "" || id == "" || generation == "" {
		return nil // An ordinary agent outside a moomux fresh launch.
	}
	var payload struct {
		SessionID      string   `json:"session_id"`
		CWD            string   `json:"cwd"`
		ConversationID string   `json:"conversationId"`
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if err := json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&payload); err != nil {
		return fmt.Errorf("decode conversation hook: %w", err)
	}
	identity, paths := payload.SessionID, []string{payload.CWD}
	if agent == "antigravity" {
		identity, paths = payload.ConversationID, payload.WorkspacePaths
		if payload.CWD != "" {
			paths = append(paths, payload.CWD)
		}
	}
	store := &session.Store{Path: storePath}
	return store.BindConversation(id, agent, generation, identity, paths)
}

func readHookPayload(stdin io.Reader) (hookPayload, error) {
	var p hookPayload
	data, err := io.ReadAll(stdin)
	if err != nil {
		return p, fmt.Errorf("read hook payload: %w", err)
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("parse hook payload: %w", err)
	}
	return p, nil
}

// handleCodexHook records or clears a Codex session's needs-input marker.
// The marker is keyed by cwd (see codexhook.markerPath), so only cwd is
// required here.
func handleCodexHook(action string, stdin io.Reader, home string) error {
	p, err := readHookPayload(stdin)
	if err != nil {
		return err
	}
	if p.CWD == "" {
		return fmt.Errorf("hook payload missing cwd")
	}
	if action == "set" {
		return codexhook.SetNeedsInput(home, p.CWD)
	}
	return codexhook.Clear(home, p.CWD)
}
