package claudehook

import (
	"path/filepath"

	"github.com/erickgnclvs/moomux/internal/mail"
)

// messageWait is how long, in seconds, one background hook may wait for a
// message. Claude Code stops it then, and the next turn starts another.
const messageWait = 7 * 24 * 60 * 60

// EnsureMessageHook installs the hook that tells Claude about messages from
// other sessions. asyncRewake is what makes one hook enough: it runs in the
// background, and its exit wakes an idle Claude or joins the current turn.
// SessionStart covers a reopened session, UserPromptSubmit a turn the user
// interrupted (no Stop then), and Stop the usual case.
func EnsureMessageHook(home string) (changed bool, err error) {
	return ensureHook(filepath.Join(home, ".claude", "settings.json"),
		[]string{"SessionStart", "UserPromptSubmit", "Stop"},
		map[string]any{"type": "command", "command": mail.HookCommand("claude"), "asyncRewake": true, "timeout": messageWait})
}

const messageSkill = `---
name: message
description: ` + mail.SkillDescription + `
allowed-tools: Bash(moomux msg:*)
---

` + mail.SkillInstructions

// EnsureMessageSkill installs the message skill.
func EnsureMessageSkill(home string) (changed bool, err error) {
	return ensureManagedFile(filepath.Join(home, ".claude", "skills", "message", "SKILL.md"), messageSkill)
}
