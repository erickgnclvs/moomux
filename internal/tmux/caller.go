package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// CallerSession is the session of the pane this process runs in. Unlike
// CurrentSessionName it proves it: an agent's shared server hands every shell
// the TMUX_PANE of whichever pane happened to start that server. If that
// server still runs under the pane, so does everything it serves; callers rule
// that out with SharedServer.
func (c *Client) CallerSession() (string, error) {
	name, err := c.CurrentSessionName()
	if err != nil {
		return "", err
	}
	pane := os.Getenv("TMUX_PANE")
	out, err := c.Runner.Run("display-message", "-p", "-t", pane, "#{pane_pid}")
	if err != nil {
		return "", err
	}
	shell, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || shell <= 1 || !slices.Contains(Lineage(os.Getpid()), shell) {
		return "", fmt.Errorf("this process does not run in tmux pane %s", pane)
	}
	return name, nil
}

// Lineage is pid and every process above it, nearest first.
func Lineage(pid int) []int {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	parents := map[int]int{}
	for line := range strings.Lines(string(out)) {
		var child, parent int
		if _, err := fmt.Sscan(line, &child, &parent); err == nil {
			parents[child] = parent
		}
	}
	var line []int
	for pid > 1 && !slices.Contains(line, pid) {
		line = append(line, pid)
		pid = parents[pid]
	}
	return line
}

// SharedServer names the agent whose shared server is the nearest one in line,
// or "". Such a server runs the commands of many conversations. ok is false if
// the processes couldn't be read.
func SharedServer(line []int) (agent string, ok bool) {
	args := map[int][]string{}
	for _, pid := range line {
		out, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return "", false
		}
		args[pid] = strings.Fields(string(out))
	}
	for _, pid := range line {
		for agent, verb := range map[string]string{"codex": "app-server", "opencode": "serve"} {
			if slices.Contains(args[pid], verb) && AgentProcess(pid) == agent {
				return agent, true
			}
		}
	}
	return "", len(line) > 0
}

// AgentProcess names the agent that process pid is, as RunningAgent does, or
// "" for any other program.
func AgentProcess(pid int) string {
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	name := filepath.Base(strings.TrimSpace(string(out)))
	if name == "node" || name == "bun" {
		// An npm install runs the agent's script.
		out, _ = exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
		if args := strings.Fields(string(out)); len(args) > 1 {
			name = filepath.Base(args[1])
		}
	}
	return agentNamed(name)
}

// ShowsCodex reports whether Codex is the program in the foreground of
// session's agent pane. ok is false if that can't be read.
func (c *Client) ShowsCodex(session string) (shows, ok bool) {
	shell := checkedPID(c.runAgentPane(session, "display-message", "-p", "-t", agentTarget, "#{pane_pid}"))
	if shell == "" {
		return false, false
	}
	out, err := exec.Command("ps", "-axo", "pid=,pgid=,tpgid=").Output()
	if err != nil {
		return false, false
	}
	groups, front := map[int]int{}, 0
	for line := range strings.Lines(string(out)) {
		var pid, group, foreground int
		if _, err := fmt.Sscan(line, &pid, &group, &foreground); err != nil {
			continue
		}
		groups[pid] = group
		if strconv.Itoa(pid) == shell {
			front = foreground
		}
	}
	if front <= 1 || groups[front] != front {
		return false, false
	}
	// Another agent can have a Codex helper in its group. A script or npm's
	// launcher, on the other hand, can have the Codex that is on screen.
	if agent := AgentProcess(front); agent != "" {
		return agent == "codex", true
	}
	for pid, group := range groups {
		if group == front && AgentProcess(pid) == "codex" {
			return true, true
		}
	}
	return false, true
}

// PaneTitle is the terminal title the program in session's agent pane set.
func (c *Client) PaneTitle(session string) string {
	out, err := c.runAgentPane(session, "display-message", "-p", "-t", agentTarget, "#{pane_title}")
	if err != nil {
		return ""
	}
	return strings.TrimRight(out, "\n")
}

// IsAgentPane reports whether pane is where session's agent runs. A session
// from before panes were marked has no mark, and any of its panes counts.
func (c *Client) IsAgentPane(session, pane string) bool {
	out, err := c.Runner.Run("list-panes", "-s", "-t", Exact(session), "-F", "#{pane_id} #{@moomux_agent_pane}")
	if err != nil {
		return false
	}
	marked, found := false, false
	for _, line := range strings.Split(out, "\n") {
		id, mark, _ := strings.Cut(line, " ")
		if mark == "1" {
			if id == pane {
				return true
			}
			marked = true
		}
		found = found || id == pane
	}
	return found && !marked
}

// Foreground reports whether pid is in the foreground process group of its
// terminal: the program the user sees, not one running underneath it.
func Foreground(pid int) bool {
	out, err := exec.Command("ps", "-o", "pgid=,tpgid=", "-p", strconv.Itoa(pid)).Output()
	f := strings.Fields(string(out))
	return err == nil && len(f) == 2 && f[0] == f[1] && f[0] != "0"
}
