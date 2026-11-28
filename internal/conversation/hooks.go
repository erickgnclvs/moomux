package conversation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
)

// CaptureCommand is inert outside a launch carrying moomux's process-local
// binding. Resolve the exact launching core, not an older moomux on PATH.
func CaptureCommand(agent string) string {
	return `if [ -n "$MOOMUX_FRESH_EXE" ]; then "$MOOMUX_FRESH_EXE" hook ` + agent + ` bind; fi`
}

// EnsureCaptureHook installs a stable native hook without changing hook trust.
// A generation is passed in the agent's environment, never global hook config.
func EnsureCaptureHook(agent, home string) (bool, error) {
	var path string
	switch agent {
	case "codex":
		root := os.Getenv("CODEX_HOME")
		if root == "" {
			root = filepath.Join(home, ".codex")
		}
		path = filepath.Join(root, "hooks.json")
	case "antigravity":
		path = filepath.Join(home, ".gemini", "config", "hooks.json")
	default:
		return false, nil
	}
	unlock, err := atomicfile.Lock(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	root := map[string]json.RawMessage{}
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &root); err != nil || root == nil {
			return false, fmt.Errorf("invalid capture hook configuration in %s", path)
		}
	}
	handler := map[string]any{"type": "command", "command": CaptureCommand(agent), "timeout": 10}
	if agent == "codex" {
		hooks := map[string]json.RawMessage{}
		if raw, exists := root["hooks"]; exists {
			if err := json.Unmarshal(raw, &hooks); err != nil || hooks == nil {
				return false, fmt.Errorf("invalid hooks object in %s", path)
			}
		}
		// UserPromptSubmit also captures after the user trusts hooks in /hooks
		// during startup. SessionStart alone would already have been skipped.
		for _, event := range []string{"SessionStart", "UserPromptSubmit"} {
			var groups []json.RawMessage
			if raw, exists := hooks[event]; exists {
				if err := json.Unmarshal(raw, &groups); err != nil {
					return false, err
				}
			}
			found := false
			for _, raw := range groups {
				var group struct {
					Hooks []struct {
						Command string `json:"command"`
					} `json:"hooks"`
				}
				if err := json.Unmarshal(raw, &group); err != nil {
					return false, err
				}
				for _, h := range group.Hooks {
					found = found || h.Command == CaptureCommand(agent)
				}
			}
			if !found {
				entry, _ := json.Marshal(map[string]any{"hooks": []any{handler}})
				groups = append(groups, entry)
			}
			hooks[event], _ = json.Marshal(groups)
		}
		root["hooks"], _ = json.Marshal(hooks)
	} else {
		// Preserve the user's enabled:false and any additional event handlers.
		if _, exists := root["moomux-conversation"]; !exists {
			root["moomux-conversation"], _ = json.Marshal(map[string]any{
				"SessionStart": []any{handler}, "PreInvocation": []any{handler},
			})
		}
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	if bytes.Equal(data, old) {
		return false, nil
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return true, atomicfile.Write(path, data, mode)
}
