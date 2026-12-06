// Package userscript runs user-provided scripts at points in a session's
// lifecycle (currently: right after a worktree is created, and right before
// one is removed).
package userscript

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"
)

// runTimeout bounds each script so a hung one can't stall session
// creation/deletion.
var runTimeout = 30 * time.Second

// globalDir returns the directory moomux scans for scripts that run for
// every project, for the given lifecycle event. It lives under the user's
// config dir, outside any repo moomux manages, so scripts placed here are
// never committed or pushed by the project itself.
func globalDir(home, event string) string {
	return filepath.Join(home, ".config", "moomux", "userscripts", event)
}

// projectDir returns the directory moomux scans for scripts scoped to a
// single project, for the given lifecycle event.
func projectDir(home, project, event string) string {
	return filepath.Join(home, ".config", "moomux", "userscripts", project, event)
}

// Env carries the values passed to every script as environment variables.
type Env struct {
	Project  string
	Worktree string
	Repo     string
	Branch   string
	// Force asks a worktree-create script to redo setup on a worktree it may
	// have already seeded (e.g. re-copy template files after they changed),
	// rather than skipping work it thinks is already done. Surfaced to
	// scripts as MOOMUX_FORCE=1; a script that doesn't care can ignore it.
	Force bool
}

// RunWorktreeCreate runs every executable worktree-create script (global
// scripts first, then any scoped to env.Project), with cwd set to
// env.Worktree. The returned messages include both warnings (failing or
// timed-out scripts) and any output a successful script printed, so callers
// can surface them to the user.
func RunWorktreeCreate(home string, env Env) []string {
	return run(home, "worktree-create", env)
}

// RunWorktreeDelete runs every executable worktree-delete script (global
// scripts first, then any scoped to env.Project), with cwd set to
// env.Worktree. Callers should run this before the worktree is removed, so
// scripts can still read files from it.
func RunWorktreeDelete(home string, env Env) []string {
	return run(home, "worktree-delete", env)
}

// run runs every executable file in the global and then the project-specific
// script directory for the given event, in name-sorted order within each.
// Best-effort: a failing or timed-out script is reported in the returned
// warnings rather than as an error — one broken script shouldn't stop
// session creation or deletion.
func run(home, event string, env Env) []string {
	var warnings []string
	warnings = append(warnings, runDir(globalDir(home, event), env)...)
	warnings = append(warnings, runDir(projectDir(home, env.Project, event), env)...)
	return warnings
}

func runDir(dir string, env Env) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // no userscripts dir: nothing to do
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	extraEnv := []string{
		"MOOMUX_PROJECT=" + env.Project,
		"MOOMUX_WORKTREE=" + env.Worktree,
		"MOOMUX_REPO=" + env.Repo,
		"MOOMUX_BRANCH=" + env.Branch,
	}
	if env.Force {
		extraEnv = append(extraEnv, "MOOMUX_FORCE=1")
	}

	var warnings []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Mode()&0o111 == 0 {
			continue // not executable
		}
		path := filepath.Join(dir, e.Name())
		ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
		cmd := exec.CommandContext(ctx, path)
		cmd.Dir = env.Worktree
		cmd.Env = append(os.Environ(), extraEnv...)
		// A script that leaves a background child holding stdout would
		// otherwise block CombinedOutput until the child exits.
		cmd.WaitDelay = 2 * time.Second
		out, err := cmd.CombinedOutput()
		cancel()
		switch {
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("userscript %s: %v (%s)", e.Name(), err, string(out)))
		case len(out) > 0:
			warnings = append(warnings, fmt.Sprintf("userscript %s: %s", e.Name(), string(out)))
		}
	}
	return warnings
}

// Events are the lifecycle points scripts can hook, and the only directory
// names allowed under a scope.
var Events = []string{"worktree-create", "worktree-delete"}

// maxScript caps one script read or written over the API. Scripts are small;
// the cap keeps a stray upload from filling the disk.
const maxScript = 1 << 20

// nameRE is one path element with no leading dot: no separators, no ".."
// and no hidden temp files.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// Script is one file in a userscripts directory.
type Script struct {
	// Project is the scope: "" runs for every project.
	Project    string `json:"project,omitempty"`
	Event      string `json:"event"`
	Name       string `json:"name"`
	Executable bool   `json:"executable"`
	Size       int64  `json:"size"`
}

// IsEvent reports whether name is an event directory. A project with that
// name would share the global scope's directory.
func IsEvent(name string) bool { return slices.Contains(Events, name) }

// rel validates a scope, event and optional file name and joins them below
// the userscripts root. Every API path goes through it.
func rel(project, event, name string) (string, error) {
	if project != "" && (!nameRE.MatchString(project) || IsEvent(project)) {
		return "", fmt.Errorf("invalid project %q", project)
	}
	if !IsEvent(event) {
		return "", fmt.Errorf("unknown script event %q", event)
	}
	if name != "" && !nameRE.MatchString(name) {
		return "", errors.New("script name must start with a letter or digit and use only letters, digits, '.', '_' or '-' (max 100)")
	}
	return filepath.Join(project, event, name), nil
}

// openRoot opens the userscripts directory as an os.Root, so neither ".."
// nor a symlink can reach outside it.
func openRoot(home string) (*os.Root, error) {
	dir := filepath.Join(home, ".config", "moomux", "userscripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return os.OpenRoot(dir)
}

// List returns the global scripts and, when project is set, that project's,
// in the order they run.
func List(home, project string) ([]Script, error) {
	root, err := openRoot(home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	scopes := []string{""}
	if project != "" {
		scopes = append(scopes, project)
	}
	out := []Script{}
	for _, scope := range scopes {
		for _, event := range Events {
			dir, err := rel(scope, event, "")
			if err != nil {
				return nil, err
			}
			f, err := root.Open(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, err
			}
			entries, err := f.ReadDir(-1)
			f.Close()
			if err != nil {
				return nil, err
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, e := range entries {
				if !nameRE.MatchString(e.Name()) {
					continue
				}
				info, err := root.Stat(filepath.Join(dir, e.Name()))
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				out = append(out, Script{Project: scope, Event: event, Name: e.Name(),
					Executable: info.Mode()&0o111 != 0, Size: info.Size()})
			}
		}
	}
	return out, nil
}

// Read returns one script's contents.
func Read(home, project, event, name string) ([]byte, error) {
	p, err := rel(project, event, name)
	if err != nil || name == "" {
		return nil, cmp.Or(err, errors.New("script name required"))
	}
	root, err := openRoot(home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, cmp.Or(err, fmt.Errorf("%s is not a regular file", name))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxScript+1))
	if err == nil && len(data) > maxScript {
		return nil, fmt.Errorf("%s is over the %d byte limit", name, maxScript)
	}
	return data, err
}

// Write replaces or creates one script through a temp file and a rename.
// An existing script keeps its permission bits; a new one is executable,
// since only executable scripts run.
func Write(home, project, event, name string, data []byte) error {
	p, err := rel(project, event, name)
	if err != nil || name == "" {
		return cmp.Or(err, errors.New("script name required"))
	}
	if len(data) > maxScript {
		return fmt.Errorf("script is over the %d byte limit", maxScript)
	}
	root, err := openRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	mode := fs.FileMode(0o755)
	if info, err := root.Lstat(p); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", name)
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := root.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(p), fmt.Sprintf(".%s.%d.tmp", name, time.Now().UnixNano()))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = cmp.Or(err, f.Chmod(mode), f.Close())
	if err == nil {
		err = root.Rename(tmp, p)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// Delete removes one script. A symlink is removed, not its target.
func Delete(home, project, event, name string) error {
	p, err := rel(project, event, name)
	if err != nil || name == "" {
		return cmp.Or(err, errors.New("script name required"))
	}
	root, err := openRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	if info, err := root.Lstat(p); err != nil {
		return err
	} else if info.IsDir() {
		return fmt.Errorf("%s is a directory", name)
	}
	return root.Remove(p)
}

// MoveProject moves a project's scripts to its new name. No scripts is not
// an error; an existing directory for the new name is, so nothing merges.
func MoveProject(home, from, to string) error {
	for _, name := range []string{from, to} {
		if _, err := rel(name, Events[0], ""); err != nil || name == "" {
			return cmp.Or(err, errors.New("project name required"))
		}
	}
	root, err := openRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Lstat(to); err == nil {
		return fmt.Errorf("userscripts for %q already exist", to)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := root.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return root.Rename(from, to)
}
