// Package antigravity holds the bits of moomux that write Antigravity's
// (`agy`) own configuration on the user's behalf.
package antigravity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
)

// TrustWorkspace adds dir (and its symlink-resolved path, if distinct) to
// ~/.gemini/antigravity-cli/settings.json's trustedWorkspaces list, so `agy`
// boots straight into the session instead of blocking on its "Trust this
// folder?" prompt.
//
// Every moomux session is a brand-new worktree path, so without this the very
// first thing a new antigravity pane does is stop and wait — which reads to a
// user as the agent demanding a re-login on every session. Same problem, same
// answer as claudehook.TrustDirectory.
//
// Unknown keys round-trip through map[string]any: the file is Antigravity's,
// and it holds the user's model choice, permissions and MCP config.
func TrustWorkspace(home, dir string) error {
	path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	// Sessions can be created in parallel across goroutines and separate
	// moomux processes; serialize read-modify-writes with a sidecar flock.
	unlock, err := atomicfile.Lock(path)
	if err != nil {
		return err
	}
	defer unlock()

	root := map[string]any{}
	existing, err := os.ReadFile(path)
	if err == nil {
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(existing, []byte{0xef, 0xbb, 0xbf}))
		if len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &root); err != nil {
				return err
			}
			// A file holding the JSON literal null decodes to a nil map.
			if root == nil {
				root = map[string]any{}
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	// Refuse to overwrite a shape we don't recognize. The plain `, _` form
	// would leave trusted nil and the append below would replace the key
	// with a one-element list, silently dropping every workspace the user
	// has already approved.
	raw, present := root["trustedWorkspaces"]
	trusted, ok := raw.([]any)
	if present && !ok {
		return fmt.Errorf("%s: trustedWorkspaces is %T, want a list", path, raw)
	}

	want := []string{dir}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
		want = append(want, real)
	}
	added := false
	for _, p := range want {
		if slices.ContainsFunc(trusted, func(v any) bool {
			s, _ := v.(string)
			return s == p
		}) {
			continue
		}
		trusted = append(trusted, p)
		added = true
	}
	if !added {
		return nil
	}
	root["trustedWorkspaces"] = trusted

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return atomicfile.Write(path, data, mode)
}
