package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// CodexRollout returns the one rollout open in the agent pane's foreground
// Codex process. Shell history, neighboring panes and file ages are irrelevant.
func (c *Client) CodexRollout(session string) string {
	return c.codexRollout(session, foregroundRollout)
}

func (c *Client) codexRollout(session string, lookup func(string) string) string {
	out, err := c.runAgentPane(session, "display-message", "-p", "-t", agentTarget, "#{pane_pid}")
	pid := strings.TrimSpace(out)
	if n, e := strconv.Atoi(pid); err != nil || e != nil || n <= 1 {
		return ""
	}
	return lookup(pid)
}

// The pane PID is usually the shell. Inspect only its foreground process
// group leader, and discard the result if the foreground job has changed.
func foregroundRollout(shell string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	foreground := func() string {
		data, err := exec.CommandContext(ctx, "ps", "-p", shell, "-o", "tpgid=").Output()
		pid := strings.TrimSpace(string(data))
		if n, e := strconv.Atoi(pid); err != nil || e != nil || n <= 1 {
			return ""
		}
		return pid
	}
	pid := foreground()
	if pid == "" {
		return ""
	}
	var path string
	if runtime.GOOS == "linux" {
		path = procCodexRollout(filepath.Join("/proc", pid))
	} else {
		out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", pid, "-F0pcn").Output()
		if err != nil {
			return ""
		}
		path = parseCodexFiles(string(out))
	}
	if path == "" || foreground() != pid {
		return ""
	}
	return path
}

func procCodexRollout(dir string) string {
	command, err := os.ReadFile(filepath.Join(dir, "comm"))
	if err != nil {
		return ""
	}
	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return ""
	}
	var names []string
	for _, fd := range fds {
		name, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
		if os.IsNotExist(err) {
			continue // The descriptor closed during the scan.
		}
		if err != nil {
			return ""
		}
		names = append(names, name)
	}
	return singleCodexRollout(strings.TrimSpace(string(command)), names)
}

// lsof -F0 terminates each field with NUL and each record with a newline.
func parseCodexFiles(data string) string {
	var command string
	var names []string
	for field := range strings.SplitSeq(data, "\x00") {
		field = strings.TrimPrefix(field, "\n")
		if name, ok := strings.CutPrefix(field, "n"); ok {
			names = append(names, name)
		}
		if cmd, ok := strings.CutPrefix(field, "c"); ok {
			command = cmd
		}
	}
	return singleCodexRollout(command, names)
}

func singleCodexRollout(command string, names []string) string {
	if command != "codex" {
		return ""
	}
	var path string
	for _, name := range names {
		if !filepath.IsAbs(name) || !strings.HasPrefix(filepath.Base(name), "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		if path != "" && path != name {
			return ""
		}
		path = name
	}
	return path
}
