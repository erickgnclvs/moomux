package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-isatty"

	"github.com/erickgnclvs/moomux/internal/app"
	"github.com/erickgnclvs/moomux/internal/codexhook"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/ipc"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/tmux"
	"github.com/erickgnclvs/moomux/internal/tmuxconf"
	"github.com/erickgnclvs/moomux/internal/tui"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/watcher"
	"github.com/erickgnclvs/moomux/internal/whatsnew"
)

// set by goreleaser via ldflags
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// init lets a `go install` build report its module version: ldflags set
// version only for goreleaser builds, so everything else would say "dev" and
// miss the update notice and What's New.
func init() { version = resolveVersion(version) }

func resolveVersion(v string) string {
	if v != "dev" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if mv := strings.TrimPrefix(info.Main.Version, "v"); mv != "" && mv != "(devel)" {
			return mv
		}
	}
	return v
}

// unknownCommand rejects a leftover argument instead of starting the TUI, so
// a typo or `moomux version` doesn't launch a full-screen program.
func unknownCommand(args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("unknown command %q (run 'moomux --help')", args[0])
}

func printUsage() {
	fmt.Println(`moomux runs Claude Code, Codex, OpenCode and Antigravity sessions in parallel,
each in its own git worktree and tmux session.

Usage:
  moomux            Launch the interactive TUI.
  moomux spawn ...   Create a session non-interactively and hand it a prompt.
                     Run 'moomux spawn -h' for its flags.
  moomux tag ...    Tag the session whose worktree you're currently in with
                     a ticket and/or PR URL, or with no flags print its
                     current ticket/PR. Run 'moomux tag -h' for its flags.
  moomux move ...   Move sessions into a folder, or back to the top level.
                     Run 'moomux move -h' for its usage.
  moomux park ...   Stop tmux and close the terminal tab for a named
                     session, keeping its worktree/branch (same as pressing
                     'x' in the TUI). Parking the session you're in takes
                     --self, which backs the /kill slash command inside
                     Claude Code. Run 'moomux park -h' for its usage.
  moomux reopen ... Reopen a parked session by name: new tmux session in its
                     worktree, agent resumed on its last conversation (the
                     TUI's revive; opens no terminal, like spawn). -prompt
                     types a message once the agent is ready.
                     'moomux reopen -h'.
  moomux reseed     Re-run the worktree-create userscripts for the session
                     whose worktree you're currently in, with MOOMUX_FORCE=1
                     so they redo setup they'd otherwise skip as already
                     done. Backs the /reseed slash command inside Claude Code.
  moomux serve      Run the orchestration core headless on a unix socket,
                     for another front end to drive. 'moomux serve -h'.
                     While one is running, a plain 'moomux' attaches to it
                     rather than starting a second core, so the TUI and any
                     other front end (the Mac app) show the same thing.
                     With tailnet_listen = true in config.toml it also
                     listens on this machine's Tailscale address, for a
                     client that can't reach a unix socket (a phone);
                     'moomux pair' turns that on.
  moomux pair       Print a QR code for the Moomux iPhone app to connect to
                     the running core over Tailscale, turning on
                     tailnet_listen if it isn't. 'moomux pair -h'.
  moomux ui ...     Run the TUI against a 'moomux serve' on a specific
                     socket. Run 'moomux ui -h' for its flags.
  moomux voice setup
                     Download the speech model for the chat view's mic
                     button, and say how to install whisper.cpp and ffmpeg
                     on this computer if they're missing.
  moomux check-tmux Check the running tmux server's recommended settings.
  moomux --version  Print the version.
  moomux --help     Show this message.`)
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "help") {
		printUsage()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("moomux %s (%s) built %s\n", version, commit, date)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "check-tmux" {
		if err := runCheckTmux(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "hook" {
		if err := runHook(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "voice" {
		// Before checkDeps: setting up voice input needs no tmux or git.
		if err := runVoice(os.Args[2:]); err != nil {
			// Unprefixed, like pair: the setup steps are for the user.
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := checkDeps(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(os.Args) >= 2 && os.Args[1] == "spawn" {
		if err := runSpawn(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "tag" {
		if err := runTag(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "move" {
		folder, names, err := parseMoveArgs(os.Args[2:], os.Stderr)
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(2)
		}
		if err := runMove(folder, names); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "park" {
		name, self, err := parseParkArgs(os.Args[2:], os.Stderr)
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(2)
		}
		if err := runPark(name, self); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "reopen" {
		name, prompt, err := parseReopenArgs(os.Args[2:], os.Stderr)
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(2)
		}
		if err := runReopen(name, prompt); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "pair" {
		if err := runPair(os.Args[2:]); err != nil {
			// No "moomux:" prefix: the error is already a whole sentence
			// for the user, worded once in the core for every front end.
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "__park-detached" {
		if err := runParkDetached(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "__park-worker" {
		if err := runParkWorker(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "serve" {
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "ui" {
		if err := runRemote(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "reseed" {
		if err := runReseed(); err != nil {
			fmt.Fprintln(os.Stderr, "moomux:", err)
			os.Exit(1)
		}
		return
	}
	if err := unknownCommand(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "moomux:", err)
		os.Exit(2)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "moomux:", err)
		os.Exit(1)
	}
}

func runCheckTmux(args []string) error {
	if len(args) != 0 {
		return errors.New("usage: moomux check-tmux")
	}
	mismatches, err := tmuxconf.Check(tmux.ExecRunner())
	if err != nil {
		return err
	}
	if len(mismatches) == 0 {
		fmt.Println("The running tmux server has all recommended global settings.")
		return nil
	}
	fmt.Fprintln(os.Stderr, "Recommended tmux settings that need attention:")
	for _, mismatch := range mismatches {
		fmt.Fprintln(os.Stderr, "  "+mismatch)
	}
	return errors.New("see the README's Recommended tmux config section; reload your tmux config, then run 'moomux check-tmux' again")
}

// checkDeps verifies the external binaries moomux shells out to are on
// $PATH. `make install`/`make run` check tmux/git via check-deps, but
// Homebrew and `go install` users bypass the Makefile entirely, so we check
// again here and fail with an actionable message instead of a raw exec error
// the first time a tmux/git call happens.
func checkDeps() error {
	var missing []string
	for _, bin := range []string{"tmux", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			missing = append(missing, bin)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf(
		"moomux: missing required dependencies: %s\n\nInstall with:\n  macOS:  brew install %s\n  Ubuntu: sudo apt install %s\n  Fedora: sudo dnf install %s",
		strings.Join(missing, ", "), strings.Join(missing, " "), strings.Join(missing, " "), strings.Join(missing, " "),
	)
}

// saveConfig persists cfg, logging (rather than silently swallowing) any
// failure — cfg.TmuxSetupAsked/AutoTmuxAsked being lost here would reopen
// the first-run prompts on every subsequent launch.
func saveConfig(cfgPath string, cfg *config.Config) {
	// Reload before writing, the same way every App mutator does: both
	// callers reached here through a blocking stdin prompt, so cfg is
	// whatever was on disk when moomux started plus these three flags.
	// Saving that verbatim used to be a harmless last-writer-wins over a
	// project definition or two; it would now also erase a whole global
	// folder table another moomux process created while the prompt sat
	// there waiting for an answer.
	//
	// Reload replaces the struct wholesale, so carry the flags across it —
	// they are the only thing these callers changed in memory, and losing
	// them is precisely the reopened-prompt bug this function exists to
	// prevent.
	asked, autoTmux, autoAsked := cfg.TmuxSetupAsked, cfg.AutoTmux, cfg.AutoTmuxAsked
	if err := config.Reload(cfgPath, cfg); err != nil {
		slog.Error("config reload failed, saving anyway", "path", cfgPath, "err", err)
	}
	cfg.TmuxSetupAsked, cfg.AutoTmux, cfg.AutoTmuxAsked = asked, autoTmux, autoAsked
	if err := config.Save(cfgPath, cfg); err != nil {
		slog.Error("config save failed", "path", cfgPath, "err", err)
	}
}

// promptTmuxSetup offers, on first run only, to append moomux's recommended
// settings (mouse support, passthrough, scrollback, 1-indexed panes — see
// README.md) to ~/.tmux.conf. It always marks cfg.TmuxSetupAsked so this
// never runs again regardless of the answer, and saves that immediately so a
// crash or Ctrl-C right after can't reopen the prompt on every launch.
// Skipped entirely on a non-interactive stdin (e.g. CI, piped input), which
// is treated the same as declining.
func promptTmuxSetup(stdin *bufio.Reader, cfg *config.Config, cfgPath string) {
	path := tmuxconf.Path()
	cfg.TmuxSetupAsked = true

	if tmuxconf.AlreadyApplied(path) {
		saveConfig(cfgPath, cfg)
		return
	}
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		saveConfig(cfgPath, cfg)
		return
	}

	fmt.Printf("moomux launches plain tmux sessions, so mouse support, clickable/scrollable\n")
	fmt.Printf("panes, and a larger scrollback come from your own tmux config. Add this to\n%s?\n", path)
	fmt.Print(tmuxconf.Snippet)
	fmt.Print("Add it now? [y/N] ")

	answer := ""
	if line, err := stdin.ReadString('\n'); err == nil {
		answer = strings.ToLower(strings.TrimSpace(line))
	}

	if answer == "y" || answer == "yes" {
		if err := tmuxconf.Apply(path); err != nil {
			fmt.Fprintln(os.Stderr, "moomux: could not update", path+":", err)
		} else {
			fmt.Println("Added — reload an open tmux session with: tmux source-file", path)
		}
	} else {
		fmt.Println("Skipped. Add it later from README.md's \"Recommended tmux config\" section.")
	}
	fmt.Println()

	saveConfig(cfgPath, cfg)
}

// promptAutoTmux offers, on first run only, to always relaunch moomux
// inside a dedicated tmux session ("moomux") from now on. Like
// promptTmuxSetup, it always marks cfg.AutoTmuxAsked and saves immediately
// so the prompt never reappears, and is skipped on a non-interactive stdin.
func promptAutoTmux(stdin *bufio.Reader, cfg *config.Config, cfgPath string) {
	cfg.AutoTmuxAsked = true

	if !isatty.IsTerminal(os.Stdin.Fd()) {
		saveConfig(cfgPath, cfg)
		return
	}

	fmt.Println("moomux can always start inside its own tmux session (attaching to one named")
	fmt.Println("\"moomux\" if it already exists), so it survives closing your terminal.")
	fmt.Print("Always start moomux inside tmux? [y/N] ")

	answer := ""
	if line, err := stdin.ReadString('\n'); err == nil {
		answer = strings.ToLower(strings.TrimSpace(line))
	}

	if answer == "y" || answer == "yes" {
		cfg.AutoTmux = true
		fmt.Println("Enabled. Change any time by editing auto_tmux in", cfgPath)
	} else {
		fmt.Println("Skipped. Enable later by setting auto_tmux = true in", cfgPath)
	}
	fmt.Println()

	saveConfig(cfgPath, cfg)
}

// relaunchInTmux replaces the current process with `tmux new-session -A -s
// moomux <self>`, attaching to an existing "moomux" session or creating one.
// checkDeps has already verified tmux is on $PATH by the time this runs.
func relaunchInTmux() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	return syscall.Exec(tmuxBin, []string{"tmux", "new-session", "-A", "-s", "moomux", self}, os.Environ())
}

// newApp loads config/session state and wires up an App, with logging
// pointed at moomux.log. Shared by the TUI (run) and the non-interactive
// spawn subcommand — neither the tmux-setup/auto-tmux first-run prompts nor
// relaunchInTmux belong in the non-interactive path, so those stay in run().
func newApp() (*app.App, error) {
	home, _ := os.UserHomeDir()
	cfgPath := config.DefaultPath()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("load config %s: %w", cfgPath, err)
	}

	store := &session.Store{Path: session.DefaultPath()}
	if err := store.Load(); err != nil {
		return nil, fmt.Errorf("load sessions: %w", err)
	}

	setupLogging()

	tmuxClient := tmux.New()
	tmuxClient.TerminalObserver, err = os.Executable()
	if err != nil {
		slog.Warn("could not locate terminal status observer", "err", err)
	}
	// moomux itself commonly runs inside a long-lived "moomux" tmux session
	// (see relaunchInTmux); without this, that session's copy of
	// MOSHI_CLIENT can get stuck at whatever it was on first attach and
	// never reflect a later, different connection. Best-effort: a failure
	// here shouldn't block startup.
	if err := tmuxClient.EnsureEnvRefresh(); err != nil {
		slog.Warn("tmux EnsureEnvRefresh failed", "err", err)
	}

	a := &app.App{
		Cfg:          cfg,
		CfgPath:      cfgPath,
		Store:        store,
		Tmux:         tmuxClient,
		Git:          gitwt.New(),
		PR:           prstatus.New(),
		WorktreeRoot: app.WorktreeRootDefault(),
		ModelsPath:   usage.ModelsPath(home),
	}
	a.InstallKnownCommands()
	return a, nil
}

// startAgentUsage starts agent-usage's Homebrew service once, the first time
// moomux finds it installed (moomux's formula depends on it) but its
// file not yet written. Homebrew installs a dependency but can't start its
// service, and until it runs there is no usage and no model or thinking list.
// marker records the attempt, so a service the user later stops on purpose
// stays stopped. Best-effort and in the background: a failure only logs, and
// leaves no marker, so the next launch tries again.
func startAgentUsage(path, marker string) {
	if !agentUsageNeedsStart(runtime.GOOS, systemdRunning(), path, marker, exec.LookPath) {
		return
	}
	go func() {
		if out, err := exec.Command("brew", "services", "start", "agent-usage").CombinedOutput(); err != nil {
			slog.Warn("brew services start agent-usage failed", "err", err, "output", strings.TrimSpace(string(out)))
			return
		}
		if err := recordAgentUsageStart(marker); err != nil {
			slog.Warn("record agent-usage start", "err", err)
		}
	}()
}

// recordAgentUsageStart writes startAgentUsage's marker. A fresh install has
// no config dir until a project is added, and without the marker every
// launch would start the service again.
func recordAgentUsageStart(marker string) error {
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0o644)
}

// agentUsageMarker is startAgentUsage's marker, next to config.toml.
func agentUsageMarker() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "agent-usage-started")
}

// agentUsageNeedsStart is startAgentUsage's check: macOS, or Linux with
// systemd running (brew services needs it; WSL often lacks it), never
// started before (no marker), no usage file yet, and agent-usage installed
// by the same Homebrew as brew. agent-usage installed some other way isn't
// a brew service, and starting one would fail on every launch.
func agentUsageNeedsStart(goos string, systemd bool, path, marker string, lookPath func(string) (string, error)) bool {
	if goos != "darwin" && (goos != "linux" || !systemd) {
		return false
	}
	for _, f := range []string{path, marker} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			return false
		}
	}
	agentUsage, err := lookPath("agent-usage")
	if err != nil {
		return false
	}
	brew, err := lookPath("brew")
	return err == nil && filepath.Dir(agentUsage) == filepath.Dir(brew)
}

// systemdRunning is sd_booted(3): systemd is the init system.
func systemdRunning() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

// setupLogging points slog at ~/.local/share/moomux/moomux.log. It must run
// on every path that renders a TUI, not just the ones that build a local
// core: the front end logs too (terminalBackend's open/close failures,
// tui.New's client-config read), and with the default stderr handler those
// lines are written straight over the alt-screen UI. Attaching to a running
// serve skips newApp entirely, which is how that became the default path.
//
// Once, because run() calls it before deciding whether to attach and newApp
// calls it for every other entry point; without the guard the fall-through
// path opens the file twice and leaks the first descriptor.
var loggingOnce sync.Once

func setupLogging() {
	loggingOnce.Do(func() {
		home, _ := os.UserHomeDir()
		logDir := filepath.Join(home, ".local", "share", "moomux")
		_ = os.MkdirAll(logDir, 0o700)
		logPath := filepath.Join(logDir, "moomux.log")
		if lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			slog.SetDefault(slog.New(slog.NewTextHandler(lf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		} else {
			slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
		}
	})
}

// runSpawn implements `moomux spawn`: create a session (worktree + tmux +
// agent, same as the TUI's "new session" action) and, if -prompt is given,
// type it into the agent's pane as its first task. Fire-and-forget — it
// prints the new tmux session name and exits without waiting on the agent.
// explicitFlagOverride returns a pointer to value if name was explicitly
// passed on fs's command line, or nil if it was left at its default — so a
// caller like CreateSession's dangerous can tell "explicitly false" apart
// from "not set, use the project's own default", which a plain bool can't.
func explicitFlagOverride(fs *flag.FlagSet, name string, value bool) *bool {
	var override *bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			v := value
			override = &v
		}
	})
	return override
}

// spawnArgs is runSpawn's parsed command line, split out so the flag-to-request
// mapping is testable without an App.
type spawnArgs struct {
	list            bool
	req             session.CreateRequest
	peers, contract string
}

func parseSpawn(args []string) (spawnArgs, error) {
	fs := flag.NewFlagSet("spawn", flag.ExitOnError)
	project := fs.String("project", "", "project name (required; run -list to see configured projects)")
	name := fs.String("name", "", "session name (derived from -branch, else -prompt, else random, if omitted); a leading Linear key is dropped when it is the session's ticket, unless -peers is given")
	agent := fs.String("agent", "", "agent override (claude, codex, opencode, antigravity; \"agy\" is accepted as an alias)")
	openCodeAgent := fs.String("opencode-agent", "", "OpenCode primary agent ID for the new session")
	model := fs.String("model", "", "model override (e.g. sonnet; for OpenCode use provider/model or, on v2, provider/model#variant)")
	thinking := fs.String("thinking", "", "thinking/reasoning level: for codex, a real -c model_reasoning_effort value (minimal, low, medium, high, xhigh); for claude, --effort (low, medium, high, xhigh, max); for antigravity, --effort (low, medium, high), which agy accepts only when no -model is given; for opencode, a phrase prepended to -prompt (e.g. think, think hard, ultrathink) — no effect there without -prompt")
	dangerous := fs.Bool("dangerous", false, "run the agent with its permission-skipping flag (claude/antigravity: --dangerously-skip-permissions, codex: --yolo)")
	branch := fs.String("branch", "", "existing branch to check out, instead of creating a new one")
	base := fs.String("base", "", "branch to cut the new branch from (default: the project's base branch)")
	ticket := fs.String("ticket", "", "ticket URL to attach to the session")
	pr := fs.String("pr", "", "pull request URL to attach to the session")
	folder := fs.String("folder", "", "folder to file the session under (created if it doesn't exist yet)")
	prompt := fs.String("prompt", "", "initial prompt to type into the new session's agent pane")
	peers := fs.String("peers", "", "comma-separated names of the sessions this one has to agree with; appends the coordination rules from docs/multi-repo-sessions.md to -prompt (needs -contract)")
	contract := fs.String("contract", "", "path (or URL) of the shared contract the -peers sessions work to")
	list := fs.Bool("list", false, "list configured project names and exit")
	// -background is an undocumented no-op (spawn never opens a terminal).
	// Dropped before parsing so it stays out of -h but scripts passing it work.
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "-background" || a == "--background" })
	if err := fs.Parse(args); err != nil {
		return spawnArgs{}, err
	}
	if fs.NArg() > 0 {
		return spawnArgs{}, fmt.Errorf("spawn: unexpected argument %q (flags only; put multi-word values in quotes)", fs.Arg(0))
	}
	// Peers address each other by the names the coordinator chose.
	if *peers == "" {
		*name = app.NameWithoutTicket(*name, *ticket, *prompt)
	}
	return spawnArgs{
		list: *list, peers: *peers, contract: *contract,
		req: session.CreateRequest{
			Project: *project, Name: *name, Agent: *agent, Branch: *branch, BaseBranch: *base, Ticket: *ticket, PR: *pr,
			Model: *model, OpenCodeAgent: *openCodeAgent, Thinking: *thinking, Prompt: *prompt, AutoSubmit: *prompt != "",
			Dangerous: explicitFlagOverride(fs, "dangerous", *dangerous), Spawned: true, Folder: *folder,
		},
	}, nil
}

func runSpawn(args []string) error {
	sa, err := parseSpawn(args)
	if err != nil {
		return err
	}
	list, req := sa.list, sa.req

	if list {
		a, err := newApp()
		if err != nil {
			return err
		}
		for _, name := range a.Cfg.OrderedProjectNames() {
			fmt.Println(name)
		}
		return nil
	}

	if req.Project == "" {
		return fmt.Errorf("spawn: -project is required (run 'moomux spawn -list' to see configured projects)")
	}

	a, err := newApp()
	if err != nil {
		return err
	}

	// The coordinator is whoever runs spawn. Best-effort: outside a moomux
	// session the rules fall back to "the session that spawned you".
	var coordinator string
	if sa.peers != "" {
		if s, err := currentSession(a); err == nil {
			coordinator = s.Name
		}
	}
	if req.Prompt, err = coordinatedPrompt(req.Prompt, sa.peers, sa.contract, coordinator); err != nil {
		return fmt.Errorf("spawn: %w", err)
	}

	// One call, the same one the TUI makes: composing the first prompt and
	// deciding what to do with the thinking level are the core's, so spawn
	// and the TUI can't disagree about them. They used to — this path
	// applied the thinking prefix by hand and never stored the prompt on
	// the session at all, so a spawned session showed no prompt in the list.
	req.AutoSubmit = req.Prompt != ""
	s, report, err := a.CreateSessionReport(req)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	// stderr, not stdout: stdout's contract here is the tmux session name a
	// caller reads, and a hint is a warning about something that degraded
	// (a PR tag that didn't attach, a terminal that didn't open) rather than
	// part of that output.
	if report.Hint != "" {
		fmt.Fprintln(os.Stderr, "moomux:", report.Hint)
	}
	fmt.Println(s.TmuxSession)
	// A prompt that never landed is a failure for this command even though
	// the session itself is fine: spawn is fire-and-forget, so the exit
	// status is the only place a caller finds out its agent is sitting there
	// with no task. The session name is printed first, so a caller that
	// wants to attach and fix it by hand still has it.
	if report.PromptErr != nil {
		return fmt.Errorf("send prompt: %w (session %s was created but needs attention: tmux attach -t %s)",
			report.PromptErr, s.TmuxSession, s.TmuxSession)
	}
	return nil
}

// runTag implements `moomux tag`: attach a ticket and/or PR URL to the
// current session. Flags left unset keep the session's existing value; a
// flag passed with an empty value (-ticket=) clears it. Called with neither
// flag set, it just prints the session's current ticket/PR instead of
// erroring, so an agent can check what's already tracked before deciding
// whether it needs to go find a link.
func runTag(args []string) error {
	fs := flag.NewFlagSet("tag", flag.ExitOnError)
	fs.String("ticket", "", "ticket URL to attach (kept as-is if omitted, cleared if empty)")
	fs.String("pr", "", "pull request URL to attach (kept as-is if omitted, cleared if empty)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("tag: unexpected argument %q (use -ticket or -pr)", fs.Arg(0))
	}

	a, err := newApp()
	if err != nil {
		return err
	}
	s, err := currentSession(a)
	if err != nil {
		return fmt.Errorf("tag: %w", err)
	}

	ticket, pr, ok := tagsFromFlags(fs, s)
	if !ok {
		fmt.Printf("ticket: %s\npr: %s\n", orNone(s.Ticket), orNone(s.PR))
		return nil
	}
	if _, err := a.SetSessionTags(s.ID, ticket, pr); err != nil {
		return fmt.Errorf("tag: %w", err)
	}
	fmt.Println("tagged " + s.Name)
	return nil
}

// tagsFromFlags returns the tags fs asks for on top of s's: a flag that was
// passed wins even when empty, which is how a tag is cleared; one left out
// keeps s's value. ok is false when neither flag was passed.
func tagsFromFlags(fs *flag.FlagSet, s session.Session) (ticket, pr string, ok bool) {
	ticket, pr = s.Ticket, s.PR
	fs.Visit(func(f *flag.Flag) {
		ok = true
		switch f.Name {
		case "ticket":
			ticket = f.Value.String()
		case "pr":
			pr = f.Value.String()
		}
	})
	return ticket, pr, ok
}

// orNone renders an empty tag value as "none" for `moomux tag`'s status
// output, rather than a blank line that reads as an error.
func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

const moveUsage = `Usage: moomux move -folder <folder> [<session>...]

File sessions under a folder, creating it if it doesn't exist yet. An empty
name (-folder '') moves them back to the top level. <session> is a session
name, its project:name ID, or its tmux session name; with none, it moves the
session this command runs in. Running agents are not interrupted. Flags go
before the names.

`

// parseMoveArgs reads `moomux move`'s arguments without touching any session.
// -folder has to be passed, even if empty: empty means the top level, so
// leaving it out can't mean the same thing.
func parseMoveArgs(args []string, out io.Writer) (folder string, names []string, err error) {
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&folder, "folder", "", "folder to move the sessions into (created if it doesn't exist yet; empty for the top level)")
	fs.Usage = func() {
		fmt.Fprint(out, moveUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}
	passed := false
	fs.Visit(func(*flag.Flag) { passed = true })
	if !passed {
		return "", nil, errors.New("move: -folder is required, before any session names (run 'moomux move -h')")
	}
	return folder, fs.Args(), nil
}

// moveTargets resolves every name before anything moves, so a typo in one
// moves none of them. No names means the caller's own session.
func moveTargets(a *app.App, names []string) ([]session.Session, error) {
	if len(names) == 0 {
		s, err := currentSession(a)
		return []session.Session{s}, err
	}
	targets := make([]session.Session, 0, len(names))
	for _, name := range names {
		s, err := sessionByName(a.Store.All(), name)
		if err != nil {
			return nil, err
		}
		targets = append(targets, s)
	}
	return targets, nil
}

// runMove implements `moomux move`. It goes through a running `moomux serve`
// when there is one: folders live in config, which a core re-reads only when
// it writes, so a folder created or emptied behind its back would stay
// missing from, or lingering in, every front end's folder list.
func runMove(folder string, names []string) error {
	a, err := newApp()
	if err != nil {
		return err
	}
	targets, err := moveTargets(a, names)
	if err != nil {
		return fmt.Errorf("move: %w", err)
	}
	var core tui.Backend = a
	home, _ := os.UserHomeDir()
	if c, _, _, err := connect(ipc.DefaultSocket(home)); err == nil {
		core = c
	}
	for _, s := range targets {
		moved, err := core.SetSessionFolder(s.ID, folder)
		if err != nil {
			return fmt.Errorf("move %s: %w", s.ID, err)
		}
		if moved.Folder == "" {
			fmt.Printf("moved %s to the top level\n", s.ID)
		} else {
			fmt.Printf("moved %s to %s\n", s.ID, moved.Folder)
		}
	}
	return nil
}

const parkUsage = `Usage: moomux park <session>
       moomux park --self

Stop a session's tmux and close its terminal tab, keeping its worktree and
branch (same as 'x' in the TUI). <session> is a session name, its
project:name ID, or its tmux session name. The session this command runs in
can only be parked with --self, which is what /kill runs.

`

// parseParkArgs reads `moomux park`'s arguments without touching any session:
// exactly one of a session name or --self. Anything else, -h included, is an
// error (flag.ErrHelp for -h), so an agent reading the options or making a
// typo parks nothing. Agents have parked themselves running
// `moomux park --help` back when park ignored its arguments.
func parseParkArgs(args []string, out io.Writer) (name string, self bool, err error) {
	fs := flag.NewFlagSet("park", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.BoolVar(&self, "self", false, "park the session this command is running in")
	fs.Usage = func() {
		fmt.Fprint(out, parkUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return "", false, err
	}
	switch {
	case fs.NArg() > 1:
		return "", false, fmt.Errorf("park: expected one session name, got %q (flags go before the name)", fs.Args())
	case self && fs.NArg() == 1:
		return "", false, errors.New("park: give a session name or --self, not both")
	case !self && fs.NArg() == 0:
		return "", false, errors.New("park: name the session to park, or pass --self to park this one (run 'moomux park -h')")
	}
	return fs.Arg(0), self, nil
}

// parkTarget picks the session `moomux park` acts on. --self is the
// caller's own session, found the way `moomux tag` finds it. A name is
// matched against IDs, tmux names, then session names, and never resolves
// to the caller's own session: parking that kills whoever ran the command,
// so it takes --self. That holds for every session --self would pick, so a
// pane-less shell whose cwd is in the named worktree is refused too.
func parkTarget(a *app.App, name string, self bool) (session.Session, error) {
	if self {
		return currentSession(a)
	}
	s, err := sessionByName(a.Store.All(), name)
	if err != nil {
		return session.Session{}, err
	}
	if own, err := currentSession(a); err == nil && own.ID == s.ID {
		return session.Session{}, fmt.Errorf("%s is the session this command is running in; pass --self to park it", s.ID)
	}
	return s, nil
}

// sessionByName finds the one session name names: its project:name ID or
// tmux session name, else its bare name, which must be unique. It reads
// nothing about the caller ($TMUX, cwd), so it can't pick the caller's own
// session by accident.
func sessionByName(all []session.Session, name string) (session.Session, error) {
	var matches []session.Session
	for _, s := range all {
		if s.ID == name || s.TmuxSession == name {
			return s, nil
		}
		if s.Name == name {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 0:
		return session.Session{}, fmt.Errorf("no moomux session named %q", name)
	case 1:
		return matches[0], nil
	default:
		ids := make([]string, len(matches))
		for i, s := range matches {
			ids[i] = s.ID
		}
		return session.Session{}, fmt.Errorf("%q matches several sessions (%s); use its project:name ID", name, strings.Join(ids, ", "))
	}
}

const reopenUsage = `Usage: moomux reopen [-prompt <text>] <session>

Reopen a parked session: start its tmux session again in the same worktree
and resume the agent's last conversation, the same revive as Enter on a
parked session in the TUI. Like spawn, it opens no terminal window: the
session shows as live in moomux's front ends, ready to attach. <session> is
a session name, its project:name ID, or its tmux session name. Flags go
before the name.

`

// parseReopenArgs reads `moomux reopen`'s arguments without touching any
// session: exactly one session name. -h is flag.ErrHelp, so reading the
// options reopens nothing (park --help used to park its caller).
func parseReopenArgs(args []string, out io.Writer) (name, prompt string, err error) {
	fs := flag.NewFlagSet("reopen", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&prompt, "prompt", "", "message to type into the resumed agent once it is ready")
	fs.Usage = func() {
		fmt.Fprint(out, reopenUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return "", "", err
	}
	if fs.NArg() != 1 {
		return "", "", fmt.Errorf("reopen: expected one session name, got %q (flags go before the name; run 'moomux reopen -h')", fs.Args())
	}
	return fs.Arg(0), prompt, nil
}

// reopenTarget picks the parked session `moomux reopen` acts on, by name
// only. A name that matches nothing, or a session whose tmux is running,
// fails with the parked sessions listed, so a caller can find the right one.
func reopenTarget(a *app.App, name string) (session.Session, error) {
	live := a.Tmux.LiveSessions()
	s, err := sessionByName(a.Store.All(), name)
	if err == nil && live[s.TmuxSession] {
		err = fmt.Errorf("%s is not parked (tmux session %s is running)", s.ID, s.TmuxSession)
	}
	if err == nil {
		return s, nil
	}
	var parked []string
	for _, p := range a.Store.All() {
		if !live[p.TmuxSession] && !p.Archived {
			parked = append(parked, "  "+p.ID)
		}
	}
	if len(parked) == 0 {
		return session.Session{}, fmt.Errorf("%w; no sessions are parked", err)
	}
	return session.Session{}, fmt.Errorf("%w; parked sessions:\n%s", err, strings.Join(parked, "\n"))
}

// runReopen implements `moomux reopen` with the TUI's revive, App.EnsureTmux
// (its conversationCommand resumes the agent), in-process like `moomux park`;
// App's lifecycle lock is cross-process, so a running `moomux serve` stays
// consistent and picks the session up on its next poll. No terminal: an
// agent's pane names whatever emulator it was started from, not the front
// end the user is in (the desktop app attaches on its own), so like spawn it
// leaves attaching to them.
func runReopen(name, prompt string) error {
	a, err := newApp()
	if err != nil {
		return err
	}
	s, err := reopenTarget(a, name)
	if err != nil {
		return fmt.Errorf("reopen: %w", err)
	}
	hint, err := a.EnsureTmux(s.ID)
	if err != nil {
		return fmt.Errorf("reopen: %w", err)
	}
	if hint != "" {
		fmt.Fprintln(os.Stderr, "moomux:", hint)
	}
	// EnsureTmux may have migrated the tmux name.
	if updated, ok := a.Store.Get(s.ID); ok {
		s = updated
	}
	fmt.Println(s.TmuxSession)
	// Spawn's prompt delivery: waits for the agent's pane, pastes, submits.
	if err := a.StartFirstPrompt(s.TmuxSession, prompt, true); err != nil {
		return fmt.Errorf("send prompt: %w (session %s was reopened but needs attention: tmux attach -t %s)",
			err, s.TmuxSession, s.TmuxSession)
	}
	return nil
}

// runPark implements `moomux park`: stop the tmux session and close its
// terminal tab (if any) for the session parkTarget picks. With --self it is
// the CLI backend for the /kill slash command
// (internal/claudehook.EnsureKillCommand), invoked from the agent's own
// pane. The worktree, branch, and moomux list entry are left intact so the
// session can be reopened later — see App.KillTmux's doc comment.
//
// Closing the current terminal tab terminates the process group that invoked
// this command before it can kill tmux. Run the actual park operation in a
// new session so it survives the tab closing long enough to finish.
func runPark(name string, self bool) error {
	a, err := newApp()
	if err != nil {
		return err
	}
	s, err := parkTarget(a, name, self)
	if err != nil {
		return fmt.Errorf("park: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("park: resolve executable: %w", err)
	}
	cmd := newParkHelperCommand(executable, "__park-detached", s.ID)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("park: %w", err)
	}
	fmt.Println(parkNotice(s.Name))
	return nil
}

// parkNotice words the result as in progress: the detached worker has only
// been started, and it may still fail (its errors go to the log).
func parkNotice(name string) string { return "parking " + name + "…" }

// newParkHelperCommand leaves Stdin/Stdout/Stderr unset (-> /dev/null, see
// os/exec's Cmd docs) rather than inheriting this process's own: when the
// caller is a slash command like /kill, this process's stdout is a pipe the
// host CLI reads to capture command output, not the pane's tty. Inheriting
// that pipe into a detached helper ties its lifetime to the pipe staying
// open, which defeats the whole point of detaching it from the pane it's
// about to kill — the read side blocking on/timing out waiting for EOF can
// tear the helper down before it reaches CloseTab.
func newParkHelperCommand(executable, subcommand, id string) *exec.Cmd {
	cmd := exec.Command(executable, subcommand, id)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// runParkDetached is the first of two detachment layers and deliberately
// does no park work itself. Setsid shields it from the SIGHUP a killed tmux
// session's pty delivers to the pane's foreground process group, but not
// from a supervisor that reaps its own descendants by walking the process
// tree rather than relying on that signal — e.g. a host CLI like Claude
// Code cleaning up whatever /kill spawned once the shell command that ran
// it is gone. Setsid changes this process's session, not its place in that
// tree: it's still a child of `moomux park`, which is still a child of the
// pane being killed.
//
// So instead of parking here, this starts a second Setsid'd child
// (__park-worker) with Start (not Run) and returns immediately without
// waiting on it. The moment this process exits, the OS reparents that
// child away to init/launchd — off the tree entirely — before the
// supervisor's cleanup has a real chance to reach it.
func runParkDetached(id string) error {
	executable, err := os.Executable()
	if err != nil {
		slog.Error("park-detached: resolve executable failed", "id", id, "err", err)
		return err
	}
	if err := newParkHelperCommand(executable, "__park-worker", id).Start(); err != nil {
		slog.Error("park-detached: start worker failed", "id", id, "err", err)
		return err
	}
	return nil
}

// runParkWorker does the actual park operation — see runParkDetached's doc
// comment for why it runs a step further removed from `moomux park` than
// the process that started it. Its stderr is /dev/null too (same reasoning
// as runPark), so a failure here is otherwise invisible — log it.
func runParkWorker(id string) error {
	a, err := newApp()
	if err != nil {
		slog.Error("park-worker: load app failed", "id", id, "err", err)
		return err
	}
	if err := parkSession(a, id); err != nil {
		slog.Error("park-worker: kill tmux failed", "id", id, "err", err)
		return fmt.Errorf("park: %w", err)
	}
	return nil
}

// parkSession kills the session's tmux and closes the terminal tab it was
// in. Through the wrapper, because the core does neither half of the tab
// work (see terminalBackend) — split out from runParkWorker, which can't be
// tested, so that the part that can be is.
func parkSession(core tui.Backend, id string) error {
	return newTerminalBackend(core).KillTmux(id)
}

// runReseed implements `moomux reseed`: re-run the worktree-create
// userscripts for whichever moomux session we're currently running in, with
// MOOMUX_FORCE=1 so they redo setup they'd otherwise skip as already done
// (e.g. wt-moomux-hook.sh passing --force through to wt-seed-env.sh to
// re-copy template files after they changed). Warnings a script prints
// (including a normal "skipping ..." kind of notice) are surfaced the same
// way session creation surfaces them: printed, not treated as failure.
func runReseed() error {
	a, err := newApp()
	if err != nil {
		return err
	}
	s, err := currentSession(a)
	if err != nil {
		return fmt.Errorf("reseed: %w", err)
	}
	for _, w := range a.ReseedWorktree(s) {
		fmt.Println(w)
	}
	fmt.Println("reseeded " + s.Name)
	return nil
}

// currentSession prefers the caller's pane because a shell can cd into a
// sibling worktree. Tool shells with missing, stale, or unmanaged panes
// identify their session by the worktree containing their cwd.
func currentSession(a *app.App) (session.Session, error) {
	if name, err := a.Tmux.CurrentSessionName(); err == nil {
		if s, ok := a.SessionForTmuxName(name); ok {
			return s, nil
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return session.Session{}, fmt.Errorf("no moomux session found for the calling pane; cannot read working directory: %w", err)
	}
	s, ok := a.SessionForPath(cwd)
	if !ok {
		return session.Session{}, fmt.Errorf("no moomux session found for the calling pane or working directory %q", cwd)
	}
	return s, nil
}

func run() error {
	home, _ := os.UserHomeDir()

	// Prefer a running `moomux serve` over starting a second core. Two
	// cores over one config.toml is how the terminal TUI and the Mac app
	// drifted apart: each held its own in-memory config and only re-read
	// the file when it wrote to it (App.Sessions calls Store.Reload on
	// every read, which is why the session list stayed in step and nothing
	// else did). Attaching instead means one core, many front ends, and the
	// snapshot stream — config included, see sessionview.Snapshot.Cfg —
	// keeps them all on the same answer.
	//
	// No serve running is not an error: fall through and be the core, which
	// is what moomux has always done. Deliberately *not* starting one — a
	// tool that spawns a background daemon the user didn't ask for owns a
	// lifecycle it has no way to explain.
	// Before the branch: both paths render a TUI, and a TUI that logs to
	// stderr writes over its own alt screen.
	setupLogging()

	if c, cfg, agentOptions, err := connect(ipc.DefaultSocket(home)); err == nil {
		// Both of these are about the terminal *this* process is sitting
		// in, so they belong to the front end and can't be inherited from
		// the core: a serve started by launchd is a different pane, and on
		// this path newApp — which does them for every other entry point —
		// never runs.
		if err := tmux.New().EnsureEnvRefresh(); err != nil {
			slog.Warn("tmux EnsureEnvRefresh failed", "err", err)
		}
		autoRelaunchInTmux(cfg)
		return runProgram(cfg, c, agentOptions, c)
	}

	a, err := newApp()
	if err != nil {
		return err
	}
	go a.EmptyTrash()
	// Only as the core: a TUI attached to `moomux serve` leaves this to it,
	// or both could run brew services start at once.
	startAgentUsage(usage.DefaultPath(home), agentUsageMarker())
	cfg, cfgPath := a.Cfg, a.CfgPath
	// Shared across both prompts: a fresh bufio.Reader per prompt can read
	// ahead past its own newline, silently discarding a fast/pasted second
	// answer meant for the next prompt.
	//
	// Only on this path: both prompts write config.toml directly, which is
	// the one thing a front end attached to somebody else's core must never
	// do. They are first-run setup for a machine that owns its core anyway.
	stdin := bufio.NewReader(os.Stdin)

	if !cfg.TmuxSetupAsked {
		promptTmuxSetup(stdin, cfg, cfgPath)
	}
	if !cfg.AutoTmuxAsked {
		promptAutoTmux(stdin, cfg, cfgPath)
	}
	autoRelaunchInTmux(cfg)

	return runProgram(cfg, a, a.AgentOptions(), buildSource(a, home))
}

// autoRelaunchInTmux re-execs this process inside moomux's own tmux session
// when the user asked for that. A front-end concern even though the setting
// lives in core config: it is about the terminal this process is sitting in,
// so it runs on both the local and the attached path.
func autoRelaunchInTmux(cfg *config.Config) {
	if cfg.AutoTmux && os.Getenv("TMUX") == "" {
		if err := relaunchInTmux(); err != nil {
			fmt.Fprintln(os.Stderr, "moomux: could not start inside tmux:", err)
		}
	}
}

// connect dials a running `moomux serve` and fetches the two things the TUI
// needs before it can start. The first call doubles as the liveness probe —
// a socket file left behind by a dead serve refuses the connection rather
// than answering — so callers branch on the error rather than stat'ing the
// path, which would race and would believe a stale file.
func connect(sock string) (*ipc.Client, *config.Config, []config.AgentOption, error) {
	// Bounded, and on a throwaway client: a serve that is listening but
	// wedged — another front end holding App.cfgMu through a `git worktree
	// add`, say — would otherwise leave the user staring at a blank
	// terminal with no message and no fall-back to a local core. The client
	// we hand back carries no deadline, because the real calls behind it
	// (CreateSession most of all) are legitimately slow.
	probe := &ipc.Client{Socket: sock, Timeout: connectProbeTimeout}
	cfg, err := probe.Config()
	if err != nil {
		return nil, nil, nil, err
	}
	agentOptions, err := probe.AgentOptions()
	if err != nil {
		return nil, nil, nil, err
	}
	return &ipc.Client{Socket: sock}, cfg, agentOptions, nil
}

// connectProbeTimeout bounds each of connect's two probe calls. Long enough
// that a busy-but-healthy serve still answers, short enough that a wedged
// one doesn't read as a hang.
const connectProbeTimeout = 3 * time.Second

// runProgram drives the TUI against any core + view source, so the local
// (*app.App) path and the socket-backed (*ipc.Client) path share one setup.
//
// The core is wrapped here rather than by each caller: a TUI has a terminal
// and the core does not open one (see terminalBackend), so there is no
// correct way to run one unwrapped, and a wiring step that can be forgotten
// at a call site shouldn't exist.
func runProgram(cfg *config.Config, core tui.Backend, agentOptions []config.AgentOption, src sessionview.Source) error {
	b := newTerminalBackend(core)
	ctx, cancel := context.WithCancel(context.Background())
	statusCh := make(chan sessionview.Snapshot, 4)
	go src.Run(ctx, statusCh)

	tui.ApplySettings(cfg)
	m := tui.New(cfg, b, agentOptions, statusCh, cancel)
	m.Version = version
	m.UpdateSteps = updateSteps()
	m.Nudge = src.Nudge
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := p.Run(); err != nil {
		cancel()
		return err
	}
	cancel()
	if m.Relaunch {
		// The update may have just restarted the `brew services` core this
		// TUI was attached to. Exec'ing before it listens again would make
		// the new process's connect fail and fall back to being a second,
		// local core beside it.
		if c, ok := core.(*ipc.Client); ok {
			waitForCore(c.Socket, coreRestartTimeout)
		}
		self, err := os.Executable()
		if err != nil {
			return err
		}
		return syscall.Exec(self, os.Args, os.Environ())
	}
	return nil
}

// updateSteps is what u shows instead of updating, or "" for a Homebrew
// install, the only kind that can update itself.
func updateSteps() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	// Homebrew's bin/moomux is a symlink into the Cellar.
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return updateStepsFor(runtime.GOOS, exe, "/var/lib/dpkg/info")
}

func updateStepsFor(goos, exe, dpkgInfo string) string {
	switch {
	case isDebianInstall(goos, exe, dpkgInfo):
		return tui.DebUpdateSteps(runtime.GOARCH)
	case strings.Contains(exe, "/Cellar/moomux/"):
		return ""
	default:
		return tui.SourceUpdateSteps
	}
}

// isDebianInstall reports whether exe is the .deb's binary. dpkg's file list
// is checked as well, so a binary copied into /usr/bin by hand isn't taken
// for a package; it is "moomux:<arch>.list" if the package ever goes
// Multi-Arch.
func isDebianInstall(goos, exe, dpkgInfo string) bool {
	if goos != "linux" || exe != "/usr/bin/moomux" {
		return false
	}
	for _, pattern := range []string{"moomux.list", "moomux:*.list"} {
		if m, _ := filepath.Glob(filepath.Join(dpkgInfo, pattern)); len(m) > 0 {
			return true
		}
	}
	return false
}

// coreRestartTimeout bounds how long a relaunch waits for a restarted core.
const coreRestartTimeout = 15 * time.Second

// waitForCore polls sock until a core answers or timeout passes. Giving up
// is not fatal: the relaunched TUI then runs its own core, as it would with
// no serve at all.
// ponytail: launchctl bootout returns once the old serve is gone, so the
// first answer is the new one; if that ever stops holding, compare versions.
func waitForCore(sock string, timeout time.Duration) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, _, _, err := connect(sock); err == nil {
			return
		}
	}
}

// isSystemdService reports whether systemd started this process as a unit.
// INVOCATION_ID alone isn't enough: every descendant of a unit inherits it,
// including shells in GNOME Terminal (itself a user unit), where a
// hand-run `moomux serve` isn't a service.
func isSystemdService(invocationID, parent string) bool {
	return invocationID != "" && parent == "systemd"
}

// needsLoginShellPath reports whether this core was started by a service
// manager, whose fixed PATH has to be replaced by the login shell's. On
// macOS, launchd is pid 1 and the parent of every agent it starts (brew
// services included); a core run from a terminal has its shell as parent.
// A hand-run core orphaned to launchd also qualifies; the lookup then only
// re-adds the PATH it already has.
func needsLoginShellPath(systemd bool, goos string, ppid int) bool {
	return systemd || (goos == "darwin" && ppid == 1)
}

// parentComm is the parent process's name on Linux, or "".
func parentComm() string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", os.Getppid()))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// loginShellPath returns PATH as the user's interactive login shell sets
// it, or "" if that fails. prefix (a scope command line, or nil) runs first. Interactive, because nvm and Homebrew usually set
// PATH in ~/.bashrc or ~/.zshrc. Startup files may print or hang, so the
// value is marked and the shell gets a few seconds.
func loginShellPath(prefix []string, shell string) string {
	if shell == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	argv := append(slices.Clone(prefix), shell, "-lic", `printf '\n__MOOMUX_PATH__=%s\n' "$PATH"`)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	out, _ := cmd.Output()
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(line, "__MOOMUX_PATH__="); ok {
			return p
		}
	}
	return ""
}

// scopeWorks reports whether scope can run a command. A hung user bus must
// not keep the core from ever serving, hence the timeout.
func scopeWorks(scope []string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, scope[0], append(scope[1:], "true")...).Run() == nil
}

// runServe implements `moomux serve`: expose the orchestration core on a
// unix socket so a second front end (the TUI over -socket, or a native app)
// can drive it without linking any of this.
func runServe(args []string) error {
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	sock := fs.String("socket", ipc.DefaultSocket(home), "unix socket path to listen on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	usagePath := usage.DefaultPath(home)
	systemd := isSystemdService(os.Getenv("INVOCATION_ID"), parentComm())
	shellPath := needsLoginShellPath(systemd, runtime.GOOS, os.Getppid())
	pathReady := make(chan struct{})
	if systemd {
		// Restarting the unit (`u`, an upgrade) must not take tmux with it.
		// Tried once: where scopes can't be made (no user bus, say), plain
		// tmux beats failing every new session.
		scope := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect"}
		if scopeWorks(scope, 3*time.Second) {
			tmux.ServerScope = scope
		}
	}
	if shellPath {
		// A service's fixed PATH misses agents installed through nvm, npm,
		// Homebrew or ~/.local/bin (the brew services launchd plist sets
		// only /opt/homebrew and the system dirs). Take the PATH the user's
		// shell sets up, as a terminal would: alongside newApp, so slow
		// startup files cost less, and in systemd's scope, so anything they
		// start isn't the unit's. The socket opens only after it: a session
		// created on the service's PATH would report an nvm- or brew-installed agent as missing. loginShellPath's
		// timeout bounds the wait. agent-usage and brew may be on that PATH
		// only, so look for them after it.
		go func(scope []string) {
			if p := loginShellPath(scope, os.Getenv("SHELL")); p != "" {
				os.Setenv("PATH", p+string(os.PathListSeparator)+os.Getenv("PATH"))
			} else {
				slog.Warn("login shell PATH lookup failed; agents use the service's PATH", "shell", os.Getenv("SHELL"))
			}
			close(pathReady)
			startAgentUsage(usagePath, agentUsageMarker())
		}(tmux.ServerScope)
	} else {
		close(pathReady)
	}
	a, err := newApp()
	if err != nil {
		return err
	}
	go a.EmptyTrash()
	if !shellPath {
		startAgentUsage(usagePath, agentUsageMarker())
	}
	<-pathReady
	ln, err := ipc.Listen(*sock)
	if err != nil {
		return err
	}
	defer ln.Close()
	fmt.Fprintln(os.Stderr, "moomux: serving on", *sock)
	srv := &ipc.Server{
		Backend: a, Config: a.ConfigSnapshot, AgentOptions: a.AgentOptions,
		Source: buildSource(a, home), PaneCwd: a.Tmux.ActivePaneCwd, Panes: a.Tmux.Panes,
		RunningAgent: a.Tmux.RunningAgent, CodexPane: a.Tmux.CodexPane,
		SendPrompt: a.SendPrompt, PendingPrompt: a.PendingPrompt, SendKeys: a.SendKeys,
		SendText: a.SendText, Interrupt: a.Interrupt, Projects: a,
	}
	// The tailnet listener is a second front door onto the same handler, for
	// clients that cannot reach a unix socket (a phone). Its absence is
	// never fatal — no tailscale, a stopped daemon, a logged-out node — the
	// unix socket is what local clients use either way. It is retried in the
	// background, though: at login launchd starts this before Tailscale is up.
	// Off, it can still be turned on in this process, no restart, by a local
	// front end pairing a phone (`moomux pair`, the Mac app); Pair saves the
	// flag only once the listener is up. One Tailnet for both, so the port
	// is bound once.
	tn := &ipc.Tailnet{Srv: srv, ProxyPort: ipc.TailnetProxyPort}
	srv.Pair = func() (ipc.Pairing, error) {
		return tn.Pair(func() (bool, error) { return a.SetTailnetListen(true) })
	}
	if a.Cfg.TailnetListen {
		tn.Start()
	}
	return srv.Serve(ln)
}

// runRemote implements `moomux ui -socket`: the same TUI, driven entirely
// over the socket. Proves the boundary is complete — anything it can't do
// is a hole a native client would hit too.
func runRemote(args []string) error {
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	sock := fs.String("socket", ipc.DefaultSocket(home), "unix socket of a running `moomux serve`")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, cfg, agentOptions, err := connect(*sock)
	if err != nil {
		return fmt.Errorf("connect %s: %w (is `moomux serve` running?)", *sock, err)
	}
	return runProgram(cfg, c, agentOptions, c)
}

// buildSource wraps the raw agent watchers in the layer that turns their
// output into what a front end renders — effective state, labels, quips,
// git/PR status, recovered prompts — so the local TUI and every socket
// client read the identical thing rather than each deriving its own.
func buildSource(a *app.App, home string) *sessionview.Watcher {
	return &sessionview.Watcher{
		Core: a, Raw: buildWatcher(home), Home: home,
		Usage:   &usage.Reader{Path: usage.DefaultPath(home)},
		Agents:  a.AgentOptions,
		Version: version, WhatsNew: whatsnew.Load(version),
	}
}

func buildWatcher(home string) watcher.Watcher {
	return &watcher.MultiWatcher{Watchers: []watcher.Watcher{
		// Claude Code: JSON session files in ~/.claude/sessions/, plus the
		// transcripts that show a finished turn ended on a question.
		&watcher.DirWatcher{
			Dir:         filepath.Join(home, ".claude", "sessions"),
			Transcripts: filepath.Join(home, ".claude", "projects"),
		},
		// Codex: activity tracked in SQLite DB (~/.codex/state_N.sqlite),
		// plus needs-input markers from internal/codexhook's installed hooks.
		&watcher.SQLiteWatcher{
			DB:        filepath.Join(home, ".codex", "state_*.sqlite"),
			Query:     "SELECT cwd, MAX(updated_at_ms) FROM threads GROUP BY cwd",
			MarkerDir: codexhook.MarkerDir(home),
		},
		// OpenCode v1 and v2 can have sessions in the same database.
		// MultiWatcher merges activity from both. SQLiteWatcher treats a
		// missing table as empty on installations with just one schema.
		&watcher.SQLiteWatcher{
			DB:    prompt.OpenCodeDB(home),
			Query: "SELECT directory, MAX(time_updated) FROM session_v2 GROUP BY directory",
		},
		&watcher.SQLiteWatcher{
			DB:    prompt.OpenCodeDB(home),
			Query: "SELECT directory, MAX(time_updated) FROM session GROUP BY directory",
		},
		// Antigravity: activity tracked in SQLite DB (~/.gemini/antigravity-cli/conversation_summaries.db).
		//
		// No MarkerDir, so agy sessions only ever reach Working or Done —
		// never NeedsInput. Antigravity's hooks.json has exactly five events
		// (PreToolUse, PostToolUse, PreInvocation, PostInvocation, Stop) and
		// none of them fires when it puts an approval prompt on screen: the
		// prompt is raised *after* PreToolUse handlers return, and a handler
		// can only decide whether to ask, not observe that asking happened.
		// Nothing in conversation_summaries distinguishes it either —
		// not_fully_idle and status read the same mid-turn as at rest.
		//
		// Stop would close the gap the wrong way, for the reason
		// codexhook.EnsureHooks spells out: it fires at the end of every
		// turn, and NeedsInput outranks Done in the watcher's max-merge, so
		// every finished agy session would sit at needs-input until its next
		// message. Tried and reverted twice already; left as a known gap
		// rather than a third time.
		&watcher.SQLiteWatcher{
			DB: filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db"),
			// URIPaths: workspace_uris holds file:// URIs, percent-escaped;
			// SQLiteWatcher decodes them (see its field comment).
			//
			// The alias is "wt", not "path": json_each exposes its own `path`
			// column (the JSON path, always "$"), and GROUP BY binds to that
			// in preference to a SELECT alias — collapsing every worktree
			// into one group, so the watcher reported a single arbitrary path
			// carrying the MAX over all agy conversations.
			//
			// The active branch is bounded to the last 10 minutes because
			// not_fully_idle is only ever cleared by agy itself: parking a
			// busy session kills tmux mid-turn, leaving the row stuck at 1
			// (killed stays 0). Unbounded, such a row reports "now" forever
			// and ActiveAge decay — every other watcher's safety net — can
			// never fire for that worktree.
			URIPaths: true,
			Query:    "SELECT j.value AS wt, MAX(CASE WHEN c.not_fully_idle = 1 AND c.killed = 0 AND CAST(strftime('%s', substr(c.last_modified_time, 1, 19)) AS INTEGER) > CAST(strftime('%s', 'now') AS INTEGER) - 600 THEN CAST(strftime('%s', 'now') AS INTEGER) * 1000 ELSE CAST(strftime('%s', substr(c.last_modified_time, 1, 19)) AS INTEGER) * 1000 END) AS updated_ms FROM conversation_summaries c, json_each(c.workspace_uris) j WHERE json_valid(c.workspace_uris) GROUP BY wt",
		},
	}}
}
