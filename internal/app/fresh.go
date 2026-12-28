package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/opencode"
	"github.com/erickgnclvs/moomux/internal/session"
)

// lockLifecycle serializes starts and attaches even across separate core
// processes. It is separate from the store's short read/modify/write lock.
func (a *App) lockLifecycle(id string) (func(), error) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	unlock, err := atomicfile.Lock(filepath.Join(filepath.Dir(a.Store.Path), "lifecycle", key))
	if err != nil {
		return nil, err
	}
	if err := a.Store.Reload(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// StartFresh starts a new conversation in a parked session's existing
// worktree. It never types a prompt or runs worktree-create scripts.
func (a *App) StartFresh(id, agent string) (string, error) {
	if agent == "" {
		return "", fmt.Errorf("StartFresh: missing agent")
	}
	agent = config.AgentName(agent)
	if err := validateAgent(agent); err != nil {
		return "", err
	}
	unlock, err := a.lockLifecycle(id)
	if err != nil {
		return "", err
	}
	defer unlock()
	s, ok := a.Store.Get(id)
	if !ok {
		return "", fmt.Errorf("unknown session %q", id)
	}
	// Check both names before the legacy-name migration. Neither a live
	// pane nor an unrelated session at the destination may be replaced.
	want := TmuxSessionName(s.ID, s.Name)
	for _, name := range []string{s.TmuxSession, want} {
		has, err := a.Tmux.HasSession(name)
		if err != nil {
			return "", err
		}
		if has {
			return "", fmt.Errorf("session %q is live; park it before starting fresh", id)
		}
		if name == want {
			break
		}
	}
	if info, err := os.Stat(s.WorktreePath); err != nil || !info.IsDir() {
		return "", fmt.Errorf("StartFresh: worktree is unavailable: %s", s.WorktreePath)
	}
	if err := validateFreshExecutable(agent); err != nil {
		return "", fmt.Errorf("StartFresh: %w", err)
	}
	captureHint, err := prepareConversationCapture(agent)
	if err != nil {
		return "", err
	}
	ref, err := conversation.New(agent, s.WorktreePath)
	if err != nil {
		return "", err
	}
	// Save the fresh boundary before launch. Even a crash or failed launch
	// leaves ordinary Attach unable to select an old conversation.
	s, err = a.Store.Update(id, func(r *session.Session) {
		r.Agent = agent
		r.Conversation = ref
		r.AgentPort = 0
		r.TmuxSession = want
	})
	if err != nil {
		_ = a.Store.Reload()
		return "", fmt.Errorf("store fresh conversation: %w", err)
	}
	hint := JoinHints(a.repairAgentSupport(s), captureHint)
	cmd, err := a.boundConversationCommand(s, *ref)
	if err != nil {
		return "", err
	}
	if err := a.newTmuxSession(s.TmuxSession, s.WorktreePath, agent, cmd, a.titleName(s)); err != nil {
		return "", fmt.Errorf("start fresh: %w", err)
	}
	a.Tmux.ConfigureTitleTracking(s.TmuxSession, a.titleName(s))
	// The identity is already durable; this display-only stamp is best effort.
	_, _ = a.Store.Update(id, func(r *session.Session) { r.LastOpened = time.Now() })
	return hint, nil
}

func validateFreshExecutable(agent string) error {
	bin, err := exec.LookPath(agentCmd(agent))
	if err != nil {
		return err
	}
	if agent == "opencode" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "--version")
		cmd.WaitDelay = time.Second
		version, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("check OpenCode version: %w", err)
		}
		if opencode.IsV1(string(version)) {
			return fmt.Errorf("start fresh requires OpenCode v2; upgrade OpenCode first")
		}
	}
	if agent == "codex" && !codexSupportsNoDaemon(bin) {
		return fmt.Errorf("start fresh requires Codex with --no-daemon support; upgrade Codex first")
	}
	return nil
}

func prepareConversationCapture(agent string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if _, err := conversation.EnsureCaptureHook(agent, home); err != nil {
		return "", fmt.Errorf("install conversation capture: %w", err)
	}
	if agent == "codex" {
		return "Fresh Codex resume requires the moomux capture hooks to be trusted in /hooks", nil
	}
	return "", nil
}

func (a *App) boundConversationCommand(s session.Session, ref conversation.Reference) (string, error) {
	cmd, err := conversationLaunchCommand(s, ref)
	if err != nil || ref.Generation == "" {
		return cmd, err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	store, err := filepath.Abs(a.Store.Path)
	if err != nil {
		return "", err
	}
	if ref.Agent == "codex" {
		// A shared daemon would have another launch's environment.
		cmd = codexNoDaemonCommand(cmd)
	}
	if ref.Agent == "antigravity" {
		// A shared local agy server (v1.6.0+) runs hooks in its own process
		// environment, not this launch's. Isolate when supported; older agy
		// versions have no shared server and omit the flag.
		if bin, err := exec.LookPath(agentCmd("antigravity")); err == nil && agySupportsNoServer(bin) {
			cmd = agyNoServerCommand(cmd)
		}
	}
	envVars := "MOOMUX_FRESH_EXE=" + shellQuote(exe) +
		" MOOMUX_FRESH_STORE=" + shellQuote(store) +
		" MOOMUX_FRESH_ID=" + shellQuote(s.ID) +
		" MOOMUX_FRESH_GENERATION=" + shellQuote(ref.Generation)
	if rest, ok := strings.CutPrefix(cmd, "env "); ok {
		return "env " + envVars + " " + rest, nil
	}
	return "env " + envVars + " " + cmd, nil
}

func agySupportsNoServer(bin string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--help")
	cmd.WaitDelay = time.Second
	// agy uses Go's flag package, which writes --help usage to stderr.
	help, err := cmd.CombinedOutput()
	return err == nil && slices.Contains(strings.Fields(string(help)), "--no-server")
}

func agyNoServerCommand(cmd string) string {
	const bin = "agy"
	if cmd == bin || strings.HasPrefix(cmd, bin+" ") {
		return "agy --no-server" + strings.TrimPrefix(cmd, bin)
	}
	if i := strings.Index(cmd, " "+bin); i >= 0 {
		after := i + 1 + len(bin)
		if after == len(cmd) || cmd[after] == ' ' {
			return cmd[:after] + " --no-server" + cmd[after:]
		}
	}
	return cmd
}

func (a *App) conversationCommand(s session.Session) (string, error) {
	if s.Conversation == nil {
		return a.reviveCommand(s), nil
	}
	if s.Conversation.Agent != s.AgentName() {
		return "", fmt.Errorf("stored conversation belongs to a different agent; use Start fresh")
	}
	ref, err := conversation.Resolve(*s.Conversation, s.WorktreePath)
	if err != nil {
		return "", err
	}
	if ref.ID == "" {
		// A failed/empty attempt must not accept callbacks from a prior process.
		fresh, err := conversation.New(s.AgentName(), s.WorktreePath)
		if err != nil {
			return "", err
		}
		ref = *fresh
		if _, err := a.Store.Update(s.ID, func(r *session.Session) { r.Conversation = fresh }); err != nil {
			_ = a.Store.Reload()
			return "", err
		}
	}
	return a.boundConversationCommand(s, ref)
}

// reviveCommand relaunches the agent of a session with no Start-fresh
// identity in the conversation it last had, when that one can be told apart
// from a neighbour's; otherwise it starts fresh, as a new session does.
// Claude resumes the ID it was last seen with, which holds in a shared
// folder too. With none, an agent's own "latest in this folder" is used only
// in the session's own worktree.
func (a *App) reviveCommand(s session.Session) string {
	cwd := s.WorktreePath
	cmd := buildAgentCmd(s.AgentName(), s.Dangerous, "", "", "")
	if s.AgentName() == "claude" && s.ClaudeSessionID != "" {
		// An ID never saved (a /clear with no prompt yet) has nothing to resume.
		if saved, _ := conversation.ClaudeSaved(cwd, s.ClaudeSessionID); saved {
			return cmd + " --resume " + shellQuote(s.ClaudeSessionID)
		}
	}
	if proj, ok := a.project(s.Project); !ok || !proj.UsesWorktree() {
		return cmd
	}
	switch s.AgentName() {
	case "claude":
		if ok, _ := conversation.HasHistory("claude", cwd); ok {
			return cmd + " --continue"
		}
	case "codex":
		if ok, _ := conversation.HasHistory("codex", cwd); ok {
			// codex resume filters --last to cwd itself (--all would not).
			return strings.Replace(cmd, "codex", "codex resume --last", 1)
		}
	case "opencode":
		if id := conversation.LatestOpenCode(cwd); id != "" {
			return cmd + " --session " + shellQuote(id)
		}
	case "antigravity":
		if id := conversation.LatestAntigravity(cwd); id != "" {
			return cmd + " --conversation " + shellQuote(id)
		}
	}
	return cmd
}

func conversationLaunchCommand(s session.Session, ref conversation.Reference) (string, error) {
	cmd := buildAgentCmd(s.AgentName(), s.Dangerous, "", "", "")
	if ref.ID == "" {
		return cmd, nil // No conversation was saved yet. Still never --last.
	}
	switch s.AgentName() {
	case "claude":
		saved, err := conversation.ClaudeSaved(s.WorktreePath, ref.ID)
		if err != nil {
			return "", err
		}
		flag := "--session-id"
		if saved {
			flag = "--resume"
		}
		return cmd + " " + flag + " " + shellQuote(ref.ID), nil
	case "opencode":
		return cmd + " --session " + shellQuote(ref.ID), nil
	case "codex":
		cmd = "codex resume " + shellQuote(ref.ID)
		if s.Dangerous {
			cmd += " " + dangerousFlag("codex")
		}
		return cmd, nil
	case "antigravity":
		return cmd + " --conversation " + shellQuote(ref.ID), nil
	default:
		return "", fmt.Errorf("unsupported conversation agent %q", s.AgentName())
	}
}
