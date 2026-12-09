
# moomux

```
 ________________________________
< cowsay goes ai agents and tmux >
 --------------------------------
        \   ^__^
         \  (oo)\_______
            (__)\       )\/\
                ||----w |
                ||     ||
```

A TUI for managing [Claude Code](https://claude.com/claude-code) agent sessions across git worktrees. Creates a worktree + branch, starts a tmux session, launches the session's agent (`claude`, `codex`, `opencode`, or `antigravity`), and opens a terminal tab — all in one keypress. Single Go binary. No daemon is needed: the TUI runs the core in-process, or attaches to a `moomux serve` core if one is running (see [Background core](#background-core)).

## Install

Homebrew (recommended), on macOS, Linux and WSL2. moomux depends on
[agent-usage](#agent-usage) from another tap. Homebrew loads a formula from another tap only
once you trust it, and installing a formula by full name taps and trusts it, so name both:

```bash
brew install afitzgerald/agent-usage/agent-usage erickgnclvs/moomux/moomux
brew services start moomux
brew services start agent-usage
```

Other methods:

```bash
# Go (1.26 or newer)
go install github.com/erickgnclvs/moomux@latest

# From source
git clone https://github.com/erickgnclvs/moomux && cd moomux && make install
```

Requires `tmux` and `git` on `$PATH`. Install `sqlite3` for agent database
features (including OpenCode's prompt history and status fallback). Each
session's agent CLI (`claude`, `codex`, `opencode`, or `antigravity`) must also
be on `$PATH`, but only for the agents you use.

**Ubuntu and Windows 11 (WSL2)**: Use Homebrew as above, or install the amd64 or arm64 `.deb` from
[GitHub Releases](https://github.com/erickgnclvs/moomux/releases). See the
[Ubuntu and Windows setup](docs/linux-windows.md) for installation, upgrades,
the optional background service, and a feature matrix.

In the moomux TUI, select **opencode** under **Agent**. With OpenCode v2, **OpenCode agent** lists the project's visible primary agents, including custom agents. Use **← / →** to choose an agent, a **Model**, and an **Effort**. Effort lists the reasoning variants supported by that model. With the model on **default**, moomux uses the agent’s configured model or the project default to list variants. Selecting an effort launches that model and variant together. On the CLI, use `-opencode-agent <id>` and `-model provider/model#variant`. OpenCode v1 offers model discovery only in the moomux form.

Inside OpenCode v2, **Shift+Tab** cycles agents such as Build and Plan. **Ctrl+X**, then **A**, opens the agent picker. **Ctrl+X**, then **M**, opens the model picker. **Ctrl+T** cycles the selected model’s reasoning variants. **Ctrl+P** opens the command palette. After parking and reopening, **Ctrl+X**, then **L**, opens the conversation history. These are OpenCode’s default bindings. OpenCode handles its own approvals. The moomux **Dangerous** setting has no effect for this agent.

Moomux reads OpenCode v2’s full-screen terminal status from the agent pane. A running turn shows **Working**, a pending approval or question form shows **Needs input**, and an idle client shows **Done**. Closing the tmux session shows **Parked**. If a user pipe already owns the pane, or the client emits no terminal status, moomux estimates activity from the OpenCode database by worktree. That fallback reports **Working** for ten seconds after an update, then **Done**. A live worktree with no recorded status has state `unknown`.

**Agent usage**: Homebrew installs [agent-usage](https://github.com/afitzgerald/agent-usage) with moomux, and moomux starts its service on first run. It supplies Claude and Codex usage and the Claude and Codex models and thinking levels in the new-session form; without it, the only choice for either is `default`. See [Agent usage](#agent-usage). With any other install method, install it yourself:

```bash
brew install afitzgerald/agent-usage/agent-usage
brew services start agent-usage
```

**Linux**: moomux detects the terminal it's running in from environment variables. It opens each session as a **new tab** in GNOME Terminal, Ptyxis, Konsole, WezTerm, and kitty (kitty needs `allow_remote_control yes` + `listen_on unix:/tmp/kitty` in `kitty.conf`; without it you get a new window), and as a **new window** in Ghostty, Alacritty, foot, Tilix, and xterm. Other VTE-based terminals (GNOME Console, Xfce Terminal, ...) open via `gnome-terminal` when it's installed. In anything else — including over SSH — moomux shows a `tmux attach -t <session>` hint instead of failing.

**macOS permissions**: agents running in moomux sessions get Accessibility and Screen Recording through moomux itself (macOS checks the process that started the tmux server). For a Homebrew install, grant `$(brew --prefix moomux)/libexec/Moomux CLI.app` in System Settings → Privacy & Security, then run `brew services restart moomux`. Homebrew uses a stable signing identity across releases. If macOS asks again after moving from the standalone binary to the app bundle, grant access to **Moomux CLI**.

**Windows**: Run moomux inside WSL2. With Windows Terminal interop enabled,
moomux opens a new tab in the same distro, opens links in the Windows
browser, and pastes images and text from the Windows clipboard. The Linux setup guide above
covers the attach fallback if Windows Terminal is unavailable.

## Session layout

Each session is a tmux window split into two panes, both in the worktree directory:

- **Left (~2/3 width)** — the agent (`claude`, `codex`, `opencode`, or `antigravity`)
- **Right (~1/3 width)** — a plain shell, for `git`, tests, etc. alongside the agent

It's a regular tmux window, so regular tmux pane controls apply — mouse click/drag to switch panes or resize (mouse mode is on by default), or the usual prefix keys:

| Action | Keys |
|---|---|
| Switch pane | `Ctrl-b` then arrow key |
| Cycle panes | `Ctrl-b o` |
| Split pane vertically (side-by-side) | `Ctrl-b %` |
| Split pane horizontally (stacked) | `Ctrl-b "` |
| Zoom/unzoom pane | `Ctrl-b z` |
| Close pane | `Ctrl-b x` |

These are plain tmux, not a moomux feature — see `man tmux` for the full list.

A project can override this default with its own window/pane arrangement — see [Custom pane layouts](docs/pane-layouts.md).

### Remote and mobile use

For a phone-first setup—including Mosh, durable tmux sessions, mobile
approvals, notifications, voice prompting, and diff review—see
[Moshi with Claude Code](https://getmoshi.app/guides/claude-code).

Over SSH or Mosh, moomux may show an attach command instead of opening a new
terminal itself:

```bash
tmux attach -t moomux-<session>
```

On a narrow phone display, focus the agent pane and zoom it:

1. Press `Ctrl-b`, then `←` to select the agent pane on the left.
2. Press `Ctrl-b`, then `z` to make it fill the screen.
3. Press `Ctrl-b`, then `z` again to restore the agent + shell split.

`Ctrl-b o` cycles between panes, and `Ctrl-b d` detaches without stopping the
agent. Run `tmux ls` to find running session names before attaching again.

Tmux pane layout and zoom state belong to the shared window, not to an
individual client. If a phone and desktop are attached to the same session,
zooming or resizing from either device can affect what the other displays.

### Pairing an iPhone

The moomux iPhone app talks to the same core as the TUI, over
[Tailscale](https://tailscale.com/download). Sign in to the same Tailscale
account on the computer and the iPhone, then run this on the computer and
scan the code with the Moomux app on the iPhone (the iPhone's Camera
works too):

```bash
moomux pair
```

It needs a running core (`brew services start moomux`, or `moomux serve`),
and tells you in one line what's missing if anything is. The first pair
turns on `tailnet_listen` in `config.toml`, so the core also listens on this
computer's Tailscale address — for devices signed in to Tailscale as you,
and nobody else on the tailnet — and says so when it does. Pairing again, or
pairing a second phone, changes nothing. To close it again, remove
`tailnet_listen` from `~/.config/moomux/config.toml` and
`brew services restart moomux`.

If the computer also runs another VPN, such as a work VPN, Tailscale's DNS can
clash with it, and names stop resolving. Stop Tailscale from taking over DNS:

```bash
sudo tailscale set --accept-dns=false   # Linux and WSL
tailscale set --accept-dns=false        # macOS
```

Tailscale names (MagicDNS) then don't resolve on that computer, so use
Tailscale IPs from it. Other devices still reach it by its Tailscale name.

### Voice input

The chat view's mic button turns speech into text in the message box, on the
computer running moomux: you edit it and send it as an ordinary message, and
no audio goes to the agent. It needs whisper.cpp's `whisper-cli`, ffmpeg and
a speech model on that computer. If anything is missing, the mic says what,
and how to install it there.

Install the two programs for your system below, then get the model:

```bash
moomux voice setup
```

It downloads the model (about 466 MB, English only) to
`~/.local/share/moomux/models/ggml-small.en.bin`, the exact path moomux looks
at, and checks for the other two. To download it yourself instead, save
https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.en.bin
at that path. A 30-second clip takes about 2.5 seconds on an M4.

#### macOS

```bash
brew install whisper.cpp ffmpeg
```

#### Linux

On Ubuntu 26.04 or later:

```bash
sudo apt install whisper.cpp ffmpeg
```

On older Ubuntu, install ffmpeg with apt and build `whisper-cli`:

```bash
sudo apt install build-essential cmake git ffmpeg
git clone --depth 1 https://github.com/ggml-org/whisper.cpp
cd whisper.cpp
cmake -B build -DBUILD_SHARED_LIBS=OFF
cmake --build build -j --config Release
sudo install build/bin/whisper-cli /usr/local/bin/
```

If you installed moomux with Homebrew, `brew install whisper.cpp ffmpeg` works
on any version. The `.deb`'s background core only looks in `/usr/local/bin`
and `/usr/bin`, so with it, use apt or the build above.

#### Windows

moomux runs inside WSL2, so voice input does too: run the Linux steps in your
Ubuntu terminal, not in PowerShell. moomux can't use programs installed in
Windows (with winget, say), and the model goes in your Ubuntu home folder,
not your Windows one. `lsb_release -r` shows which Ubuntu you have.

## Recommended tmux config

moomux launches plain tmux sessions, so tmux settings come from your own config. The first time you run `moomux`, it offers to add the block below to `~/.tmux.conf` for you (only asked once — say no and it won't ask again). To add it yourself instead:

```tmux
# Essential for Claude to avoid output breaking and desktop notification issues
set -g allow-passthrough on
set -s extended-keys on
set -as terminal-features 'xterm*:extkeys'

# Enable native mouse scrolling and selection
set -g mouse on

# Without this, tmux swallows OSC 52 clipboard writes from programs in its
# panes instead of forwarding them to your terminal, so copy-to-clipboard
# silently does nothing when you're attached over SSH or mosh (mosh isn't
# auto-detected — press R in moomux to force copy mode there)
set -g set-clipboard on

# Increase scrollback history for Claude's massive code generations
set -g history-limit 50000

# Start windows and panes at 1 instead of 0 for easier navigation
set -g base-index 1
set -g pane-base-index 1
```

Reload it in any running tmux session without restarting: press `Ctrl-b` then `:`, type `source-file ~/.tmux.conf`, and hit enter. Or from a shell: `tmux source-file ~/.tmux.conf`.

Run `moomux check-tmux` on the host running your sessions to verify all eight recommended settings, including `set-clipboard` on older installs. The check reads the running server's global values, so it catches changes that haven't been reloaded and settings overridden by another config line. It exits nonzero if any recommendation isn't met or the server can't be queried. It doesn't start tmux or change your config.

The terminal UI also checks in the background on startup and shows a footer warning if it finds a mismatch. If the UI is connected to `moomux serve`, it checks tmux on the host running the core.

## Clicking ticket/PR links

Each session can be tagged with a ticket and/or PR link (`t`), shown as icons in the session list and as a row in the detail panel. Clicking either:

- **Locally** — opens the link in your default browser, as you'd expect.
- **Over SSH** — copies the link to your clipboard (via the OSC 52 escape sequence above) instead of opening it, since `open`/`xdg-open` would launch a browser on the remote machine rather than the one you're actually looking at.

SSH is auto-detected. Other transports (e.g. mosh) don't set anything moomux can detect, so press `R` to force copy mode on (or back off, toggling) — the current state is shown in the `?` help overlay.

## Build

```bash
git clone https://github.com/erickgnclvs/moomux && cd moomux

make build    # compile ./moomux
make test     # go test ./... -race -count=1
make test-e2e # go test -tags e2e ./e2e/... — real tmux sessions + git worktrees under a temp dir
make install  # build + copy to $PREFIX/bin (default ~/.local/bin)
make run      # build + run
make clean    # remove the built binary, and the copy make install left in $PREFIX/bin
```

Requires Go, plus `tmux` and `git` (checked by `make install`/`make run` via `check-deps`).

Or build and run directly with `go` instead of `make`:

```bash
go build -o moomux . && ./moomux
```

### Local development

A plain `./moomux` connects to the running background core, even when you just rebuilt the TUI. The core launches the agent. To test a local launcher while Homebrew is running, use `./moomux spawn -list`, then `./moomux spawn -project <project> -agent opencode`. To test the full form against your build on the shared socket, stop the Homebrew service, run `./moomux serve`, and open `./moomux ui` in a second terminal. When finished, stop the local core and start the Homebrew service again.

If you installed moomux via Homebrew, `moomux` on your `$PATH` resolves to
Homebrew's bin dir (`/opt/homebrew/bin` on Apple Silicon, `/usr/local/bin` on
Intel Macs and Linuxbrew — run `brew --prefix` to check yours) — and that
typically comes *before* `~/.local/bin` in `$PATH`, so `make install` alone
won't make your local build the one that actually runs when you type
`moomux`, or the one tmux/hooks invoke as a subprocess.

To develop against your own build:

1. Make sure `~/.local/bin` comes before Homebrew's bin dir in `$PATH` — e.g.
   add `export PATH="$HOME/.local/bin:$PATH"` near the end of your shell
   profile (after any Homebrew `shellenv` line), so it wins unconditionally.
2. `make install` from your working copy.
3. Open a new shell (or `source` your profile / `hash -r`) so the `$PATH`
   change and shell command cache pick up the change, then confirm with
   `which moomux` and `moomux --version` that it now resolves to your build.

Run `make clean` to remove the installed dev build (`$PREFIX/bin/moomux`, in
addition to the local `./moomux` binary) and fall back to the Homebrew/Go
install again.

## Run

```bash
moomux
```

Keys: `?` help (full command list) · `n` new · `enter` open · `x` park · `d` delete · `a` archive/restore · `A` toggle archived view · `t` tag · `e` edit session · `D` diff tool · `shift+↑`/`shift+↓` reorder · `tab` switch project · `q` quit

Press `?` at any time on the list screen to open a help overlay with every keybinding grouped by category, so you don't have to memorize the footer.

More keys, all listed in `?`:

| Key | What it does |
|---|---|
| `f` | search sessions by name, across all projects |
| `p` | pin a session to the top, or unpin it |
| `space` | mark a session for deletion; `d` then deletes every marked session. `M` marks all sessions whose PR is merged or closed; `esc` clears the marks |
| `g` / `z` / `G` | file a session into a folder / collapse its folder / manage folders (see [Global folders](docs/global-folders.md)) |
| `/` | open the project picker. In it, `n` adds a project, `e` edits one, `d` removes one |
| `s` | settings |
| `u` | upgrade moomux, when the header says an update is available (Homebrew installs only) |

A session can be **protected** in the edit form (`e`). A protected session cannot be deleted, or marked for deletion, until you turn that off again.

For Codex versions that report terminal status, moomux shows `needs-input` when the agent pane displays a blocking prompt. Automatic approval reviews and ordinary completed replies stay quiet. Open an existing session through moomux once after upgrading to attach the status reader. If the pane already has a tmux output pipe, moomux leaves it in place and uses the existing Codex approval hooks as a fallback.

### Running moomux commands from inside Claude or Codex

Moomux installs commands for parking the current session, tagging it, spawning delegated work, and re-running its worktree setup. It backfills commands for the agent you last created a session with, and every agent an existing session uses, whenever moomux starts, and checks again whenever a session is created or opened. In Claude Code, invoke `/kill`, `/tag`, `/spawn`, or `/reseed`. In current Codex versions, invoke `$kill`, `$tag`, `$spawn`, or `$reseed` (or use `/skills` to select one). Codex skills are installed under `~/.agents/skills/`; restart an already-running Codex session once if a newly installed skill does not appear. In Antigravity, invoke `/kill`, `/tag`, `/spawn`, or `/reseed` too — these are installed as skills under `~/.gemini/config/skills/`, which is what Antigravity exposes as slash commands (its `workflows/` are deprecated).

The installed tag skill tells Claude Code, Codex, and Antigravity to tag the session as soon as the agent confirms a ticket or open PR belongs to its work, including right after creating a PR. Each link can be tagged independently. The manual tag commands are also available.

`$kill` parks the session (stops its tmux session and closes its terminal tab) without switching back to the moomux list. Despite the name, it is the same as pressing `x`, not `d`: the worktree, branch, and moomux list entry are kept, so the session can be reopened later.

For compatibility, moomux also keeps installing legacy Codex custom prompts under `~/.codex/prompts/`. Older Codex CLI versions may expose those as `/prompts:kill`, `/prompts:tag`, `/prompts:spawn`, and `/prompts:reseed`. Codex and Antigravity skills instruct the agent to run the corresponding `moomux` CLI command; Claude Code commands can execute it directly. opencode sessions have no equivalent yet — use the moomux list.

The chorded keys have plain-letter alternates for keyboards that can't send modifier+special-key chords (mobile terminal clients, terminals without `extended-keys`): `K`/`J` reorder session, `H`/`L` reorder project, `[`/`]` switch project.

## External diff tool

Press `D` on a session to review its changes in your own diff tool instead of attaching to it. There's no default — until one is set, `D` just says so.

Set the command on the settings screen (`s`, then the "diff tool" row), or in `~/.config/moomux/client.toml`:

```toml
diff_tool = "diffier"
```

The session's worktree path is appended as the last argument, and the command is started detached — so it should be a GUI app (or anything that opens its own window), not a terminal program.

`client.toml` is separate from `config.toml` on purpose: it holds the settings belonging to the machine you're sitting at rather than to the sessions being orchestrated. A TUI attached to a remote `moomux serve` reads and writes its own copy, so it never configures the server's diff tool.

## Agent usage

moomux shows Claude and Codex quota in the TUI header or footer. Codex quota requires an agent-usage release containing [PR 7](https://github.com/afitzgerald/agent-usage/pull/7); update agent-usage if Codex is missing. It reads the file [agent-usage](https://github.com/afitzgerald/agent-usage) writes — a separate tool, installed as above — and never touches a credential. If nothing shows, the settings screen (`s`, the "Agent usage" row) says why and how to fix it.

`MOOMUX_USAGE_FILE` overrides the file read (default `~/Library/Application Support/AgentUsage/usage.json`). The quota is marked stale after 15 minutes without a write.

With an agent-usage release containing [PR 13](https://github.com/afitzgerald/agent-usage/pull/13), the TUI also shows banked reset counts alongside current quota when space allows. The ready count appears when the provider reports how many can be redeemed.

## Spawning a session from the CLI

`moomux spawn` creates a session non-interactively — no TUI, just a worktree + tmux session + agent, same as pressing `n` — and optionally types an initial prompt into the agent's pane. Useful for one agent to delegate a sub-task to a fresh session of its own, or for any script/automation:

```bash
moomux spawn -project <project> [-name <name>] [-agent claude|codex|opencode|antigravity] \
  [-model <model>] [-thinking <level>] [-dangerous] \
  [-branch <existing-branch>] [-base <branch>] [-ticket <url>] [-pr <url>] \
  [-folder <folder>] [-prompt "<initial task>"]

moomux spawn -list    # print the configured project names
```

`-dangerous` starts the agent with its permission-skipping flag (`--dangerously-skip-permissions` for Claude and Antigravity, `--yolo` for Codex). Use it only in a repository you trust.

`-base` cuts the new branch from that branch instead of the project's base branch. `-pr` attaches a pull request URL. `spawn` never opens a terminal; the session runs in tmux.

`-folder` files the new session under that folder, creating it if it doesn't exist yet — handy for keeping a batch of delegated sessions together. It's fire-and-forget: prints the new tmux session's name and exits immediately, without waiting for the agent or reporting anything back. Run `moomux spawn -h` for the full flag list, or `moomux --help` for top-level usage.

For a feature that spans several repositories — one spawned session per repo, all of them having to agree with each other — pass `-peers <other session names> -contract <path to the shared plan>` and spawn appends the coordination rules to the prompt. See [Coordinating sessions across several repositories](docs/multi-repo-sessions.md) for the rules and why.

## Other commands

| Command | What it does |
|---|---|
| `moomux tag [-ticket <url>] [-pr <url>]` | Tag the session whose worktree you are in. With no flags it prints the current ticket and PR; a flag passed empty (`-ticket ''`) clears that tag. Backs `/tag`. |
| `moomux park <session>` | Stop tmux and close the terminal tab for the named session (its name, `project:name` ID, or tmux name), keeping its worktree and branch. Same as `x`. The session you are running in is refused; `moomux park --self` parks that one, and backs `/kill`. With no session or `--self` it parks nothing. |
| `moomux reopen [-prompt <text>] <session>` | Reopen a parked session by name with the TUI's revive: a new tmux session in its worktree, with the agent resumed on its last conversation. Like `spawn`, it opens no terminal window; the session shows as live in the TUI and apps, ready to attach. `-prompt` types a message into the agent once it is ready. A name that isn't a parked session fails and lists the parked ones. |
| `moomux reseed` | Re-run the worktree-create [userscripts](#userscripts) for the current session with `MOOMUX_FORCE=1`. Backs `/reseed`. |
| `moomux serve` | Run the core headless on a unix socket. See [Background core](#background-core). |
| `moomux ui -socket <path>` | Run the TUI against a `moomux serve` on a specific socket. |
| `moomux pair` | Pair the iPhone app. See [Pairing an iPhone](#pairing-an-iphone). |

Run `moomux --help` for the same list, and `moomux <command> -h` for a command's flags.

## Background core

`moomux serve` runs the orchestration core without a UI, on a unix socket (`~/.local/share/moomux/moomux.sock`). While one is running, a plain `moomux` attaches to it instead of starting a second core, so the TUI and the Mac or iPhone apps all show the same sessions. The Homebrew formula declares it as a service:

```bash
brew services start moomux     # start now, and at login
brew services restart moomux   # after an upgrade
brew services stop moomux
```

The `.deb` includes an optional [systemd user service](docs/linux-windows.md#optional-background-core).

The socket is mode 0600, so only your user can use it. See [SECURITY.md](SECURITY.md) for the trust model, and [the wire protocol](docs/wire-protocol.md) for what crosses the socket.

## Upgrade

```bash
brew update && brew upgrade moomux                 # Homebrew
go install github.com/erickgnclvs/moomux@latest    # Go
```

On a Homebrew install, press `u` in the TUI when the header shows an update. It runs the two brew commands above and restarts the `brew services` core if one is running. Agent sessions keep running. On Ubuntu and WSL, [install the new `.deb`](docs/linux-windows.md#upgrade-and-uninstall). If you run `moomux serve` yourself, restart it after an upgrade.

## Uninstall

```bash
brew services stop moomux              # if you started the service
brew uninstall moomux                  # or delete the binary: rm "$(command -v moomux)"
```

moomux leaves its data in place. To remove it too, delete these after you have deleted or parked every session you care about:

- `~/.config/moomux/`: settings, session list, userscripts
- `~/.local/share/moomux/`: log, socket, and the default worktree root. **Worktrees live here**, so check for unmerged work first.

moomux also added things to other tools. Remove them by hand if you want them gone: the `moomux hook ...` entries in `~/.claude/settings.json` (and `~/.codex/hooks.json`), the `kill`, `tag`, `spawn` and `reseed` commands under `~/.claude/commands/`, `~/.agents/skills/`, `~/.gemini/config/skills/` and `~/.codex/prompts/`, and the moomux block in `~/.tmux.conf`.

## Troubleshooting

| Symptom | Check |
|---|---|
| `missing required dependencies: tmux, git` | Install them, as the message says. |
| A session opens in a new window, not a tab, or only prints `tmux attach -t …` | moomux could not detect a supported terminal. See the terminal notes under [Install](#install). Attach by hand with the command it prints. |
| No Claude or Codex usage, or only a `default` model | agent-usage is not running. Open settings (`s`), read the "Agent usage" row, and see [Agent usage](#agent-usage). |
| The status icons never change | Restart moomux and reopen the session so it can reinstall the agent hooks. For Codex, see the note under [Run](#run). |
| Clicking a link copies it instead of opening it | You are on SSH, or you pressed `R`. See [Clicking ticket/PR links](#clicking-ticketpr-links). |
| `moomux pair` says no core is running | `brew services start moomux`, or run `moomux serve`. |
| Something else | Read `~/.local/share/moomux/moomux.log`. Remove secrets and prompts before you paste any of it into an issue. |

## Userscripts

Drop an executable script into `~/.config/moomux/userscripts/worktree-create/` and moomux runs it right after every new worktree is created (both from the TUI and `moomux spawn`), before the agent starts. Drop one into `~/.config/moomux/userscripts/worktree-delete/` and moomux runs it right before a worktree is removed (session delete), while the worktree still exists on disk. Scripts run in name-sorted order, each with a 30s timeout; a failing script only logs a warning and never blocks session creation or deletion.

To scope a script to one project instead of every project, put it under `~/.config/moomux/userscripts/<project>/worktree-create/` or `~/.config/moomux/userscripts/<project>/worktree-delete/` (`<project>` is the project name as configured in moomux). Global scripts run first, then any project-specific ones for the same event.

The Moomux app can list, edit, add and remove these scripts from a project's settings. Renaming a project moves its script folder with it.

These directories live in your global config, outside any repo moomux manages — scripts here are local to your machine and never committed or pushed by a project.

Each script gets these environment variables:

| Variable          | Value                                    |
|--------------------|-------------------------------------------|
| `MOOMUX_PROJECT`  | project name                             |
| `MOOMUX_WORKTREE` | path to the new worktree (also the cwd)  |
| `MOOMUX_REPO`     | path to the project's main repo          |
| `MOOMUX_BRANCH`   | branch checked out in the new worktree   |

Example — copy `.env` from the main repo into every new worktree (worktrees don't get it since `.env` is normally gitignored):

```bash
#!/bin/sh
# ~/.config/moomux/userscripts/worktree-create/copy-env.sh
if [ -f "$MOOMUX_REPO/.env" ]; then
	cp "$MOOMUX_REPO/.env" "$MOOMUX_WORKTREE/.env"
fi
```

```bash
chmod +x ~/.config/moomux/userscripts/worktree-create/copy-env.sh
```

Example — clone ignored build directories (`node_modules`, `target`, `.next/cache`) into new worktrees using copy-on-write where the filesystem supports it, so they don't have to be rebuilt/reinstalled from scratch:

```bash
#!/bin/sh
# ~/.config/moomux/userscripts/worktree-create/10-copy-ignored.sh
for d in node_modules target .next/cache; do
  [ -e "$MOOMUX_REPO/$d" ] || continue
  case "$(uname)" in
    Darwin) cp -c -R "$MOOMUX_REPO/$d" "$MOOMUX_WORKTREE/$d" ;;
    *)      cp -r --reflink=auto "$MOOMUX_REPO/$d" "$MOOMUX_WORKTREE/$d" ;;
  esac
done
```

Only scripts with the executable bit set are run; anything else in the directory is ignored.
