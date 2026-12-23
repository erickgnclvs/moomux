package usage

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// SkillInstaller registers the copy bundled with agent-usage on the agent
// host. Older agent-usage versions don't have a skill command (exit 2).
func SkillInstaller(agent string) func(string) (bool, error) {
	return func(string) (bool, error) {
		binary, err := exec.LookPath("agent-usage")
		if errors.Is(err, exec.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "skill", "install", agent)
		out, err := cmd.Output()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return strings.HasPrefix(string(out), "Installed "), nil
		case errors.As(err, &exit) && exit.ExitCode() == 2:
			return false, nil
		case exit != nil && len(exit.Stderr) > 0:
			return false, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		default:
			return false, err
		}
	}
}
