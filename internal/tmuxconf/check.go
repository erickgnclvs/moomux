package tmuxconf

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/erickgnclvs/moomux/internal/tmux"
)

// Check reports which recommended global settings are missing or differ on
// the running server. Query tmux so sourced files and later overrides count.
func Check(runner tmux.Runner) ([]string, error) {
	out, err := runner.Run("show-options", "-s", ";", "show-options", "-g", ";", "show-options", "-gw")
	if err != nil {
		return nil, fmt.Errorf("could not read settings from the running tmux server: %w (%s)", err, strings.TrimSpace(out))
	}

	values := make(map[string]string)
	hasXtermExtkeys := false
	for _, line := range strings.Split(out, "\n") {
		name, value, _ := strings.Cut(line, " ")
		values[name] = value
		if strings.HasPrefix(name, "terminal-features[") {
			pattern, features, _ := strings.Cut(strings.Trim(value, `"`), ":")
			if (pattern == "xterm*" || pattern == "*") && slices.Contains(strings.Split(features, ":"), "extkeys") {
				hasXtermExtkeys = true
			}
		}
	}

	historyLimit, _ := strconv.Atoi(values["history-limit"])
	var mismatches []string
	for _, setting := range []struct {
		name, want string
		ok         bool
	}{
		{"allow-passthrough", "on", values["allow-passthrough"] == "on" || values["allow-passthrough"] == "all"},
		{"extended-keys", "on", values["extended-keys"] == "on" || values["extended-keys"] == "always"},
		{"mouse", "on", values["mouse"] == "on"},
		{"set-clipboard", "on", values["set-clipboard"] == "on"},
		{"history-limit", "at least 50000", historyLimit >= 50000},
		{"base-index", "1", values["base-index"] == "1"},
		{"pane-base-index", "1", values["pane-base-index"] == "1"},
	} {
		if setting.ok {
			continue
		}
		value := values[setting.name]
		if value == "" {
			value = "missing or unsupported"
		}
		mismatches = append(mismatches, fmt.Sprintf("%s: %s (expected %s)", setting.name, value, setting.want))
	}
	if !hasXtermExtkeys {
		mismatches = append(mismatches, "terminal-features: no extkeys entry for xterm*")
	}
	return mismatches, nil
}
