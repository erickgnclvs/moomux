package tmux

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/conversation"
)

// CodexPane describes either a directly held transcript or the writers on
// the pane's connected server. The server alone cannot identify a chat.
type CodexPane struct {
	// Used to bind a reply to the same client and its connected server.
	ClientPID string
	DaemonPID int
	Rollout   string
	Daemon    []string
	Screen    string
	Columns   int // Pane width when the screen was captured.
	CursorY   int // Zero-based row of the visible cursor, or -1 when hidden.
}

func (c *Client) CodexPane(session string) CodexPane {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// The pane PID usually names the shell. Inspect its foreground
	// process group leader rather than every child of the shell.
	foreground := func(shell string) string {
		data, err := exec.CommandContext(ctx, "ps", "-p", shell, "-o", "tpgid=").Output()
		return checkedPID(string(data), err)
	}
	return c.codexPane(session, foreground, func(pid string) CodexPane {
		return processFiles(ctx, pid).pane(ctx)
	})
}

func checkedPID(out string, err error) string {
	pid := strings.TrimSpace(out)
	if n, e := strconv.Atoi(pid); err != nil || e != nil || n <= 1 {
		return ""
	}
	return pid
}

func (c *Client) codexPane(session string, foreground func(string) string, lookup func(string) CodexPane) CodexPane {
	panePID := func() string {
		return checkedPID(c.runAgentPane(session, "display-message", "-p", "-t", agentTarget, "#{pane_pid}"))
	}
	shell := panePID()
	if shell == "" {
		return CodexPane{}
	}
	pid := foreground(shell)
	if pid == "" {
		return CodexPane{}
	}
	pane := lookup(pid)
	// A fresh client may show the welcome screen before it has any writers.
	if len(pane.Daemon) > 0 || pane.DaemonPID > 1 {
		// Read the cursor, width and text together from the marked pane.
		// A hidden cursor cannot identify an input box.
		capture, err := c.runAgentPane(session,
			"display-message", "-p", "-t", agentTarget, "#{?cursor_flag,#{cursor_y},-1} #{pane_width}", ";",
			"capture-pane", "-p", "-t", agentTarget)
		if err != nil || panePID() != shell {
			return CodexPane{}
		}
		meta, screen, ok := strings.Cut(capture, "\n")
		row, width, _ := strings.Cut(meta, " ")
		y, rowErr := strconv.Atoi(row)
		columns, widthErr := strconv.Atoi(width)
		if !ok || rowErr != nil || widthErr != nil || columns <= 0 {
			return CodexPane{}
		}
		pane.Screen = screen
		pane.CursorY = y
		pane.Columns = columns
		pane.ClientPID = pid
	}
	// A command may have exited or been replaced while we were looking
	// at the server and capturing the screen.
	if foreground(shell) != pid {
		return CodexPane{}
	}
	return pane
}

func (p codexProcess) pane(ctx context.Context) CodexPane {
	switch len(p.rollouts) {
	case 1:
		return CodexPane{Rollout: p.rollouts[0]}
	case 0:
		return p.sharedPane(ctx)
	default:
		return CodexPane{}
	}
}

type codexProcess struct {
	rollouts       []string
	locks          map[string]bool
	sockets, peers []string
}

func processFiles(ctx context.Context, pid string) codexProcess {
	if runtime.GOOS == "linux" {
		return procCodexFiles(filepath.Join("/proc", pid))
	}
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", pid, "-F0pcftdn").Output()
	if err != nil {
		return codexProcess{}
	}
	return parseCodexFiles(string(out))
}

func procCodexFiles(dir string) codexProcess {
	command, err := os.ReadFile(filepath.Join(dir, "comm"))
	if err != nil {
		return codexProcess{}
	}
	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return codexProcess{}
	}
	var names []string
	for _, fd := range fds {
		name, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
		if os.IsNotExist(err) {
			continue // The descriptor closed during the scan.
		}
		if err != nil {
			return codexProcess{}
		}
		names = append(names, name)
	}
	return codexFiles(strings.TrimSpace(string(command)), names)
}

// lsof -F0 terminates each field with NUL and each record with a newline.
// A connected Unix client names its peer with -> and the server's device ID.
func parseCodexFiles(data string) codexProcess {
	var command string
	var names, sockets, peers []string
	for record := range strings.SplitSeq(data, "\x00\n") {
		var device, kind, name string
		for field := range strings.SplitSeq(record, "\x00") {
			if len(field) < 2 {
				continue
			}
			switch field[0] {
			case 'c':
				command = field[1:]
			case 't':
				kind = field[1:]
			case 'd':
				device = field[1:]
			case 'n':
				name = field[1:]
			}
		}
		if kind == "unix" {
			if strings.HasPrefix(device, "0x") {
				sockets = append(sockets, device)
			}
			if peer, ok := strings.CutPrefix(name, "->"); ok && strings.HasPrefix(peer, "0x") {
				peers = append(peers, peer)
			}
		} else if name != "" {
			names = append(names, name)
		}
	}
	if command != "codex" {
		return codexProcess{}
	}
	p := codexFiles(command, names)
	p.sockets, p.peers = sockets, peers
	return p
}

func codexFiles(command string, names []string) codexProcess {
	var p codexProcess
	if command != "codex" {
		return p
	}
	p.locks = make(map[string]bool)
	for _, name := range names {
		if id, ok := strings.CutPrefix(name, "socket:["); ok && strings.HasSuffix(id, "]") {
			p.sockets = append(p.sockets, strings.TrimSuffix(id, "]"))
			continue
		}
		if !filepath.IsAbs(name) {
			continue
		}
		if strings.HasSuffix(name, ".lock") {
			p.locks[name] = true
		}
		if strings.HasPrefix(filepath.Base(name), "rollout-") && strings.HasSuffix(name, ".jsonl") && !slices.Contains(p.rollouts, name) {
			p.rollouts = append(p.rollouts, name)
		}
	}
	return p
}

// A stale daemon.pid or an unrelated Codex process must never supply messages.
// Require a connection from the foreground client to this exact process.
func (client codexProcess) sharedPane(ctx context.Context) CodexPane {
	if len(client.sockets) == 0 {
		return CodexPane{}
	}
	home, err := conversation.CodexHome()
	if err != nil {
		return CodexPane{}
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return CodexPane{}
	}
	pidFile := filepath.Join(home, "app-server-daemon", "daemon.pid")
	info, err := os.Stat(pidFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return CodexPane{}
	}
	data, err := os.ReadFile(pidFile)
	var daemon struct{ PID int }
	if err != nil || json.Unmarshal(data, &daemon) != nil || daemon.PID <= 1 {
		return CodexPane{}
	}
	server := processFiles(ctx, strconv.Itoa(daemon.PID))
	if runtime.GOOS == "linux" {
		out, err := exec.CommandContext(ctx, "ss", "-xHn").Output()
		if err != nil {
			return CodexPane{}
		}
		client.peers = linuxPeers(string(out), client.sockets)
	}
	return CodexPane{Daemon: client.daemonWriters(server, home), DaemonPID: daemon.PID}
}

// Linux exposes socket inodes through /proc, and their connected peer in ss.
// Either endpoint can appear first. Ignore listeners and non-stream sockets.
func linuxPeers(data string, sockets []string) []string {
	var peers []string
	for line := range strings.SplitSeq(data, "\n") {
		f := strings.Fields(line)
		if len(f) != 8 || f[0] != "u_str" || f[1] != "ESTAB" {
			continue
		}
		if slices.Contains(sockets, f[5]) {
			peers = append(peers, f[7])
		}
		if slices.Contains(sockets, f[7]) {
			peers = append(peers, f[5])
		}
	}
	return peers
}

func hasCommonSocket(peers, sockets []string) bool {
	for _, peer := range peers {
		if slices.Contains(sockets, peer) {
			return true
		}
	}
	return false
}

func (client codexProcess) daemonWriters(server codexProcess, home string) []string {
	if len(client.rollouts) > 0 || !hasCommonSocket(client.peers, server.sockets) {
		return nil
	}
	var paths []string
	for _, path := range server.rollouts {
		id := conversation.CodexRolloutID(path)
		if id != "" && server.locks[filepath.Join(home, "thread-writer-locks", id+".lock")] {
			paths = append(paths, path)
		}
	}
	return paths
}
