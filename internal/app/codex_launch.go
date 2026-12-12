package app

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
)

// With an embedded app server, Codex can hold its own rollout in the
// foreground process. The shared daemon can hold many independent rollouts.
func applyCodexLaunchPreference(proj config.Project, agent, cmd string) (command, hint string) {
	if agent != "codex" || proj.CodexNoDaemon == nil || !*proj.CodexNoDaemon {
		return cmd, ""
	}
	bin, err := exec.LookPath(agentCmd(agent))
	if err != nil || !codexSupportsNoDaemon(bin) {
		return cmd, "Couldn't verify Codex --no-daemon support. Codex will use its usual backend."
	}
	return codexNoDaemonCommand(cmd), ""
}

func codexSupportsNoDaemon(bin string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--help")
	cmd.WaitDelay = time.Second
	help, err := cmd.Output()
	return err == nil && slices.Contains(strings.Fields(string(help)), "--no-daemon")
}

func codexNoDaemonCommand(cmd string) string {
	return "codex --no-daemon" + strings.TrimPrefix(cmd, "codex")
}
