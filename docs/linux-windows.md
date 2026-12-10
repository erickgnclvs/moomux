# Moomux on Ubuntu and Windows 11

The release package targets Ubuntu 24.04 LTS and 26.04 LTS on amd64 and
arm64. On Windows 11, install that same package inside Ubuntu on WSL2.

## Prepare Ubuntu

Do this before either install below. On Windows, first create the distro
([Windows 11 with WSL2](#windows-11-with-wsl2)) and run everything inside it.

1. On WSL, turn on systemd. Homebrew's services and the background core need
   it. Check that `ps -p 1 -o comm=` reports `systemd`. If it does not, merge
   the following into `/etc/wsl.conf`, then run `wsl --shutdown` from
   PowerShell and reopen Ubuntu. This shuts down all running WSL distros, so
   park sessions first if needed.

   ```ini
   [boot]
   systemd=true
   ```

2. Refresh the package list and install the prerequisites:

   ```bash
   sudo apt-get update
   sudo apt-get install -y build-essential procps curl file git dbus-user-session
   ```

   The update must finish with no `E:` lines. A stale list makes installs
   fail with `404 Not Found`; "Mirror sync in progress" means wait 15–30
   minutes and run it again. Homebrew needs the build tools, or
   `brew install` stops with "No developer tools installed".
   `dbus-user-session` gives systemd user services their bus. Some WSL images
   leave it out, and `brew services` and `systemctl --user` then fail with
   "Failed to connect to user scope bus". After installing it, run
   `sudo systemctl restart "user@$(id -u).service"`.

## Install with Homebrew

With [Homebrew on Linux](https://docs.brew.sh/Homebrew-on-Linux), on Ubuntu
or inside Ubuntu on WSL2:

```bash
brew install afitzgerald/agent-usage/agent-usage erickgnclvs/moomux/moomux
```

Name both formulae in full. Homebrew 7 loads formulae only from taps you
trust, and naming a formula in full trusts it. If an upgrade stops with
"Refusing to load formula … from untrusted tap", run
`brew trust --formula afitzgerald/agent-usage/agent-usage` and retry.

This also installs tmux, Git and
[agent-usage](https://github.com/afitzgerald/agent-usage). moomux starts
agent-usage's `brew services` timer on first run, which needs systemd (see
[Prepare Ubuntu](#prepare-ubuntu) for WSL). `u` in the TUI upgrades through Homebrew. Use either Homebrew
or the `.deb`, not both.

## Install the .deb on Ubuntu

1. Check the architecture with `dpkg --print-architecture` and download
   the matching `.deb` and `checksums.txt` from
   [GitHub Releases](https://github.com/erickgnclvs/moomux/releases).
2. From the download directory, verify and install the package (substitute
   the filename you downloaded):

   ```bash
   package=moomux_VERSION_amd64.deb
   grep -F "  $package" checksums.txt | sha256sum --check &&
     sudo apt install "./$package"
   moomux --version
   ```

   The package installs Git, tmux, SQLite, and the process tools moomux
   uses. For desktop browser and image clipboard integration, install
   `xdg-utils` and `wl-clipboard` (Wayland) or `xclip` (X11).
3. Install and sign in to the agent CLIs you plan to use, in the same
   environment as moomux. Run `moomux`, add a project with `/` then `n`,
   and create a session with `n`.

## Windows 11 with WSL2

In PowerShell, run `wsl --install -d Ubuntu`, or use `wsl --list --online`
to pick a versioned Ubuntu LTS. Reboot if prompted, finish creating your
Linux user, and confirm `wsl --list --verbose` lists the distro as version
`2`. Use [Windows Terminal](https://aka.ms/terminal) to open the Ubuntu
profile. Do [Prepare Ubuntu](#prepare-ubuntu) and one of the installs above
**inside that distro**, including agent installation and sign-in. Keep repos and worktrees under the Linux
home directory (`~/src`, for example) for Linux filesystem semantics and
performance. You can still open those files from Windows via `\\wsl.localhost`.

Windows Terminal integration needs WSL interop and the Windows executables
`wt.exe` and `powershell.exe` available on the Linux `PATH`. If
`printenv WT_SESSION` is empty in Ubuntu, start it from a PowerShell tab in
Windows Terminal with `WT_SESSION` forwarded:

```powershell
$env:WSLENV = (@($env:WSLENV, 'WT_SESSION/u') | Where-Object { $_ }) -join ':'
wsl.exe -d Ubuntu
```

Use the distro name shown by `wsl --list --verbose`. To make forwarding
persistent, add `WT_SESSION/u` to your Windows user `WSLENV` without
removing any existing entries and open a fresh terminal. If Windows
Terminal cannot be detected, use the `tmux attach` command shown in the TUI.
`wsl --shutdown` or terminating the distro stops its running tmux sessions;
the worktrees and saved moomux sessions remain available to reopen.

## Optional background core

The package installs a systemd user unit. The TUI also works on its own
without it.

```bash
systemctl --user daemon-reload
systemctl --user enable --now moomux.service
journalctl --user -u moomux.service
```

The unit runs `moomux serve` as your user. A plain `moomux` connects to it
automatically. Restarting the core leaves running tmux sessions alone. At
startup the core asks your login shell (`$SHELL -lic`) for its `PATH`, so
agents installed through nvm, npm or Homebrew are found as they are in a
terminal. If your shell startup files take more than a few seconds or don't
set an agent's directory, use `systemctl --user edit moomux.service` and add a
`[Service]` section with `Environment="PATH=..."` listing the full path.
Then restart the service.

On Ubuntu, enable user lingering with `loginctl enable-linger "$USER"` if
the core needs to stay up after you log out of all sessions. On WSL, a
systemd unit does not keep the distro running on its own, and it needs
systemd turned on ([Prepare Ubuntu](#prepare-ubuntu)).

## Upgrade and uninstall

Download and verify the new `.deb` the same way, then install it with
`sudo apt install ./moomux_VERSION_ARCH.deb`. If you enabled the user
service, run `systemctl --user daemon-reload` (in case the unit file
changed) and `systemctl --user restart moomux.service`; restart the TUI to
load the new binary. In a `.deb` install, `u` shows the upgrade instructions.

To remove the app, disable the user service if you enabled it
(`systemctl --user disable --now moomux.service`), then run
`sudo apt remove moomux`. This leaves your saved sessions and worktrees in
place. See [Uninstall](../README.md#uninstall) for the data paths.

## Feature matrix

| Feature | Ubuntu desktop | Windows Terminal with Ubuntu on WSL2 |
|---|---|---|
| Worktrees, agent panes, park/reopen, CLI, custom layouts | Yes | Yes |
| Open a session in a new tab | GNOME Terminal and Ptyxis; see [terminal support](../README.md#install) for others | Yes, in the current WSL distro |
| Open ticket/PR links locally | Default desktop browser via `xdg-open` | Default Windows browser via PowerShell interop |
| Copy links and attach commands | OSC 52, if supported by the terminal | OSC 52, which Windows Terminal supports |
| Paste an image path into the first prompt (`Ctrl+V`) | PNG via `wl-paste` on Wayland or `xclip` on X11 | Windows clipboard image saved as a Linux PNG via PowerShell interop |
| Over SSH | Manual `tmux attach` and OSC 52 text copy | Same |
| Claude/Codex quota and model/effort menus | [agent-usage](https://github.com/afitzgerald/agent-usage) (installed with the Homebrew formula) | Same, with systemd enabled in WSL |

moomux reads agent-usage's file from
`${XDG_DATA_HOME:-~/.local/share}/agent-usage/usage.json`. With the `.deb`,
install agent-usage yourself (its README has a Homebrew and a manual
install). For another compatible usage feed, set `MOOMUX_USAGE_FILE` on the
core host (in the user unit override if applicable). Without one, Claude
and Codex still run with their CLI defaults. OpenCode discovers its own
models and variants independently.

## Desktop smoke tests

CI builds the release `.deb` and checks install/removal on both Ubuntu
LTS versions and architectures. It also drives the packaged systemd unit
through create, restart, park, and reopen. To exercise a real terminal,
use a throwaway local desktop account or WSL distro with an unused default
tmux server. Install the Go version from `go.mod`, Git, and tmux. From a
checkout in the desktop terminal under test, run:

```bash
# Use gnome-terminal, ptyxis, or wsl as appropriate.
MOOMUX_DESKTOP_SMOKE=wsl go test -tags desktop_smoke -run '^TestDesktopSessionLifecycle$' -v .
```

For WSL, run in a distro other than the Windows default so the test will
fail if the new tab goes to the wrong distro. The test uses a stub agent,
requires a real tmux client to attach, parks the session, and verifies that
reopening attaches again using the same worktree.

To check the desktop surfaces by hand, create a disposable session in the
TUI and tag it with an HTTPS URL. Clicking it should open the default
browser on the desktop; with `R` on, clicking should send the URL to the
viewing terminal using OSC 52 if the terminal supports it. In WSL, with
`R` off, clicking a tmux attach command should copy it to the Windows
clipboard.
Copy an image to the local clipboard, open the new-session form, focus the
first prompt, and press `Ctrl+V`. The prompt should contain a local `.png`
path; repeat with text to check ordinary paste. If you bound `Ctrl+V` to
the terminal's own paste action, use a different binding for that action
(Windows Terminal defaults to `Ctrl+Shift+V`). From SSH into the same
host, check that opening a session gives an attach command without opening
a desktop tab and clicking a link copies to the SSH client's clipboard.
