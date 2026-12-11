# Contributing

Issues and pull requests are welcome. For a security problem, follow
[SECURITY.md](SECURITY.md) instead of opening a public issue.

## Before you open a pull request

- Run both test suites. `go test ./...` silently skips the e2e suite:

  ```bash
  go test ./... -race -shuffle=on -count=1
  go test -tags e2e ./e2e/... -race -shuffle=on -count=1
  ```

  The e2e suite uses real tmux sessions with fixed names, so run it once, alone.
- A bug fix or logic change needs a test that fails without it.
- A change under `internal/tui/` needs screenshots at the default and a narrow
  width (`./scripts/screenshot.sh <screen> out.png`, then again with `40 20`),
  and updated golden files (`go test ./cmd/uishot -update`).
- Start the pull request title with `feat:`, `fix:`, `docs:` or `chore:`. The
  title becomes the release note, and every merge to `main` ships a release.

[AGENTS.md](AGENTS.md) has the detail behind each rule, and
[docs/wire-protocol.md](docs/wire-protocol.md) covers the socket that the
Moomux apps depend on.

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
