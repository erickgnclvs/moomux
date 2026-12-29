package codexhook

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/erickgnclvs/moomux/internal/mail"
	"github.com/erickgnclvs/moomux/internal/tagguide"
)

// Codex replaced custom prompts with skills for reusable user workflows.
// Install these commands in the user-wide skill directory so every moomux
// worktree can discover them. The matching legacy prompts are kept for older
// Codex CLI versions that still expose /prompts:<name>.
const (
	killSkillDescription   = "Park the current moomux session while keeping its worktree and branch. Use when the user invokes $kill or asks to park the current moomux session."
	tagSkillDescription    = tagguide.Description + " Also use when the user invokes $tag or asks to tag this session."
	spawnSkillDescription  = "Spawn a new moomux worktree and agent session for a delegated task. Use when the user invokes $spawn or asks to delegate work through moomux."
	reseedSkillDescription = "Re-run worktree-create userscripts for the current moomux session with force enabled. Use when the user invokes $reseed or asks to re-seed its worktree."

	killSkillInstructions = `Run ` + "`moomux park --self`" + ` in a shell with ` + "`sandbox_permissions`" + ` set to ` + "`require_escalated`" + `. The tmux socket is outside Codex's sandbox, so a sandboxed run cannot park the session. Request approval through the shell tool without asking a separate confirmation question, and do not retry inside the sandbox if approval is denied. The command stops the tmux session and closes its terminal tab, but keeps the worktree and branch so the session can be reopened later (the same behavior as moomux's ` + "`x`" + ` key). Report success only if the command succeeds; otherwise say the session was not parked and include the error.
`

	tagSkillInstructions = `For every ` + "`moomux tag`" + ` call, use a shell with ` + "`sandbox_permissions`" + ` set to ` + "`require_escalated`" + ` so it can access moomux's shared state.

` + tagguide.Instructions

	spawnSkillInstructions = `Use the task description supplied with this invocation as literal text. Do not resolve issue-like tokens such as ` + "`#123`" + ` unless the user explicitly asks you to.

Run ` + "`moomux spawn -list`" + ` in a shell with ` + "`sandbox_permissions`" + ` set to ` + "`require_escalated`" + ` and match the current repository against a listed project name. If the task explicitly names a different project, use that instead. Ask the user if no project can be matched safely. Use the same shell setting for the spawn command below.

Write a clear, self-contained task prompt because the spawned agent starts with no context beyond that prompt. Derive a short kebab-case session name, then run:

    moomux spawn -project <project> -name <name> -prompt "<task prompt>"

This is fire-and-forget. Do not wait for or check the spawned session's progress.

If the task is one of several sessions that have to agree on a shared contract (one per repo for a cross-repo feature, say), add ` + "`-peers <other session names, comma-separated> -contract <path to the shared plan>`" + `. moomux appends the coordination rules to the prompt itself, so do not paste them into ` + "`-prompt`" + `. Leave both out for independent tasks.

If the task asks for the session to go into a folder, add ` + "`-folder <name>`" + ` (created if it doesn't exist yet).
`

	reseedSkillInstructions = `Run ` + "`moomux reseed`" + ` in a shell with ` + "`sandbox_permissions`" + ` set to ` + "`require_escalated`" + `, without asking a separate confirmation question first. This re-runs the current session's worktree-create userscripts with ` + "`MOOMUX_FORCE=1`" + `. Then report what it printed.
`
)

func skillDocument(name, description, instructions string) string {
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s", name, description, instructions)
}

func ensureSkill(home, name, description, instructions string) (changed bool, err error) {
	path := filepath.Join(home, ".agents", "skills", name, "SKILL.md")
	body := skillDocument(name, description, instructions)

	existing, err := os.ReadFile(path)
	if err == nil && string(existing) == body {
		return false, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err == nil && !bytes.Contains(existing, []byte("moomux")) {
		// The user's own command of the same name: every file moomux
		// installs runs or mentions `moomux`, so one that doesn't isn't ours.
		return false, nil
	}
	if err := writeFileAtomic(path, []byte(body)); err != nil {
		return false, err
	}
	return true, nil
}

func ensureCommand(home, name, prompt, description, instructions string) (changed bool, err error) {
	promptChanged, promptErr := ensurePrompt(home, name, prompt)
	skillChanged, skillErr := ensureSkill(home, name, description, instructions)
	return promptChanged || skillChanged, errors.Join(promptErr, skillErr)
}

func EnsureKillCommand(home string) (bool, error) {
	return ensureCommand(home, "kill", killPrompt, killSkillDescription, killSkillInstructions)
}

func EnsureTagCommand(home string) (bool, error) {
	return ensureCommand(home, "tag", tagPrompt, tagSkillDescription, tagSkillInstructions)
}

func EnsureSpawnCommand(home string) (bool, error) {
	return ensureCommand(home, "spawn", spawnPrompt, spawnSkillDescription, spawnSkillInstructions)
}

func EnsureReseedCommand(home string) (bool, error) {
	return ensureCommand(home, "reseed", reseedPrompt, reseedSkillDescription, reseedSkillInstructions)
}

// EnsureMessageSkill installs the message skill. OpenCode reads the same
// directory, so this one copy serves both agents.
func EnsureMessageSkill(home string) (bool, error) {
	return ensureSkill(home, "message", mail.SkillDescription, mail.SkillInstructions)
}
