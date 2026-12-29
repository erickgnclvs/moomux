package antigravity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
	"github.com/erickgnclvs/moomux/internal/mail"
)

const messageHook = "moomux-messages"

// EnsureMessageHook installs the hooks that tell Antigravity about messages
// from other sessions: before each model call, and as a turn ends. An entry
// that is already there stays as it is, so a user's enabled:false holds.
func EnsureMessageHook(home string) (changed bool, err error) {
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	unlock, err := atomicfile.Lock(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	root := map[string]json.RawMessage{}
	mode := os.FileMode(0o600)
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &root); err != nil || root == nil {
			return false, fmt.Errorf("invalid hook configuration in %s", path)
		}
		if info, err := os.Stat(path); err == nil {
			mode = info.Mode().Perm()
		}
	}
	if _, ok := root[messageHook]; ok {
		return false, nil
	}
	handler := []any{map[string]any{"type": "command", "command": mail.HookCommand("antigravity"), "timeout": 10}}
	if root[messageHook], err = json.Marshal(map[string]any{"PreInvocation": handler, "Stop": handler}); err != nil {
		return false, err
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	return true, atomicfile.Write(path, append(data, '\n'), mode)
}
