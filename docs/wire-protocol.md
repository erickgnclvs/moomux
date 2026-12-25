# The wire protocol and how data flows

moomux's core — worktrees, tmux, agent state — runs in one process. Front
ends attach to it: the Go TUI in-process, or anything at all over a unix
socket (`moomux serve`). This describes what crosses that boundary and why
it's shaped the way it is.

The short version: **the core computes, clients render.** If a front end
would have to work something out in order to draw it, that's a bug in this
protocol, not a thing for the front end to implement.

## One core, many front ends

`moomux serve` runs the core; everything else attaches. That includes a plain
`moomux`: it probes the default socket first and only builds its own core
when nothing answers.

That is not a convenience — it is the whole reason the protocol holds. Two
cores over one `config.toml` each keep their own in-memory copy, and only the
*write* paths re-read the file (`config.Reload`, on all eleven of them). The
read paths never do. So a project added in one process was invisible to the
other until it restarted. The session list was the exception, and the tell:
`App.Sessions` calls `Store.Reload()` on every read, which is exactly why
sessions stayed in step while everything else drifted.

Attaching means there is one copy of the truth, and the stream below is how
every front end stays level with it.

Two consequences worth knowing:

- A plain `moomux` behaves differently depending on whether a serve is up.
  That is intended, but it does mean an old `moomux serve` left running after
  an upgrade gets attached to by the new binary, and there is no version
  handshake (see the folder migration note below for why). Restart serve when
  you upgrade.
- The one-time first-run prompts (tmux.conf setup, auto-tmux) write
  `config.toml` directly, so they only run on the path that owns the core.

## Where the core listens

The unix socket is the transport for everything local, and it is unchanged:
`~/.local/share/moomux/moomux.sock`, mode 0600, which is the whole of its
access control — anyone who can dial it can call `CreateSession`, which runs
the worktree-create userscripts and can launch an agent with its
permission-skipping flag.

A phone cannot dial a unix socket. So `moomux serve` optionally binds a
**second listener on this machine's Tailscale address**, feeding the same
handler. Two listeners, one `Server`; `Serve` has always taken a
`net.Listener`.

- **Off by default**, behind `tailnet_listen` in `config.toml`. Turning it
  on exposes the create path to the tailnet, so it is a decision made at the
  machine: by hand in `config.toml`, or by `Pair` — `moomux pair`, or the
  Mac app's Pair iPhone… — which is served on the unix socket only. A
  `Pair` that arrives over the tailnet listener is refused out loud: it is
  already the far side of the door `Pair` opens.
- **`Pair` turns it on in the running core**, no restart, and saves the
  flag last: only once Tailscale has been asked live (installed, on, signed
  in as a person), the listener is up, and it is still bound to the address
  and owner Tailscale reports now. So a failed `Pair` saves nothing — no
  core quietly opening on the tailnet at its next start. A listener that
  binds after a `Pair` gave up waiting runs unsaved until the next `Pair`
  succeeds.
- **Never `0.0.0.0`.** It binds the tailnet address specifically, on
  `ipc.TailnetPort`.
- **Authorization is `tailscale whois`.** WireGuard already gives encryption
  and machine identity, so there is no TLS and no token store to design, and
  pairing hands the phone an address, not a credential — but every node on
  the tailnet can reach the bind, which is not the same as being allowed to.
  Each accepted connection's peer address (from the socket, not from
  anything the peer said) is resolved to a tailnet user and matched against
  this node's own; anything else is closed. Authorized peers are cached for
  a minute, because the protocol is connection-per-call and the check is a
  subprocess. It runs per connection off the accept path, never inside
  `Accept`: inline, one wedged `tailscaled` would stall every other
  connection behind it.
  A peer equal to this node's own tailnet address is refused before whois
  is asked: whois reports the owner for it, so a local process dialing the
  tailnet port would otherwise pass as the owner's phone.
- **Timeouts.** A request must arrive within 30 seconds of the connection
  opening (the deadline is cleared once it decodes, so `Watch` and `Attach`
  are not cut off), and one `Watch` snapshot write that blocks for 30
  seconds drops that subscriber.
- **Failing to bind is never fatal.** No tailscale on the machine, a stopped
  daemon, a logged-out node: serve logs it and carries on with the unix
  socket, which is what local clients use either way. `Pair` is the one
  place it surfaces: it wakes a retry asleep in its backoff, and if that
  still doesn't bind, says "couldn't listen on Tailscale yet" with the
  latest reason.
- **A browser proxy rides along, on `ipc.TailnetProxyPort` (45877).** It
  binds the moment the listener does, before `Pair` hears it is up, on the
  same address and behind the same whois check — one shared result cache,
  so a phone using both ports costs one `tailscale whois`. `moomux serve`
  turns it on with `Tailnet.ProxyPort`; zero is no proxy, which is what the
  tests' loopback listeners get. WebKit tunnels both HTTP and HTTPS with
  `CONNECT`. Android WebView tunnels HTTPS with `CONNECT` and sends
  absolute-form `http` requests for plain HTTP. The proxy forwards those
  requests in origin form, strips hop-by-hop and `Proxy-*` headers in both
  directions, and streams the response without caching. Absolute-form
  `https` and origin-form requests to the proxy are refused with `405`.
  Both modes resolve and dial on this machine: dev servers bound to
  `127.0.0.1`, and hosts only this machine's `/etc/hosts` knows.
  Trust: the proxy reaches whatever this
  machine can, including loopback-only services, for the same one user the
  IPC port already admits — and that port runs `CreateSession`, so the
  proxy grants nothing new. Failing to bind (the port taken) is logged,
  not retried, never fatal, and never touches `Pair`: the phone loses its
  browser until a restart, nothing else.
- **What the proxy guards against is the pages that browser loads**, which
  run as that user too. Checked on the address actually dialled, after
  resolution, so a name can't answer one way for the check and another for
  the connection:
  - *DNS rebinding.* The proxy resolves the name, so the browser can't
    pin an answer, and a page could flip its own name to
    `127.0.0.1` between two requests and read local services as its own
    origin. So a name may resolve to a loopback, private, link-local or
    tailnet (`100.64.0.0/10`) address only if nobody can register it: IP
    literals, `localhost` and `*.localhost` (RFC 6761; macOS resolves every
    one to loopback by itself), `*.invalid`, and any name `/etc/hosts`
    lists. Only the machine's admin can write that file, so a name in it is
    not attacker-controlled; that is how local nginx vhosts such as
    `app.example.local` work. A whole suffix (`.local`, `.internal`) is
    not enough, since a resolver can still answer for names under it. The
    file is read on the refusal path only, so edits apply without a restart.
    Anything else is a `403`.
  - *moomux itself.* A dial from the proxy arrives from this machine's own
    tailnet address, which whois admits, so the proxy's own port and
    `TailnetPort` on that address are refused.
  - *Descriptor exhaustion.* CONNECT tunnels and HTTP forwards share
    a limit of 256 active connections (`503` past that). A tunnel or
    forward idle in both directions for 10 minutes is closed.
- **Never point `tailscale serve` or Funnel at either port.** Connections
  it forwards arrive from this machine's own address, which whois admits,
  so that would open `CreateSession`, and the proxy, to whoever reaches
  the forward.

Deliberately not `tsnet`. Becoming a tailnet node of its own is the more
correct answer — it never touches the host's network stack, so there is no
way to fat-finger a bind onto the LAN — but it pulls the whole
`tailscale.com` module into a `go.mod` with ten direct requirements. Revisit
if binding proves fragile when the interface is down. Funnel stays off.

## The three channels

Everything moomux serves goes over one of three paths, and which one it uses
is the most important thing to understand about the protocol.

**Pull — one request, one response, connection closes.** Used for the things
a person *does*: create a session, rename one, add a project, change the
theme. Methods are dispatched by name.

**Push — the `Watch` stream.** Used for the things that *are true right now*:
what every session is doing, what its worktree looks like, what order to show
them in. Opened with `{"method": "Watch"}`, then one
`sessionview.Snapshot` per line until the client hangs up. `Conversation` is
the one other stream: one Claude session's transcript as chat items, sent as
appends rather than absolute state. See "Conversation" below.

**Raw — the `Attach` pty.** Used for the one thing that is neither state nor
an action: a live terminal. One request line in, one response line back, and
from there the connection *is* the pty — bytes both ways, no framing, until
somebody closes it. See "Attach" below.

A front end reads state off the stream and never polls for it. Rendering
makes zero requests.

```
                  ┌─────────────────────────────────────────┐
   agent logs ───▶│                                         │
   (fsevents /    │   internal/watcher    raw agent state    │
    sqlite /      │          │            keyed by path      │
    hook markers) │          ▼                               │
                  │   internal/sessionview                   │
   tmux ─────────▶│     · joins with tmux liveness           │
                  │     · labels, quips                      │
   git / gh ─────▶│     · git + PR status (cached, jittered) │
                  │     · first-prompt recovery              │
                  │     · display order                      │
                  │     · keeps tmux window titles in step   │
                  │          │                               │
                  │          ▼                               │
                  │      Snapshot  ──────┬──────────────┐    │
                  │                      │              │    │
                  │   internal/app ◀─────┼── requests ──┼──┐ │
                  └──────────────────────┼──────────────┼──┼─┘
                                         │              │  │
                              in-process │       socket │  │ socket
                                         ▼              ▼  │
                                    Go TUI         Mac app ─┘
```

Both front ends read the identical `Snapshot`. In-process it's a Go channel;
over the socket it's the same struct as JSON. There is deliberately no wire
type in between — a translation layer is where the last drift came from (the
served quip was picked from the raw state while the TUI picked its own from
the joined state, so a parked session's cow told the Mac app it was working).

## The push channel: `Snapshot`

```jsonc
{
  "sessions": [ /* session.Session, in display order */ ],
  "views": {
    "moomux:a": {
      "id":       "moomux:a",
      "state":    "needs-input",          // never an integer — see below
      "label":    "mooing for you",
      "quip":     "moo-ve this along, please",
      "prompt":   "fix the thing",
      "chat":     "interactive",
      "git_ok":   true,
      "dirty":    true,
      "pr":       {"state": "OPEN", "mergeable": "MERGEABLE", "ci": "PASSING", "unresolved": 0}
    },
    "moomux:b": {
      "id": "moomux:b", "state": "parked",
      "label": "in the barn", "quip": "mootering off for now"
    }
  },
  "cfg": { /* the whole config.Config: projects, folders, theme, settings */ },
  "usage": { /* Claude quota, optional — see below */ },
  "usage_setup": "not_installed",          // why usage is absent, optional — see below
  "update_available": {"current": "0.5.3", "latest": "0.5.4"},  // optional — see below
  "whats_new": {"version": "0.5.4", "releases": [ /* ... */ ]},  // optional — see below
  "poll_time": "2026-09-06T18:00:00Z",
  "err": ""                                // a scan failure, as text
}
```

A live, unarchived session can advertise `views[id].chat` as `interactive`
(Claude) or `read-only` (Codex). Use this hint for entry and labeling. It
does not authorize a write or identify an open conversation. Ignore missing
and unknown values and preserve the client's existing entry behavior.
When `check_chat_reply` is true, defer the read-only label until
`CodexMessages` reports access for the open thread. Older clients can
continue to open it as a reader.

A snapshot is **absolute state, never a delta**. A client that misses one
loses nothing; the next supersedes it. That's why coalescing a burst is just
"take the newest" (`mergeSnapshots` in `internal/tui/model.go`), and why the
TUI replaces its whole view map on every tick rather than merging.

### What each field spares a client

| Field | What a client would otherwise have to do |
|---|---|
| `state` | Join the watcher's **path**-keyed states against a **session-id**-keyed tmux-liveness map, from two independently-timed polls, and know that "tmux is gone" *is* what parked means |
| `label`, `quip` | Keep its own copy of the wording, and a hash-pick over the quip pools |
| `prompt` | Parse Claude's JSONL, codex's sqlite, and opencode's sqlite — then fall back to the stored prompt |
| `git_ok`/`dirty`/`unpushed` | Run `git status` and `rev-list` per session, on its own staleness schedule |
| `pr` | Run `gh pr view` per session, network-bound and rate-limited |
| `sessions` order | Float pinned sessions above the manual/recent-first sort |
| `cfg` | Notice that *another* front end changed the config — there is no other way to find out |

`pr.checks` is optional. It contains the latest timed runs, with `name`, an
optional `workflow`, and RFC 3339 `started_at` and `completed_at` timestamps.
An absent `completed_at` means the run was in progress at the last refresh.
Queued checks and statuses without run timestamps still contribute to `pr.ci`.

The last one is subtle and worth stating plainly: **`sessions` is already in
display order.** A client filters it (by project, by archived — those are the
client's own view state) and renders the result. It does not sort. Half the
ordering rule used to live in the core and half in each client, which meant
two front ends could list the same project differently.

### `cfg` is pushed, not just pulled

`Config` is also a pull method, and that's how a front end gets its first
copy. But a config a client only refreshed after *its own* writes went stale
the moment a second client attached: add a project in the Mac app and the
TUI would keep listing the old set, with the wrong theme and a stale folder
table, until it was restarted. So the config rides every snapshot, same as
everything else that is simply true right now.

Two rules for a client applying it:

- **`cfg` is absent, not empty, when there is no answer.** It's a pointer on
  the Go side and `omitempty` on the wire. The error-only snapshot
  `ipc.Client` emits when the connection drops carries none, and a client
  must not apply an empty config over the real one.
- **Ignore a snapshot older than your own last write.** Snapshots are built
  on the core's timer, so one built moments before your `SetTheme` can land
  moments after it and revert what the user just did for a whole interval.
  Compare `poll_time` against when you applied your own mutation's result —
  `applyStreamedCfg` in `internal/tui/update.go` is the reference.

What does *not* ride the stream is `config.Client` (`client.toml`): that
describes the machine a person is sitting at, not the sessions being
orchestrated, and the core has no method for it at all. See the front-end
split further down.

### `agents`: the agent/model/thinking table

`AgentOptions`'s answer, in every snapshot. claude's and codex's models come
from agent-usage's `models.json`, which agent-usage rewrites about hourly and
first writes minutes after install, so a table fetched once at connect goes
stale under a running client. Absent (an older core, the error-only snapshot)
means "no answer": keep the last one. A client with a form open keeps the
chosen model and thinking level by value across a new table.

### `usage` and `codex_usage`: agent usage, read from agent-usage

Optional keys: `usage` is Claude and `codex_usage` is Codex. Both are read from the `usage.json` that
[agent-usage](https://github.com/afitzgerald/agent-usage) writes every five
minutes (`~/Library/Application Support/AgentUsage/usage.json`, or
`$MOOMUX_USAGE_FILE`). The core only reads that file and never touches a
credential. `internal/usage` is the whole implementation.

```json
"usage": {
  "status": "ok",
  "updated_at": "2026-09-30T19:24:44Z",
  "windows": [
    { "kind": "session", "name": "5h", "percent": 40,
      "resets_at": "2026-09-30T21:49:59Z", "level": "ok", "headline": true }
  ],
  "limit_resets": {
    "available_count": 1,
    "redeemable_count": 1,
    "grants": [
      { "name": "Full reset", "count": 1, "expires_at": "2026-10-22T22:00:00Z",
        "windows": ["five_hour", "seven_day"], "is_redeemable": true }
    ]
  }
}
```

- **Absent means draw nothing.** The key is left out when there is no file,
  the file can't be decoded or has a `schema` other than 3, it has no
  matching agent entry, or that entry has neither local token history nor a
  known, non-idle quota status. That
  covers everyone not running agent-usage, and it is also what a core too old
  to send the key looks like.
- **`usage_setup` says why.** A sibling string key, set only when `usage` is
  omitted, so a client can tell the user how to turn it on instead of drawing
  nothing. Clients decode these strings verbatim:
  - `"not_installed"`: the file does not exist (agent-usage not installed, or
    never ran). Fix: `brew install afitzgerald/agent-usage/agent-usage` then
    `brew services start agent-usage`.
  - `"unreadable"`: the file exists but can't be read or decoded as JSON. Fix:
    check `~/Library/Logs/agent-usage.log`.
  - `"unsupported"`: it decodes but its `schema` isn't one this core reads.
    Fix: update moomux and agent-usage.
  - `"no_claude"`: no `claude` entry, no quota yet, or a status of `idle` or
    one this core doesn't know, and no Claude token history. Fix: sign in to Claude Code on this Mac and
    wait ~5 minutes.

  Both keys absent means a core too old to send either; treat it like
  `usage` absent with no reason. Old clients ignore `usage_setup`.
- `status` is `idle` (local tokens only), `ok`, `failed` (windows are the last good ones), `signed_out`
  (windows empty) or `stale`. `stale` replaces the file's own status when
  `generatedAt` is more than 15 minutes old, meaning three missed runs and a
  job that has stopped. It is re-evaluated on every snapshot, because a job
  that stopped writing is exactly the case where the file's mtime never moves.
  The file itself is re-read only when its mtime changes.
- `windows` keeps the file's order and is `[]`, never null. `kind` and
  `resets_at` are verbatim. `percent` is the share used, not remaining (the
  file's `percentUsed`); an integer, rounded half-up if the
  file ever carries a fraction, and `level` comes from the rounded value so
  the number and its colour always agree. `name` is the display name (`5h`, `Week`, the
  model for `weekly_scoped` or `codex_scoped`, or the humanised kind for one this core doesn't
  know, so a new window still gets a row). `headline` marks the ones to show
  inline. `level` (`ok` / `warn` ≥ 80 / `critical` ≥ 95) is the only place the
  thresholds live: clients colour by `level`, never by `percent`.
- `limit_resets` carries the provider's banked reset inventory from the last
  quota fetch. `available_count` counts resets held, including zero.
  `redeemable_count` counts resets usable at the time of that fetch when known.
  When the provider supplies `grants`, each contains a `name` and `count` and
  can include `expires_at`, covered provider `windows`, and `is_redeemable`.
  `cooldown_until` is optional. Dates are copied verbatim. An omitted inventory
  means the provider or agent-usage version supplied no inventory.
  A `failed` or `stale` status can carry the previous inventory.

`codex_usage` uses the same shape as `usage`; it is additive and older clients ignore it. Each agent is looked up by its `agent` key. A weekly window can be the only headline window. An idle or missing quota is omitted unless local token history exists. An optional `tokens` object gives `updated_at`, `window_days`, and summed `input`, `output`, `cache_read`, and `cache_write` counts across local daily history. These are local counts, not subscription quota. Empty history is omitted.

Clients format `resets_at` themselves because the countdown changes every minute.
The snapshot omits spend. The Apple clients decode this shape in
moomux-mac's `Sources/MoomuxKit/Core/Models.swift`.

### `update_available`: a newer moomux can be installed

The core polls GitHub Releases at start-up and hourly, and puts the result on
the snapshot so no client needs its own poll. Both versions are bare (no `v`).
`current` is the version the core runs, which is the one `brew upgrade` would
replace.

- **Absent means nothing to draw.** The key is omitted when the core is up to
  date, is a non-release build (`dev`), or has not heard from GitHub yet
  (offline, rate-limited, first seconds after start). A failed check keeps the
  last answer rather than clearing it. Old clients ignore the key.
- The local TUI reads the same field for its footer; `u` still runs its own
  on-demand check.

### `whats_new`: the release notes baked into this core

The release workflow bakes GitHub's generated notes for the last ten releases
into the binary (`internal/whatsnew`). The core parses them and serves the
result, so a client never parses markdown:

```json
{"version": "0.6.66",
 "releases": [{"version": "0.6.66",
               "sections": [{"title": "New", "items": ["..."]}]}]}
```

- `version` is the version the core runs. `releases` are newest first, bare
  versions, and only the ones with something user-facing.
- **Absent means nothing to show**: a `dev` build, or one built outside the
  release workflow. It never changes while the core runs.
- **"Seen" is the client's.** Each front end keeps its own last-seen version
  (the TUI in `client.toml`, `whats_new_seen`) and shows the releases after it,
  up to `version`. With nothing seen yet it shows the running release alone.
  `whatsnew.After` is the Go implementation; the Mac app ports it.
- `title` may be empty (a release from before the notes had categories).

### `state` is a name, not an integer

`watcher.State` marshals as `"unknown"` / `"parked"` / `"done"` / `"background"`
/ `"working"` / `"needs-input"`. `"background"` is a finished turn with a
shell the agent started still running; it is not waiting on the user, so a
client that notifies should treat it like `"working"`. A client that predates
a state must render an unrecognised name as unknown rather than fail.

The Go enum behind it is deliberately *ranked* — `NeedsInput` sits above
`Working` so a stale "busy" write can't hide it — which means those integers
exist to be reordered. As bare ints, one re-rank for a reason having nothing
to do with the wire would silently reassign every state a second front end
displays, with no compile error on either side. The names also match the
per-state colour keys `Themes` serves, so a client gets one vocabulary
instead of two.

### Repeats are skipped

Most ticks change nothing but `poll_time`, and a snapshot is hundreds of KB.
Sent on every tick, that was about 0.8 MB/s to a phone on the tailnet, or
about 3 GB an hour on cellular. So a connection skips a snapshot that matches
the last one it sent, ignoring `poll_time`, with two exceptions:

- **A nudge is always answered**, even with an unchanged snapshot. Clients
  wait for that frame and treat silence as a dead connection.
- **A heartbeat.** An unchanged snapshot still goes out at least every 30 s
  (`watchHeartbeat`), so a client that applied a write optimistically hears
  the core's answer.

Don't infer liveness from frame spacing: frames can be up to 30 s apart. To
check the connection, nudge and wait for the answer.

### Nudge: the client's half of the stream

The stream isn't one-way. Any line a client writes on a live `Watch`
connection is a nudge: *send a snapshot now, don't wait for the tick.*

```json
{"nudge": true}
```

It exists for the moments where waiting out the interval is visible — a
session just created, or just parked. It is not a substitute for the core's
own timer, which catches three things no event can announce:

1. **tmux dying.** A pane exits, a tab closes, someone runs `tmux
   kill-session` elsewhere. tmux notifies moomux of none of it.
2. **Time-based decay.** `Working → Done` fires when a timestamp gets old.
   The transition has no triggering event *by definition* — the thing that
   happened is that nothing happened.
3. **Staleness.** A worktree goes dirty from another terminal; CI flips on
   GitHub. Outside moomux entirely.

Where an event *does* exist, it's already used: the agent watchers are
fsevents-driven on darwin with a debounce, Claude Code reports an open
dialog in its own session file, and Codex and OpenCode v2 report their displayed
lifecycle state through OSC 7501 in the agent pane. OpenCode's root record
summarizes the client's tabs, including pending permission requests and question
forms. The core reads that pane's status with tmux liveness. It uses the SQLite and hook signals when the pane has no
native status, or when the command that published it has left the pane (an
agent quit and another started there). The timer is a floor, not the
primary signal.

## The pull channel

One JSON request line in, one response line out, connection closes. No
pooling and no multiplexing — a unix connect is tens of microseconds, and
independent connections mean a slow `CreateSession` never queues behind
anything.

```jsonc
// request
{"method": "RenameSession", "args": {"id": "moomux:a", "name": "new-name"}}

// response
{"result": {"session": { /* ... */ }}}

// error response
{"err": "not a git repository: /tmp/nope", "code": "not_git_repo"}
```

Most pull methods use shared `Args` and `Result` structs. `Changes` has its
own result types: its `commits` is a list, while `ChangeSummary`'s is a count.
Both travel directly under `result`.

One quirk to know before writing a decoder: **`args.req` is the only part of
the wire that isn't snake_case.** `session.CreateRequest` carries no `json`
tags at all, so it encodes with Go's field names — `{"Project": "moomux",
"Name": "a", "OpenTerminal": true}` — while every other struct here is
tagged. It is not worth changing: the tags would have to land in the same
release as the Swift side's, and nothing else reads the shape.

`code` names a sentinel error the client branches on, since `errors.Is` can't
survive a string round trip. Only sentinels a front end actually tests for
need one; today that's `not_git_repo`, which drives the "init it here / add
as plain folder" dialog, and `voice_setup`, which tells the chat view to show
its voice setup note rather than a failed clip (see `Transcribe`).

### Methods

**Read** — `Config`, `Sessions`, `AgentOptions`, `OpenCodeOptions`, `OpenCodeModels`, `OpenCodeModelCatalog`, `Themes`, `GhosttyConfig`, `CheckTmux`,
`SuggestedProject`, `WorktreeStatus`, `ChangeSummary`, `Capture`, `Diff`,
`ReadBaseFile`, `Changes`, `ConversationHistory`, `CodexMessages`.

`CheckTmux` takes no arguments and checks the running tmux server on the core
host. A successful response contains `result.tmux_mismatches`, a list of
user-facing diagnostics, omitted when all recommendations are met. A server
that can't be queried returns an error. Clients can call once in the background
on startup and warn only when a successful response lists mismatches. An older
core returns an unknown-method error.

`AgentOptions` builds claude's and codex's `models` from agent-usage's
`models.json`, with `"default"` first and no built-in fallback. Each model's
display name is in `model_names` and its thinking levels in `model_thinking`
(both keyed by model ID); `thinking` is then the list for model `"default"`,
every level any model offers. `models` is the full list. A picker leaves out
the IDs in `Config.excluded_models[agent]`, which `SetModelExcluded` edits.
`AgentOptions` also keeps the full agent list. Agent pickers leave out names
in `Config.excluded_agents`, which `SetAgentExcluded` edits; an existing
session can keep its current agent even if hidden. At least one agent must
stay visible.

`OpenCodeOptions` takes `args.project`. Its `result.opencode` contains the project's enabled model IDs, `default_model`, per-model `variants`, and visible primary `agents` with their IDs, names, and configured models. The first agent is the project default. A client passes the selected agent ID in `CreateRequest.OpenCodeAgent` and a selected variant in `Model` as `provider/model#variant`. With effort on default the client sends the model as selected. It leaves `Thinking` empty for native reasoning. The older `OpenCodeModels` method returns just `result.models`.

`OpenCodeModelCatalog` is the project-free pull for model visibility Settings
on the connected core. Omit `args` (or send `{}`).

```jsonc
{"method":"OpenCodeModelCatalog"}
{"result":{"opencode_catalog":{"models":["provider/alpha","provider/beta"],"status":"partial"}}}
```

- `models` is always an array (possibly `[]`). It contains exact model IDs,
  deduplicated and sorted lexicographically, from discovery in configured
  project roots, including plain-folder projects. It includes discovered
  models even when Moomux excludes them. New Session still calls
  `OpenCodeOptions` with the selected project for launch choices.
- `status` is `"complete"` when every configured root was read successfully
  (also when there are no configured projects), `"partial"` when some roots
  succeeded and others failed, or `"unavailable"` when there were projects
  but none could be read. Partial answers retain every ID from successful
  roots. A complete empty catalog is a genuine empty result; a partial
  empty catalog is inconclusive, and unavailable always has `models: []`.
  All three are normal results without `err`. Older cores return an unknown
  method error; treat discovery as unavailable.
- To show and restore saved exclusions, render the union of `models` and
  `result.cfg.excluded_models.opencode` from `Config` (also available as
  `cfg.excluded_models.opencode` on `Watch`). Treat the exclusion list as
  empty when absent, and use it even when discovery is unavailable. An ID
  present only in the exclusion list is still restorable:
  `{"method":"SetModelExcluded","args":{"agent":"opencode","model":"provider/retired","on":false}}`.
  `on: true` hides the ID. These settings apply across all projects on that core.

**Session lifecycle** — `CreateSession`, `EnsureTmux`, `StartFresh`, `DeleteSession`,
`KillTmux` (park), `Review`, `SelectWindow`, `ResizeAttach` (see `Attach` below),
`SendPrompt`, `PendingPrompt`, `SendKeys`, `SendText`, `Interrupt`, `SendCodexReply`,
`StopChatTurn`, `SteerChatTurn` (see their sections below).

`StartFresh` takes `args.id` and `args.agent` and returns `result.hint`.
It validates the agent and refuses a live session, including a live session
whose pane has changed directory. It starts in the existing worktree, without
replaying the stored prompt or running worktree-create scripts. The worktree,
branch, tags, permission policy and display metadata remain intact. Agent
launch options use defaults; session records do not store model, thinking or
OpenCode primary-agent selections. OpenCode requires v2's create-or-resume
session flag; a v1 installation gets an upgrade error before any mutation.

`session.claude_session_id` is core-owned too: the conversation a session's
Claude last had open, copied from Claude's own `sessions/<pid>.json` while it
runs, so recreating a dead tmux session resumes it (`claude --resume`).

The optional `session.conversation` object is core-owned resume state; clients
do not interpret or write it. It identifies the new conversation rather than
using an agent's “continue latest” option. For Codex and Antigravity, which
assign their own IDs, an exclusion set only establishes whether the history
changed. It does not establish ownership, even if exactly one new ID exists.
Native hooks capture the ID from the launched process: Codex supplies
`session_id` on SessionStart/UserPromptSubmit; Antigravity supplies
`conversationId` on SessionStart/PreInvocation. The core passes a random
generation and store/session identifiers in that process's environment.
The hook atomically checks the generation, agent, workspace and excluded IDs
before binding; it cannot replace an already-bound ID.
Codex requires `--no-daemon` support to isolate the launch environment and
normal user trust of the capture hooks in `/hooks`; no trust is bypassed.
If hooks are disabled, unsupported or untrusted, ordinary Attach refuses new
unbound history. The user must resume explicitly in the agent or choose Start
fresh. Already-pinned IDs still resume explicitly. Unreadable history also fails.
An unchanged history permits another empty launch with a new generation,
rejecting late callbacks from the preceding process. Resume state is saved
before launch; a failed launch cannot select unrelated history on retry.
A partial tmux creation is cleaned up; cleanup errors are returned too.

StartFresh, EnsureTmux and the other lifecycle mutations share a per-session
file lock across core processes. Clients call StartFresh once, refresh, then
attach. An older core's unknown-method error requires an upgrade, never a
fallback sequence of agent mutation and EnsureTmux. The Mac exposes this
operation, and the TUI opens the Start fresh agent picker with `F`.
The coordinated implementation plan and shared-contract location are in
[start-fresh-plan.md](start-fresh-plan.md).

**Files** — `SaveFile` takes `name` and `data` (base64) and answers `path`:
where the bytes now live on the core's machine, under a name that needs no
shell quoting. Both front ends attach files to a first prompt this way — a
photo picked on a phone has no path an agent on this machine could open, and
the Mac sends its dropped files the same way so there is one path — and put
the returned path into the prompt the way a terminal takes a dropped file. Capped at 32 MB, and
a long name is shortened to 100 characters, extension kept. Every request's
JSON is capped too, at a little over a largest `SaveFile`: past it the server
answers "request is over the … limit" and stops reading.

`ReadFile` is the mirror: it takes `id` (a session) and `path` (as tapped in
that session's pane) and answers `path` (resolved, absolute) and `data`
(base64). It is how the phone shows a file an agent mentioned — it cannot read
this machine's disk. A leading `~` is expanded to the home dir. A relative path
resolves against the session's active pane's current directory first (the
pane an attached client is showing) (an agent that ran
`cd Sources` prints paths relative to it), then the session's worktree; the
first that exists wins. A path that does not exist but ends in a compiler or
grep location — `:42`, `:42:7`, or either with the trailing `:` those tools
print — is retried with it stripped one piece at a time, so a real file named
`out:42` still wins over `out:42:7`. If a parenthesized path is missing, the
core removes one outer pair and retries the enclosed path with the same rules.
Location suffixes can appear inside or after the closing parenthesis.

Where a path resolves is not what may be served. After symlinks are resolved,
the file must be inside the session's worktree, `SaveFile`'s directory, or
`/tmp` (where agents write screenshots) — not the rest of the per-user temp
dir, which holds every app's files, and not the pane's cwd, which could be
anywhere. Neither `../` nor a symlink escapes, and the open goes through an
`os.Root`, so a symlink swapped in after the check doesn't either. It must be
a regular file (checked before opening — opening a named pipe would block),
capped at 32 MB like `SaveFile`. Errors are written to be shown to the user
as-is.

`Transcribe` takes `data` (base64): one recorded clip, in whatever format the
recorder wrote — a webview's MediaRecorder gives webm/opus or mp4/aac, and the
core doesn't need to be told which. It answers `text`: what was said, on one
line, for the chat view to put in its message box. The person edits it and
sends it as an ordinary message, so no audio reaches the agent. The core runs
ffmpeg (to 16 kHz mono wav) and then whisper.cpp's `whisper-cli`, both found on
its PATH, with the model at `~/.local/share/moomux/models/ggml-small.en.bin`
(English only). A 30-second clip takes about 2.5 s on an M4; the first clip
after the model is downloaded takes longer, once.

```jsonc
{"method": "Transcribe", "args": {"data": "GkXfo59ChoEBQveBAULygQRC84EIQoKE..."}}
{"result": {"text": "Hey, can you take a look at the session list?"}}
// nothing said (whisper's [BLANK_AUDIO] and the like are dropped): insert nothing
{"result": {"text": ""}}
// whisper-cli, ffmpeg or the model missing: show err as the setup note, as-is
{"err": "Transcribe: voice input isn't set up on the computer running moomux: whisper-cli is not installed; no model at /Users/me/.local/share/moomux/models/ggml-small.en.bin\n\nTo set it up, run this in a terminal on the Mac running moomux:\nbrew install whisper.cpp\nmoomux voice setup\n\nmoomux voice setup downloads the speech model (466 MB) to /Users/me/.local/share/moomux/models/ggml-small.en.bin. Or download it yourself from https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.en.bin and save it there.", "code": "voice_setup"}
// anything else is this clip failing, with no code
{"err": "Transcribe: could not read the recording: Invalid data found when processing input"}
```

`voice_setup`'s err keeps its first line's shape — what is missing, all at
once, so setting up is one trip — and adds, after a blank line, the steps
that fix it on the core's OS: `brew` on macOS, `apt` on Linux, and the same
in its WSL terminal on Windows, where moomux runs inside WSL2. The core
words them, so a client shows the whole err as-is, newlines included, rather
than install commands of its own (a Mac-only `brew` line is wrong for a
Linux core). The steps name `moomux voice setup`, which downloads the model
and checks the rest. A core from before them sends the first line alone.

A clip with nothing said answers `text: ""`: whisper's notes on what isn't
speech — `[BLANK_AUDIO]`, `[MUSIC PLAYING]`, `(crickets chirping)` — are
dropped, and a client inserts nothing. Digital silence still comes back as
whisper's `you`, but a real mic never records that. An older core answers
`unknown method "Transcribe"`.

`ResolveFile` takes the same `id` and `path` and answers only `path`: the file
`ReadFile` would read, by exactly the same resolution and refusals, without
reading it — so no size cap. It is for the Mac, which shares this machine's
disk and only needs the core to turn a relative or `:42` path into one it can
open itself.

`GhosttyConfig` takes no args and answers `ghostty`: `{"text": "...",
"files": ["/abs/path", ...]}` — the user's Ghostty config files on the core's
machine, so the phone can style its panes the way the Mac app does by reading
them locally. `files` is every config file found, in load order; `text` is
their contents concatenated in that order, each followed by a newline.
Unreadable and empty files are skipped. No config anywhere is still an
answer, not an error: `ghostty` present with an empty `text` and no `files`.
Cores older than this method answer "unknown method", which a client should
read the same way.

The load order is the contract, because later files override earlier ones.
It is ghostty's own `Config.loadDefaultFiles`, which the Mac app's
`AppState.ghosttyConfigPaths` mirrors, and the three must agree:
`$XDG_CONFIG_HOME/ghostty` (or `~/.config/ghostty` when that is unset or
empty — it replaces `~/.config`, it does not add to it), then
`~/Library/Application Support/com.mitchellh.ghostty`; in each, the legacy
`config` before `config.ghostty`. `config-file =` includes are not followed
and `theme =` is not resolved: the client handles themes itself, and ghostty's
embedded loader ignores includes anyway.

`Attach` and `Conversation` are method names too, but they are not on this
channel — see below.

`CreateSession`'s `Name` may be empty. With a `Branch`, the core names the
session after the branch; with no `Branch` but a `Prompt`, after the
prompt's first line (`"Add dark mode to the settings page"` →
`add-dark-mode-settings`). Either way it appends `-2`, `-3`, … if the name
is taken, so a client should send the empty `Name` rather than derive one
itself: it can't see which names are in use, and a second copy of the rule
drifts. The name the core picked comes back on the returned session. With
no `Branch` and no usable `Prompt` — none at all, or only filler words or a
dropped image path — it gets a random `session-<hex>` name, so an empty
`Name` never fails a create.

### `Capture` and `Review`: two holes that used to be shelled out

Both of these were the Mac app running `tmux` itself, which is legal for an
app on the same machine as the core and impossible for one that isn't. They
are core methods now, so every front end gets them.

`Capture` takes `args.ids` and answers `result.screens`: session id to the
visible text of the active pane of the session's **agent** window — the one
the agent runs in, not whichever window is current, which `Review` below
changes, and not necessarily the first, which a layout session's agent leaf
often isn't (tmux marks it with a `@moomux_agent` window option). The id mapping is the point — a
client asks about sessions and never needs to know what moomux called the
tmux session. An id that could not be captured (unknown, or its tmux died
between the poll and the capture) is **absent** rather than empty, because a
caller polling this on a timer to redraw a grid must not read a failure as
"the pane is blank" and wipe what it last drew. The whole set is one tmux
invocation with the captures joined by `;`, which matters: the grid polls
every live session every few seconds, and a process per session per tick was
the entire expense of that design.

Callers send the whole set in one request rather than looping — a grid asks
for **every live session, uncapped** (thirty is routine), and the batch costs
one tmux process whichever way. The rows come back unsplit: truncating them
to a tile's width is a rendering decision and belongs to the client.

`Review` takes `args.id` and opens (or reuses) a tmux window named `review`
in that session, running `git diff <commit>` plus `git status
--short --branch`, where `<commit>` is the one `Diff` would answer (see
"What `commit` says" below), resolved by the core before the window opens.
It returns a `hint`. A tmux window and not a patch the
client renders: the output reaches a real tty, so git colours and pages it
with the user's own pager — a configured `delta` is honoured — and the window
is somewhere to run `git add -p` from afterwards. The base is the session's
own `base_branch`, falling back to the project's, falling back to `main`,
resolved exactly as `Diff` resolves it, so the window and a phone's patch
never disagree.
Reuse is `respawn-window -k` then `select-window`, with `new-window` only
when there was nothing to reuse: killing the last window of a session kills
the session. Because it selects that window, everything else the core does
to a session — capture, the status-title rename, sending keys — addresses
the session's first window explicitly rather than its current one.

### `SelectWindow`: switch windows without typing the prefix

```jsonc
{"method": "SelectWindow", "args": {"id": "moomux:a", "delta": 1}}
{"result": {}}
```

`delta` is `1` for the next tmux window and `-1` for the previous one. It
reuses `args.delta`, as `MoveProject` does. The core runs `tmux next-window`
or `previous-window` against `=<name>:`, the exact-match target. Wrapping is
tmux's own. Any other `delta` is an error.

An unknown id is an error. A session whose tmux is not running is an error
too, and it is **not** revived, for the same reason as `Review`: reviving
relaunches the agent.

The app used to switch windows on a swipe by typing `C-b n`/`C-b p` into the
pane. With a remapped prefix those keys landed in the agent's prompt.

### `Diff`: the review as a patch

`Review` needs a tty to put the diff on, and a phone has none, so `Diff`
serves the same diff as data. It takes `args.id` and answers `result.ok`, `result.uncommitted`,
`result.patch`, `result.base`, `result.commit` and `result.truncated`:

```jsonc
{"method": "Diff", "args": {"id": "moomux:a"}}
{"result": {"ok": true, "patch": "diff --git a/x.go b/x.go\n…", "base": "origin/main", "commit": "3f9c…a1e0", "truncated": false, "uncommitted": ["x.go"]}}
```

**What is in `patch`.** Raw `git diff` text, `diff --git` headers included,
for the client to parse and render: `git diff --merge-base <base>` in the
session's worktree — commits since the merge base *and* uncommitted work —
with renames detected, and every untracked file `.gitignore` doesn't exclude
as a new file (`new file mode`, `--- /dev/null`). Deleted files, binary files
(`Binary files … differ`, no content) and symlinks (the link target as the
content, never the file it points at) appear the way `git diff` shows them.
Nested git repos an agent cloned into the worktree are left out. A type
change (a file that became a symlink, or back) is two sections under one
path, a `deleted file mode` then a `new file mode`. Mid-merge, a conflicted
file arrives as an ordinary two-way diff against the base with its conflict
markers as added lines — never `diff --cc`, which only a diff without a
commit argument produces.

**What `base` says.** The ref the patch was taken against. The base branch is
resolved exactly as `Review`'s is — the session's `base_branch`, then the
project's, then `main` — and tried as `origin/<base>`, then `<base>`. When
neither exists, or neither shares history with the branch, the diff falls
back to `HEAD` and `base` is `"HEAD"`: the patch is then uncommitted work
only, and a client should say so rather than label it "vs main".

**What `commit` says.** The full id of the commit the patch was taken
against: the merge base of `base` and the session's branch, or `HEAD`'s own
commit in the fallback. The diff runs against that id, not against `base`
by name, so the two always agree. It is there for `ReadBaseFile` below: pass
it back and the "before" side is read from the same commit, even if the base
branch has moved since.

**What `uncommitted` says.** The paths that differ from `HEAD`: staged,
unstaged or untracked, with both the old and the new name of a move. A file
in the patch whose `a/` or `b/` path is listed has local work; every other
file in the patch is committed on the branch. A worktree whose only changes
are its commits — an open PR, pushed, nothing local — sends a full patch and
no `uncommitted` at all. A client must not call that patch "local changes";
it tells the two apart by this list, never by `patch` alone. In the `HEAD`
fallback every file is in it.

Match the list against the patch; don't count it. It can name a path the
patch has no section for: one cut by the cap, or a committed edit reverted
to the base. It is taken just after the patch, so an edit landing between
the two can put a file in the list whose hunk predates it — over-marked as
local, never local work passed off as committed.

**Untracked files never touch the agent's index.** They are marked
intent-to-add (`git add -N`) in a throwaway copy of the worktree's index
(`GIT_INDEX_FILE`), so one diff process covers any number of them, and a file
moved with plain `mv` still reads as a rename rather than a delete plus a new
file. The worktree's real index is never written. Per-file
`git diff --no-index` was the first design; it forked once per untracked
file, and an agent's unignored build output made a single call take minutes.

**The format is pinned, whatever the user's git config says**, because a
client parses it: `a/` and `b/` prefixes (overriding `diff.noprefix` and
`diff.mnemonicPrefix`, which would otherwise produce `x x` or `c/x w/x`), no
colour, no external diff tool, and `core.quotePath=false`, so a non-ASCII
name arrives as UTF-8 (`a/café.txt`), not as `"a/caf\303\251.txt"`. A name
containing a tab, newline, `"` or `\` is still C-quoted by git, so a parser
needs git's unquoting for those. A name with a space makes the `diff --git`
line ambiguous (`a/my file b/my file`); the `---`/`+++` lines carry each path
alone, but git ends them with a tab in that case (`+++ b/my file.txt\t`),
which a parser has to strip. A new file's `---` is `/dev/null` and a deleted
one's `+++` is.

**The cap.** 2 MB of patch. Past it, the patch is cut at a file boundary —
never mid-hunk — and `truncated` is true; a first file over the cap on its
own leaves `patch` empty with `truncated` true. The wire is JSON, so content
that isn't valid UTF-8 (a Latin-1 file) arrives with U+FFFD in place of the
bad bytes. Responses aren't HTML-escaped, so `<`, `>` and `&` in code cost one
byte each, not six.

**Failure.** `ok` is false, with no error, for a plain project or a worktree
that isn't (or is no longer) a git repo, matching `ChangeSummary`; an unknown
session id is an error. It reads the worktree and nothing else, so a parked
session diffs exactly like a live one and nothing is revived.

All six result fields are `omitempty`, like the rest of `Result`: an absent
`ok` or `truncated` is `false`, an absent `patch`, `base` or `commit` is empty
— a clean worktree answers `{"ok": true, "base": "origin/main", "commit": "…"}`
with no `patch` at all.

### `Changes`: the session's Git changes

The core looks up the session's worktree by ID, including for parked sessions.
Clients can request a working patch, a page of unpushed commits or history, a
single commit with its message, or unchanged context for either side of a patch.
Keep the first page's head and unpushed comparison when requesting later pages.
An older core's unknown-method error lets the client fall back to `Diff`;
an error reading a known session's changes is an ordinary action error.

See the [core plan and shared contract](changes-plan.md) for the request and
reply definitions.

### `ReadBaseFile`: the before side of a `Diff`

`Diff` gives a client the patch, and `ReadFile` gives it a changed file as it
is on disk now. A client that renders a file whole on both sides (a markdown
preview, later an image) also needs the file as it was at the diff's base.
`ReadBaseFile` serves that:

```jsonc
{"method": "ReadBaseFile", "args": {"id": "moomux:a", "path": "docs/guide.md", "commit": "3f9c…a1e0"}}
{"result": {"ok": true, "data": "IyBHdWlkZQo=", "commit": "3f9c…a1e0"}}

// not in the base: a new or untracked file
{"result": {"commit": "3f9c…a1e0"}}
```

- **`path`** is repo-relative, as the patch names it (unquoted, prefix
  stripped): the `a/` side, so a renamed file is read by its old path. No
  `~`, no leading `/`, no `./` or `../`, no `:42` stripping. It is not `ReadFile`'s path, which is whatever a
  pane printed, and that is why this is a separate method and not a revision
  argument on `ReadFile`: the two would share an argument name and nothing of
  its rules.
- **`commit`** is the `commit` from `Diff`. Send it. Without it the core
  resolves the base again, exactly as `Diff` does (the same
  `gitwt.BaseCommit`), but the base branch can move between the two calls,
  and then "before" belongs to a different patch. Only a full commit id is
  accepted, never a ref name.
- **`ok`** is true when the base has the file, and `data` is its content
  (base64; absent for an empty file, so read `ok`, not `data`). `ok` absent,
  with no error, means the base has no file at `path`: show "new file", not a
  failure. `commit` names the commit read, in both cases.
- **Errors** are worded to show the user as-is, prefixed `ReadBaseFile:`, like
  `ReadFile`'s, and never carry git's argv: a directory, a submodule or a
  path inside one, a file over 32 MB (judged by its size before it is read,
  and worded as `ReadFile` and `SaveFile` word it), a malformed path or
  commit, a commit the repo does not have, a plain project (it has no base),
  a session whose worktree is missing or no longer a git repo, an unknown
  session. The missing worktree is where this differs from `Diff`, which
  answers `ok: false` there: here `ok: false` means "new file", which would
  be wrong.
- A symlink reads as its target, the way the patch shows it. A binary file
  reads as its bytes.

It reads git objects in the session's repo and nothing else: never the
worktree, never its index, and never tmux, so a parked session works without
reviving anything, as with `Diff`.

### `Attach`: the connection becomes the pty

```jsonc
// request — cols/rows are the initial terminal size
{"method": "Attach", "args": {"id": "moomux:a", "cols": 100, "rows": 40}}

// response, and the last JSON on this connection
{"result": {"ok": true, "attach": "9f2c…e41a"}}

// ...everything after this line is raw pty bytes, both directions, forever
```

The core revives the session (`EnsureTmux`, so attaching to a parked one
works and its tmux name is read *after* any migration), allocates a pty, runs
`tmux attach` on it, and copies both ways. **Closing the socket is the
detach** — there is nothing else to send, and tmux loses the client without
losing the session.

**`AttachExisting`** takes the same args and answers the same way, but never
revives. A parked session (or an unknown one) gets an `{"err": ...}` line
(`session "moomux:a" is not live`) instead. Clients send it whenever nobody
explicitly asked to start the session: a reconnect after a dropped
connection, a re-attach at a new size, an automatic attach on selection.
Reviving there would restart an agent that someone parked, possibly from
another device a minute earlier. The core checks liveness itself, because a
client's snapshot can be stale. If the session is parked after the check, the
attach ends instead of reviving it, because `tmux attach` never creates a
session. It is a separate method rather than an `Attach` flag. An older core
ignores unknown args and would revive, but it answers an unknown method with
`unknown method "AttachExisting"`, so the client can tell the two apart.

The attach is one more tmux client, not a replacement: the core runs `tmux
attach` without `-d`, so a phone attaching leaves the Mac app's pane (and any
desktop terminal) attached. Neither front end kicks the other; see "Every
tmux client shares one window size" below for what that does to the size.

No framing, no length prefixes, no multiplexing: a second thing to say means
a second connection. That is deliberate, and it is what makes a phone's
terminal a `receive`/`write` pair of closures over a socket rather than a
protocol to implement.

### Chat access and compatibility

The core identifies the conversation and tells the client which actions
are available. Keep the existing transport for each source. Claude streams
frames on `Conversation`. Codex returns one bounded `CodexMessages` page.
Both use `chat.Item` and the same `ConversationHistory` pull for older
messages. Keep the wire names and explicit `items: []` and
`more: false` values. Treat message IDs, cursors and tokens as opaque.
Scope them to the computer, Moomux session, source and transcript or thread.

| Evidence | What a client can do |
|---|---|
| `Watch` reports `chat` and optionally `check_chat_reply` | Offer Chat from the session list. Check the open conversation for access. |
| A verified read returns messages or a picker | Display the result. A manual selection grants read access only. |
| `more: true` and a nonempty `before` | Read the previous page on request. The cursor grants no write access. |
| `reply_busy: true` | Preserve the draft and wait for a fresh page. Busy alone grants no action. |
| `waiting_for` on a verified busy page | Explain what the agent needs. This grants no permission to answer. |
| `reply_token` on an idle automatic read | Offer Send for that thread and message revision. |
| `actions.steer.token` on an active automatic read with no wait | Offer Send as a follow-up to this turn only. |
| `actions.stop.token` on an active automatic read | Offer Stop for that turn. Discard the offer when the page or target changes. |
| `actions.question.token` on a verified input wait | Offer **Answer here**. Only an explicit choice to open it can join the thread to check the question. |
| An option from `OpenChatQuestion` | Submit that exact option for that exact pending question. Discard options on disconnect or a change of target. |

Request optional checks by name in `check_actions`. Ignore unknown names
and response fields. When a field is absent, keep reading and omit the
corresponding control. An older core may ignore new arguments. Give a
new guarded operation its own method so it cannot silently degrade to a
less specific command. Never use `Interrupt` or send a key as a fallback
for `StopChatTurn`.

For a chat write, a nonempty top-level `err` takes precedence over
`result`. Use `code` if supplied and avoid matching prose. `ok: true`
acknowledges the request. Check the next read to see when the agent finishes. An
`unconfirmed: true` result or a lost, malformed or contradictory receipt
after writing means the operation may have taken effect. Refresh the
conversation and let the user check. Never automatically replay a write.

Future actions need their own verified target and expiry rule. In
particular, an approval must name the pending request and its allowed
answers. A session's state, screen text or turn ID cannot identify that
request. Reading Chat must never start or resume an agent.

### `CodexMessages` (read only)

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a"}}
{"result":{"thread":"…","more":false,"items":[{"id":"512","role":"assistant","kind":"text","ts":"2025-11-01T12:00:00.000Z","text":"Done."}]}}
```

Each request names one Moomux session. The core verifies a running Codex
pane. A stored binding takes precedence and requires its exact thread ID.
For an unbound session, the core first checks for one rollout held by the
foreground Codex process. Multiple foreground rollouts are ambiguous.

When the foreground client holds no rollout, the core can check the shared
server. The daemon PID is only a hint. The client must have a connected
Unix socket to that Codex process. The check uses `lsof` on macOS and
`/proc` and `ss` on Linux. The server must hold the rollout and its
corresponding writer lock. Only top-level user threads from `codex-tui`
qualify. Codex can record their source as `cli` or `vscode`.

The core can identify the conversation without attaching a terminal.
It reads the marked pane without sending input. A visible session ID in
the Codex status screen identifies a verified writer. Otherwise automatic
selection requires a single eligible writer and a matching message from
the current turn. A short prompt also requires a full matching answer in
the current turn or immediately before the prompt. The core locates the
input box using the marked pane’s visible cursor and its surrounding
rules or blank padding. This works when Codex shades the input box.
Drafts, suggested prompts and unrelated earlier turns do not qualify.

Codex can replace the input box with a question or a command approval.
The core checks for that menu before looking for an input box, even if
the cursor is on a choice. It excludes the whole menu and requires the
latest complete user prompt above it. An automatic read with `check_reply`
also needs the corresponding active flag from the same live thread.
Either flag can confirm its menu when both are present. If the prompt
has scrolled off the screen or the checks disagree, fall back to the
picker. The menu never enables Send. Stop still requires its own token,
live turn check and second pane check.

An earlier page can use the same visible prompt and its signed history
cursor. The core checks the file and cursor boundary again. Reading
history grants no control and needs no live status lookup.

The core normally compares complete messages. It skips a recognized
Codex mode change notice when checking the answer before a short prompt.
For assistant replies it can also
match how Codex displays paragraphs, basic Markdown and words split at
the pane edge. A link label alone cannot stand in for a missing or
different destination. These checks use the same pane capture and
require no extra fields from clients.

When a reply scrolls off the top, Codex can pin a one-line preview of the
latest prompt. Outside a menu, the first row must match the full prompt
or the exact preview for the pane width with at least 24 prompt characters.
The preview needs a complete matching answer or the entire visible end of
the latest saved answer. That ending must span multiple indented rows and
at least 96 characters, starting at a word boundary. A partial transcript
item, a preview alone or the contents of the input box cannot qualify.

A client that supports the conversation picker can opt in on every read.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","allow_choices":true}}
{"result":{"thread":"","more":false,"items":[],"choices":[{"thread":"…","title":"Fix the missing receipt","started_at":"2025-11-01T12:00:00Z"}]}}
{"method":"CodexMessages","args":{"id":"moomux:a","allow_choices":true,"choice":"…"}}
```

When automatic selection fails, the core can return one or more eligible
shared-server writers in `choices`, newest start first. The list contains
no messages. Each row has a thread ID and may have a title from the local
session index and a start time from the transcript header. These labels
never establish identity. Never select a row automatically. A client can
repeat the automatic read without a choice. If the sole candidate is the
last independently verified chat, it may keep that chat's existing text
and local draft visible. Drop all actions until verification succeeds.

Repeat the chosen ID in `choice` on refresh. It can only filter the live
writers checked again for that request. It cannot override a saved binding,
an independently held rollout or an exact ID on the status screen. If a
choice stops qualifying, discard the displayed messages and request the
list again. Clients that omit `allow_choices` still receive a verification
error for ambiguous sessions.

A core operator can set `codex_no_daemon = true` in a project's section of
`config.toml`. A subsequent ordinary create or parked revive for that project
adds Codex's `--no-daemon` flag when supported. Codex still selects the same
resume mode and receives the same session flags. Clients can also change
this option with `UpdateProject`.

All paths require a unique rollout under the core's Codex sessions
directory with matching metadata ID and worktree. For a live lookup, the
file must also match the open file found through the process check.
The core never saves a binding or accepts a transcript path from the client.
Reading never attaches a terminal, resumes a thread or sends input.

The snapshot contains up to 100 complete messages. It accepts legacy
`user_message` and `agent_message` events and the text of completed
`UserMessage` and `AgentMessage` items with a matching thread ID in paginated
history. It checks the last 4 MiB first. If that window contains no user
message, it can extend to 16 MiB to recover a question buried by tool output.
IDs are byte offsets within this thread. A `cut` item was shortened. `more`
indicates that the read was bounded. `ts` is when Codex recorded the message.
Images, raw response items and partial writes are omitted. So are tool calls
and reasoning, unless the client asks for `work`, below.
If the core cannot verify a conversation, never substitute another session
in the same folder.

An automatic read with `check_reply: true` can include `waiting_for`
alongside `reply_busy: true`. The core uses the same verified `thread/read`
that checks whether the thread is active. A pending question gives
`input`, an approval gives `approval`, and both together give `input`.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","check_reply":true}}
{"result":{"thread":"…","items":[…],"more":false,"reply_busy":true,"waiting_for":"approval"}}
```

This is a status only. It identifies no request, choices or decision.
Work can continue while a question is open. Check Stop independently.
An idle thread, a pending send on its own, and read-only, picker and
history requests omit the hint. Each page replaces the previous hint.
Missing or unfamiliar values keep the normal busy display on a busy page.
Older clients can ignore the extra key.

#### What Codex did between messages

Ask with `work` to also get Codex's steps, on `CodexMessages` and on each
`ConversationHistory` pull for a Codex cursor:

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","work":true}}
{"result":{"thread":"…","more":false,"items":[
  {"id":"128","ts":"2025-11-01T12:00:00.000Z","role":"user","kind":"text","text":"Run the tests."},
  {"id":"512:0","ts":"2025-11-01T12:00:01.120Z","role":"assistant","kind":"tool_call","tool":"shell","tool_id":"exec-1","summary":"go test ./...","text":"{\"command\":\"go test ./...\"}"},
  {"id":"512:1","ts":"2025-11-01T12:00:09.340Z","role":"user","kind":"tool_result","tool_id":"exec-1","text":"ok"}]}}
```

Steps are the same items `Conversation` sends for Claude, in order among the
messages. `ts` on a call is when the step began and on its result when it
ended. IDs stay the same across reads.

| `tool` | Input in `text` | Result |
|---|---|---|
| `shell` | `command` | output; `error` when it failed |
| `apply_patch` | `files` | `patch`, one entry a file; the error output when it failed |
| `mcp__<server>__<tool>` | the tool's arguments | its text; `images` counts images left out |
| `web_search` | `query` | none |
| `view_image` | `path` | none |

A reasoning summary is a `thinking` item. Codex often records none.

- Codex files a step only when it ends, so a running command is not here yet.
- A step Codex adds in a later version is left out until the core knows it.
- Plans are left out. The plan tool is off by default, and Codex 0.180
  records its use only as code inside another call.
- Text and each step's diff stop at 2 KiB, with `cut`. A page holds about
  128 KiB of steps, newest first; `work_cut: true` says older ones between
  its messages were left out.
- Steps don't count toward the 100 messages or change `before`, `more` or a
  token. A step is never the message a reply answers.

- With `work` a page has an opaque `revision`. Send it back as `revision` on
  the next read: if the items are still the same, the answer has
  `unchanged: true` and `items: []`, and the client keeps the ones it has.
  All other fields are current, so replace those as usual.

A client that doesn't ask gets messages only, as before. An older core
ignores the arguments.

#### Earlier Codex messages

A page can include `before` when the core has found an earlier complete
text message. Send the cursor unchanged with the same Moomux session ID.
Use the existing method and frame shape for both agents. Keep the search
text on the client.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a"}}
{"result":{"thread":"…","transcript":"…","more":true,"before":"…","items":[ /* recent messages */ ]}}
{"method":"ConversationHistory","args":{"id":"moomux:a","before":"…"}}
{"result":{"reset":false,"more":false,"items":[{"id":"128","kind":"text","role":"user","ts":"","text":"Check the preview."}]}}
```

Each pull returns up to 100 messages in chronological order, strictly
before the first message of the previous page. Prepend those items. Keep
refreshing `CodexMessages` for new messages and current access. Only that
live read can enable Send or Stop. A history pull never consults the
control socket. A picker choice stays read-only.

The opaque `transcript` key on a Codex snapshot identifies the file and
the lifetime of its cursors. It stays fixed as the window advances. Keep
older pages only while that key matches and the recent messages overlap
in order. If the key changes or disappears, replace the displayed history
and discard pending pulls. The thread still identifies the conversation
for replies and drafts. Never send a transcript key as a cursor or token.

The core authenticates the cursor and rechecks the live session, the
original selection, the rollout file and the boundary record. Appending
new messages leaves an earlier boundary valid. A changed boundary, a
different session or a core restart invalidates the cursor. On a failed
pull, ignore any result and keep the displayed messages. Start again
from a fresh read if the cursor has expired. Discard outstanding pulls
when the conversation changes.

Each earlier page scans at most 16 MiB before its boundary. The core can
also check the recent window to verify the pane and look up to 16 MiB
behind the oldest returned message to confirm a next page exists. If no
earlier text is within reach, or the host predates Codex history, a page
can have `more: true` without a cursor. Show that the search covers only the loaded messages. A client
must never construct its own cursor or guess that it reached the start.

### `SendCodexReply`

A new client can request a reply check on an automatic read. Starting a
new turn requires a nonempty `reply_token`. With `reply_busy: true`, allow
drafting and check separately for an active follow-up offer. If neither
field is present the chat stays read-only. A picker choice, a saved binding or a
standalone client without a shared server cannot grant write access.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","allow_choices":true,"check_reply":true}}
{"result":{"thread":"…","items":[…],"more":false,"reply_token":"…"}}
{"method":"SendCodexReply","args":{"id":"moomux:a","thread":"…","token":"…","prompt":"Check both files."}}
{"result":{"ok":true}}
```

The core verifies the peer PID on the local Codex control socket against
the pane's connected server. It checks the loaded thread's ID, worktree,
rollout and status with `thread/read`. When sending, it checks the pane
and latest message again after connecting. It sends a single `turn/start`
with plain text for the same idle thread. It never types keys, changes
permissions, answers approvals or interrupts a turn.

An explicit refusal returns an error. If the request may have reached Codex
but the acknowledgement is missing, the result is `{"unconfirmed":true}`.
Refresh the transcript in either success or uncertainty. Never retry a send
automatically. The core rejects repeated sends for the same revision while
a write is in flight and for 30 seconds after a possible delivery.

### `SteerChatTurn`

An app can add text to a running turn. It must explain that the message
applies to the current reply and let the user decide when to send it.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","check_reply":true,"check_actions":["stop","question","steer"]}}
{"result":{"thread":"A","items":[…],"more":false,"reply_busy":true,"actions":{"steer":{"token":"F"},"stop":{"token":"S"}}}}
{"method":"SteerChatTurn","args":{"id":"moomux:a","thread":"A","token":"F","prompt":"Check the originals too."}}
{"result":{"ok":true}}
```

The core shares one live turn lookup across the requested actions. It
offers a follow-up only on a verified, active thread with an explicitly
empty list of active flags and a stable Codex server at least 0.177.4.
Missing or unfamiliar flags, questions and approvals suppress the offer.
Older clients and cores can continue to draft and wait for an idle turn.

The token binds the action, session, pane client, server, thread, rollout
and active turn. New assistant text during that turn leaves the token
valid. The core rechecks the live status, turn and pane before sending
one `turn/steer` with `expectedTurnId` and plain text to the same peer.
This never joins the conversation or submits an answer. A wait starting
during delivery can delay the message until the user resolves the wait.
The core serializes follow-ups and Stop on that turn across panes.

An acknowledgement must name that exact turn. It can precede the user
message in the transcript. An explicit rejection lets the app restore
the draft. Treat missing or contradictory acknowledgements as uncertain.
The core suppresses identical text for that server, thread and turn for
30 seconds after a possible delivery. Different text can follow. Never
retry automatically, queue a message locally or fall back to `SendCodexReply`.

### `StopChatTurn`

An automatic read can opt into Stop alongside the existing reply check.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","check_reply":true,"check_actions":["stop"]}}
{"result":{"thread":"…","more":false,"items":[…],"reply_busy":true,"actions":{"stop":{"token":"…"}}}}
{"method":"StopChatTurn","args":{"id":"moomux:a","thread":"…","token":"…"}}
{"result":{"ok":true}}
```

The core checks the foreground client's connected server and the same
thread, rollout and worktree as for Send. It asks the active server for
the newest turn only (`thread/turns/list` with `limit: 1` and
`itemsView: "notLoaded"`). The turn must be in progress with a nonempty
ID. Missing support, a time limit or a failed lookup leaves the page
readable. A pending send by itself never grants Stop.

The token binds the session, pane client, server, thread, rollout and
turn. New text during the same turn leaves it valid. The core checks
the current turn and the pane again before sending one `turn/interrupt`
with both IDs to the same peer. A stale token fails. Concurrent requests
for the same server, thread and turn share a reservation across panes.
After accepted or uncertain delivery, the core holds it for 30 seconds.
Keep the draft intact.

An `ok` receipt means Codex acknowledged the request. The turn can also
finish naturally while Stop is in flight. Refresh the conversation. A
queued message may already have started a new turn, with a different
token. Never repeat Stop or carry the previous request over to that turn.
Only a new user action can use the new token.

Stop requires a stable Codex server reporting at least 0.171.0. Earlier
versions could accept a stale turn ID during startup. Compare the
[earlier check](https://github.com/openai/codex/blob/rust-v0.170.0/codex-rs/app-server/src/request_processors/turn_processor.rs#L1504-L1548)
and the [runtime ID check](https://github.com/openai/codex/blob/rust-v0.171.0/codex-rs/app-server/src/request_processors/turn_processor.rs#L1533-L1615).
This restriction applies only to Stop. Moomux clients use the returned
action token for discovery and never compare agent versions.

### `OpenChatQuestion` and `AnswerChatQuestion`

Reading a conversation and joining it are separate operations. The core
can learn that Codex needs input from a passive read. Only a subscriber
receives the pending request ID and the exact options. A single turn can
ask the same question twice, with different request IDs.

```jsonc
{"method":"CodexMessages","args":{"id":"moomux:a","check_reply":true,"check_actions":["stop","question"]}}
{"result":{"thread":"A","items":[…],"more":false,"reply_busy":true,"waiting_for":"input","actions":{"question":{"token":"Q"},"stop":{"token":"S"}}}}
{"method":"OpenChatQuestion","args":{"id":"moomux:a","thread":"A","token":"Q"}}
{"result":{"header":"Album","question":"Which album?","options":[{"label":"Family","description":"Family photos.","token":"F"},{"label":"Trips","description":"Travel photos.","token":"T"}]}}
{"method":"AnswerChatQuestion","args":{"id":"moomux:a","thread":"A","token":"T"}}
{"result":{"resolved":true}}
```

The app requests `question` on an automatic reply check. The core shares
the existing Stop turn lookup if both actions were requested. A question
offer requires an active turn with only the input wait flag and a stable
Codex server at least 0.177.4, the version tested with the local daemon.
The offer binds the Moomux session, pane client, daemon, rollout, thread
and turn. It can stay the same across successive questions. The picker,
history reads and older clients stay passive. If an older core omits
the action, the app still shows any waiting hint.

Only the user's **Answer here** action calls `OpenChatQuestion`. The core
checks the pane, peer, loaded thread, wait, active turn and token before
calling `thread/resume` with only `threadId` and `excludeTurns: true`.
Codex can also use this method to load an inactive thread. Its protocol
has no atomic join-if-active operation. The core checks again after
joining and refuses to use a changed thread or turn. It sends no startup,
configuration, input or permission changes. It closes the subscription
after the check. Never call this method from a poll, retry or reconnect.

The core requires Plan mode and one blocking, non-secret
`item/tool/requestUserInput` question. It offers one to eight distinct
listed choices. The header and labels are limited to 256 UTF-8 bytes,
the prompt to 4096 and each optional description to 1024. Treat all
text as plain text. Leave free text, multiple questions, expiring
requests and approvals in Codex. Back dismisses the local card.

Only a deliberate choice calls `AnswerChatQuestion`. Its token seals the
turn and a fingerprint of the exact request, including the typed JSON-RPC
ID, item, question, option order and selected index. The app sends only
the session, thread and option token. The core verifies the turn seal
before joining again on a fresh short-lived connection. The replay must match
the option token. The core rechecks the pane and live request before
responding once on that connection. A changed request, lost authority or
core restart invalidates the options. The reservation covers all devices
and choices for this request while sending and for 30 seconds after
possible delivery.

`resolved: true` means Codex closed the request. Another client may have
answered first. The matching `serverRequest/resolved` notification tells
both clients only which request closed. Match the thread and typed ID,
ignoring notification metadata such as `emittedAtMs`. An explicit refusal
returns an error. A missing matching resolution after sending returns
`{"unconfirmed":true}`. In every case discard the choices, preserve the
draft and refresh the ordinary read. A further question needs another
explicit open. Never replay an answer or fall back to typing keys.

### `Conversation`: a Claude session as chat, appended

```jsonc
// request
{"method": "Conversation", "args": {"id": "moomux:a"}}

// first line: ok, or one error and the connection closes
{"result": {"ok": true}}
{"err": "no claude conversation found for this session"}

// then one frame per line, until either side hangs up
{"reset": true, "transcript": "…", "more": true, "before": "…", "recap": {"request": "Fix the retry count", "latest": "Updated the loop", "files": ["queue.go"]}, "items": [ /* the newest 300 */ ]}
{"reset": false, "more": false, "items": [ /* what Claude appended */ ]}
```

`Conversation` is a read-only stream. The core finds the live Claude session's
transcript, sends its newest 300 items, then checks the file every 500 ms
(100 ms with `draft`) and sends what was appended. Chat uses separate requests to send messages,
answer menus and interrupt a turn, as described below.

Which transcript: Claude's own per-process record,
`~/.claude/sessions/<pid>.json` (`CLAUDE_CONFIG_DIR` moves it), names the
conversation each running Claude has open by `cwd` and `sessionId`, and the
tmux pane it runs in (`tmux`). The newest record for the session's worktree
wins, preferring one whose tmux session is this session's: a plain project
runs every session in one folder, so a record naming another tmux session is
never used. Claude writes that pane once, at startup, so after a session
rename the record still has the old tmux session name; a record whose pane
id (`%572`) is one of this session's panes is this session's too, since tmux
keeps pane ids across a rename. The core asks again every 2 s, so a `/clear`
(which starts a new conversation) switches the stream.
`Session.Conversation`'s pinned ID is the fallback — it is set only by Start
fresh, so most sessions never have one. Neither found is the error above.
A fresh Claude records its conversation at once but writes the transcript
only with the first prompt: until then the answer is ok and an empty reset,
and the first messages arrive as appends once the file exists.

The chat follows the agent running in the session's pane now, not the agent
the session was started with (`agent`): nothing stops someone quitting
OpenCode and running `claude` in the same pane. Claude's record naming the
pane is what finds its conversation, whatever `agent` says. The other way
round, the core reads the agent pane's foreground program
(`#{pane_current_command}`); when it is another agent the answer is `<agent>
is running in this session; chat works with claude sessions only, for now`,
and on an open stream the next check sends an empty reset (clearing the
Claude conversation that agent replaced) and closes the connection, so a
client that reconnects hears why. An agent tmux sees only as `node` or `bun`
(an npm install) is not recognized this way. A session with no Claude
answers the error above; an unknown id answers `unknown session`. A core
older than this answers `unknown method "Conversation"`, and one older than
the agent-following change answers `chat works with claude sessions only,
for now` for any session not started with Claude.

**Frames are appends, not absolute state.** `Watch` resends the whole
snapshot because it is small; a transcript reaches 24 MB, too much to resend
on every change. So the client keeps a list and each frame says what to do
with it: `reset: true` replaces the list (the first frame, a new conversation
after `/clear`, or a file that shrank), `reset: false` extends it. `more:
true` says older items exist that were not sent. `items` is always a list,
never `null`. A line Claude is halfway through writing is held back until its
newline arrives, so no item is ever sent half-built.

**Text while Claude writes it.** The transcript gets a block only when it is
complete. Ask with `draft` to also get the reply in progress:

```jsonc
{"method": "Conversation", "args": {"id": "moomux:a", "draft": true}}

{"reset": false, "more": false, "items": [], "draft": {"id": "…", "text": "## Tea\n\nIt is old.\n"}}
{"reset": false, "more": false, "items": [ /* the finished block */ ], "draft": null}
```

- `text` is the whole reply so far, in the agent's own Markdown, never a
  delta. It grows by complete lines, so a long paragraph arrives at once.
  Like an item it is capped at 16 KiB, keeps its start, and then has `cut`.
- A frame without `draft` changes nothing. `null` removes the draft. A
  `reset` also removes it, unless that frame carries one.
- The frame with the finished block clears the draft, or replaces it with the
  next message's. `draft.id` is stable while one message grows, but is not the
  ID of the item that follows.
- A draft is not a message. Never store it, count it as read or add it to
  `items`. One that ends without a block (an interrupt, a killed Claude) is
  gone. An interrupt clears it with the transcript's marker, a killed Claude
  within a few seconds.
- At most ten draft frames a second. Thinking and subagents have none, and a
  short reply may finish without one.
- An app that first opens a chat in the middle of a message gets no draft
  until the next one. A reconnect within a minute gets the whole text.

A client that doesn't ask gets no draft frames. An older core ignores the
argument, so a missing `draft` means only that there is nothing to show.

The text comes from Claude Code's `MessageDisplay` hook (2.1.152 and later),
which runs for each batch of completed lines. The first request with `draft`
for a Claude that supports it adds one entry to the user's Claude Code
`settings.json`, beside any hooks already there. A running Claude picks it
up. The hook appends to `~/.local/share/moomux/live/<conversation>.<core pid>`
only if that file exists, and the core keeps it only while a client that
asked is connected, plus a minute. Otherwise the hook is one short `sh`
that writes nothing. If hooks are disabled or the settings file can't be
changed, the chat works as before without drafts.

**Recognizing a conversation.** A reset for a Claude transcript carries an
opaque `transcript` key, even before the first message. It stays the same
on reconnect and changes on a fork or `/clear`. Scope local reading progress
to the computer, session and key, then check that the saved item ID still
occurs exactly once. Appends inherit the key. Clear it on a reset without
one, including when another agent takes over. Older cores omit this field.
No request accepts it as a path or cursor.

**Earlier messages.** A truncated opening frame includes an opaque `before`
cursor. Send it back over a separate pull connection to read up to 300 older
blocks in chronological order. The first block already on screen is excluded,
even if the boundary falls in the middle of an entry.

```jsonc
{"method":"ConversationHistory","args":{"id":"moomux:a","before":"…"}}
{"result":{"reset":false,"more":false,"items":[ /* preceding blocks */ ]}}
```

Prepend only the result of this pull. Keep receiving live appends on the
stream. Each Claude page with `more: true` supplies a new `before`. The
oldest page omits it. An older core can send `more` without a cursor. In
that case limit search to the loaded messages. The core resolves the
session afresh for each pull.
A cursor identifies the transcript path, item ordinal and ID without exposing
a path or accepting one from the client. A missing boundary or a different
transcript is an error. Discard any outstanding page on a stream reset.

**Catch up.** When the opening frame omits older messages, the core provides
a `recap` from the entire transcript. It sends the first user text
(`request`), latest assistant text (`latest`) and up to three recently
edited files from successful recorded patches (`files`). Text excerpts
stop at 280 characters. Empty fields are absent. Current PR checks still
come from `Watch`. A live recap replaces its predecessor, and loading an
older page leaves it intact.

An item is one content block of one transcript entry (`internal/chat`,
`chat.Item`):

| Field | Set for |
| --- | --- |
| `id` | all: the entry's `uuid`, `:`, the block's index; stable across resets |
| `ts` | all: the entry's `timestamp`, as written |
| `role` | all: `user` or `assistant` |
| `kind` | all: `text`, `thinking`, `tool_call`, `tool_result`, `note`, `unknown` |
| `text` | text, thinking, a tool call's input JSON, a tool's output, a note's body, an unknown block's raw JSON |
| `tool` | `tool_call`: the tool's name |
| `summary` | `tool_call`: one line from its input; `note`: a tag name, `compacted`, `image` or `prompt`; `unknown`: the block type |
| `tool_id` | `tool_call`, `tool_result`: pairs a result with its call |
| `error` | `tool_result` that failed |
| `images` | how many images were left out: images are never sent |
| `patch` | `tool_result`: the file diffs Claude Code shows in its terminal, below |
| `more_files` | `tool_result` of a Bash command: how many more files it changed than `patch` lists |
| `cut` | `text`, or `patch`'s lines, was capped at 16 KiB |

`patch` is `[{"file": "/abs/path", "hunks": [{"old_start": 310,
"new_start": 310, "lines": [" ctx", "-old", "+new"]}]}]`. Claude Code keeps
it beside the result, in the entry's `toolUseResult`: Edit, Write and
MultiEdit's `structuredPatch` (one file, `filePath`), or the `bashEditDiff`
of a Bash command that changed files. Lines are verbatim, leading ` `, `-`
or `+` included. Their bytes together are capped at 16 KiB like `text`:
past the cap the remaining lines, hunks and files are left out and `cut` is
set. `toolUseResult` belongs to the entry, not a block, so an entry with
several results gives none of them a patch.

All but the first four are omitted when empty. Meta and sidechain entries,
empty thinking (most thinking blocks carry only a signature) and
whitespace-only text are skipped. A meta prompt Claude Code sent on its own
(`promptSource: "system"`: another session's message, a scheduled wakeup, an
idle notice) is the exception: it starts a turn, so it is a `note` with
summary `prompt`. User text that opens with a tag
(`<task-notification>`, `<command-name>`, shell output) is harness output, so
it is a `note`. Tool output is untrusted: a client puts it on screen as text,
never as HTML.

**The hang-up is the only way to stop it.** The client writes nothing after
its request; the core reads the connection only to notice it close, and then
stops polling. As with `Watch`, each write has a deadline, so a client that
stops reading is dropped rather than holding a goroutine forever.

### `SendPrompt`, `SendKeys`, `SendText` and `Interrupt`: the chat answers into the same pane

```jsonc
{"method": "SendPrompt", "args": {"id": "moomux:a", "prompt": "fix the test"}}
{"method": "SendKeys", "args": {"id": "moomux:a", "keys": ["2"]}}
{"method": "SendText", "args": {"id": "moomux:a", "key": "3", "text": "2 days"}}
{"method": "Interrupt", "args": {"id": "moomux:a"}}
// success
{"result": {"ok": true}}
// SendPrompt only, when Enter may have submitted the prompt
{"result": {"unconfirmed": true}}
// refusal
{"err": "a menu is open in the terminal; answer it first"}
```

All four methods reach the Claude Code pane the terminal shows, so chat and terminal
stay one session. Claude only: one running in the pane now, as the
`Conversation` stream follows, or a session started with Claude when the pane
shows no other agent.

`SendPrompt` types `prompt` into Claude Code's input box and submits it,
retrying Enter only while the same text remains and Claude is idle. Claude
can restore another draft immediately after accepting a message. The
conversation echo confirms delivery. It refuses when a menu is
open, or when the box holds text typed in the terminal (a dim suggestion in
an empty box doesn't count), rather than send that text along. Each Enter
waits until the box shows the text; if a menu opens first, the send stops
with an error and leaves the text in the box, since the menu would take
Enter as a pick.

A prompt that starts with `!` runs as a shell command, as typing it in the
terminal does: Claude Code switches the box to shell mode as the text is
pasted, and the box's marker turns from `❯` to `!`. The transcript then
records the command and its output as `bash-input` and `bash-stdout` notes.
A box already in shell mode counts as typed text, so `SendPrompt` refuses it
rather than send `!!cmd`, and `PendingPrompt` refuses to set it aside: Ctrl+C
empties a shell box but leaves it in shell mode.

If the Enter command fails or the core loses the pane after pressing
Enter, the core sends no more keys and returns `{"unconfirmed":true}`
in `result`. Keep the message pending until the transcript confirms
it. Restoring it to the editable draft could send it twice.

A refusal before Enter still returns an error. If the same prompt stays
visible and idle through all retries, the core reports that it remains
in the input box.

### `PendingPrompt` — inspect and set aside an unsent Claude draft

```jsonc
{"method":"PendingPrompt","args":{"id":"moomux:a","transcript":"…"}}
{"result":{"ok":true,"text":"the interrupted message","token":"…"}}
{"method":"PendingPrompt","args":{"id":"moomux:a","transcript":"…","token":"…"}}
{"result":{"ok":true}}
```

Use the opaque `transcript` from the current `Conversation` reset.
The first request only inspects the input. An empty prompt returns just
`ok`. Present the visible text and require an explicit choice before
returning a nonempty `token`. The host rechecks the session, the live
Claude pane, the transcript and the rendered input. It rejects ambiguous
identity, hidden attachments, a working turn, a menu or a changed preview.
For visible text it clears once with Ctrl+C. A folded paste sets
`stash_only: true` in the preview. Offer only to keep it in Claude for one
send. The host uses Ctrl+S to stash the original, which Claude can restore
after that send. Never put a placeholder in the editable draft. Both paths
check for an empty prompt and never press Enter. If confirmation fails or the connection drops, check the
prompt again. Keep the local draft and let the user decide what to send.

### Menu answers and Stop

`SendKeys` presses `keys` to answer a menu: a question, a permission prompt,
a plan to approve. Each one is a tmux key name from `1`-`9`, `Enter`,
`Escape`, `Tab`, `BTab`, `Up`, `Down`, `Space`; one to eight per call. In
Claude Code a digit picks an option at once (in a multi-select question it
toggles one) and Tab moves to the next question. A client reads the menu
with `Capture` while the session's state is `needs-input`, and again before
it sends a key. The core refuses if the input box shows or it cannot find
the cursor on a numbered option or a multi-select's Next or Submit row.

`SendText` types `text` into the menu option `key` names, the one that takes
typed text (a question's "Type something", a plan's "Tell Claude what to
change"), then presses Enter. Only Claude Code's cursor sends typing there,
so a client first moves the cursor onto that option with `Up`/`Down` (in a
multi-select a digit only toggles it). The core types only while the cursor
is on that option and it is still empty. It presses Enter only once the
selected option shows the full answer. If the core cannot verify the echo,
check the terminal before submitting. `text` is one line of at most 1000
characters.

`Interrupt` stops Claude's turn, the chat's Stop button: it presses Escape
once, as the terminal's "esc to interrupt" does. It presses only while
Claude Code's footer, below the input box, shows "esc to interrupt";
otherwise it refuses with `nothing to stop: Claude isn't working` and
presses nothing, since a second Escape at an idle prompt opens Claude Code's
rewind list, and in a menu Escape is `SendKeys`' answer. A core older than
this method answers `unknown method "Interrupt"`. Offer the terminal there,
since `SendKeys` refuses while the input box shows.

### What terminates a request

Worth stating plainly, because getting it wrong is silent and total.

**A request ends when its JSON value is complete.** The core parses with a
streaming decoder, so it needs *neither* a trailing newline *nor* an EOF. A
client may write its request and then read the reply on the same connection
without half-closing — which is the obvious way to write one — and that
works on every method.

This is not a free choice. An earlier build of the attach work read the
request as a line instead, and that broke every pull method for exactly such
a client: no error, no refusal, just nothing, on all of them at once, with
`nc` still working because `nc`'s stdin ends and half-closes. Same methods,
same args, same results, no version to notice it by. Don't reintroduce it.

Sending a newline is still the convention and costs nothing — `Watch` and
`Attach` both keep writing on the connection after the request, so neither
can ever half-close, and a terminator is how a reader on the other side
knows the line is done without waiting.

**The response side is the mirror, and the newline that ends it is
consumed.** This is the sharp edge of the whole design and it cuts both
ways. A JSON decoder reads a *value*, leaving the terminating newline — and
however much of the next thing arrived in the same packet — stranded in a
buffer the raw reader never sees. On the server that stray newline is an
Enter keypress typed into the agent's pane on every attach; on the client it
is a hole in the middle of tmux's first screen draw. So: read to the first
`\n`, parse that, and treat the very next byte as the pty. Both regression
tests exist (`TestAttachKeepsEveryByteWrittenBehindTheResponseLine`, and the
pane-line check in the e2e attach test). On the core's side that means the
request's terminator is stripped from the pty's input — one `\n` or `\r\n`,
never a bare `\r`, since an encoder writes `\n` while a terminal sends CR
for Return.

An error is only expressible *before* the switch to raw mode, so a failure
(unknown session, a session with no tmux name, a pty that wouldn't allocate)
arrives as an ordinary `{"err": ...}` line and the connection closes. After
the `"ok": true` line there is nowhere to put one. The resize token rides in
that same single line, so the read-one-line-then-raw split is unchanged.

**Resize.** `cols`/`rows` on the request are the initial size. A later one
can't ride the attach connection — it has no framing left — so the success
line carries `attach`, a token naming this attach's pty (128 random bits,
hex), and a resize is a one-shot call on a connection of its own:

```jsonc
{"method": "ResizeAttach", "args": {"attach": "9f2c…e41a", "cols": 60, "rows": 20}}
{"result": {"ok": true}}
// or, for a token whose attach connection has closed (or never existed):
{"err": "unknown attach"}
```

It calls `pty.Setsize` on the live pty, so tmux gets a SIGWINCH and redraws
in place, where a reattach would repaint the pane from scratch — the
software keyboard showing or hiding, or a rotation, is exactly that. The
token is valid only while its attach connection is open and is forgotten
when it closes. `ResizeAttach` follows the same listener and auth rules as
every other method; the token is what keeps one client from resizing
another's attach, so treat it like one.

Both halves are backward compatible. An older client ignores the extra
result key. A newer client against an older core sees no `attach` (or gets
`unknown method` from `ResizeAttach`) and falls back to detaching and
reattaching at the new size, which is all an older core ever offered.

A missing or nonsensical size — on `Attach` or `ResizeAttach` — becomes
80x24, never 0, which makes tmux draw nothing at all and reads as a hung
connection.

`TERM` is fixed at `xterm-256color` on the pty. The terminfo entry has to
exist on the *core's* machine, which is the reason not to take the client's
word for it.

### Every tmux client shares one window size — and we leave it alone

Worth writing down because it looks like a bug and it is not, and because
the obvious fix is worse than the problem.

A phone attaching to a session someone is working in resizes that session's
window for *everyone*, because tmux gives a window one size shared by every
attached client. Measured on tmux 3.7c with real 200x50 and 80x24 clients:
under tmux's default `window-size latest` the window follows whoever acted
most recently, so the phone attaching drops the desktop to 80x23 — and the
desktop's **next keystroke springs it straight back** to 200x49. It is
transient, not sticky until detach.

`window-size largest` would pin the window to the biggest client and spare
the desktop entirely. moomux deliberately does **not** set it: the desktop's
letterboxing self-heals on the next keypress, while `largest` would hand the
phone a 200-column window cropped to its ~50, to be panned and pinch-zoomed
one line at a time. The cost lands on the client least able to absorb it, to
fix something that already fixes itself.

Two details for anyone revisiting this. It only differs with **two clients
attached at once** — a detached session keeps its size under either setting,
and a single client is followed under either. And `window-size` is a
*window* option that a new window does not inherit, so setting it would mean
re-asserting it at every session and window moomux creates, not once.

What does not spring back: output already emitted into a plain shell pane
stays hard-wrapped at the narrow width. A full-screen TUI (the agent pane)
redraws on SIGWINCH and recovers completely.

### The core never opens a terminal

Not on any method. Which emulator to launch, which of its tabs a session is
already in, and whether closing one is even meaningful are facts about the
machine a human is sitting at — and the core is not reliably that machine's
process. A `moomux serve` core started by launchd has no `TERM_PROGRAM` and
no `$TMUX` at all, so `terminal.Detect()` over there answers for the wrong
process.

So every front end goes through `terminalBackend` (`main.go`), which
decorates a backend — the core in-process, or the core over the socket,
identically — and does the terminal work itself. The local TUI, `moomux ui
-socket` and the `moomux park` worker all use it. `internal/app` doesn't
import `internal/terminal`.

What that leaves on the wire:

- `EnsureTmux` revives a parked session's tmux and agent, stamps
  `LastOpened`, and returns the `hint`. This is the whole of the core's
  "make this session usable" job.
- `OpenSession` **is** `EnsureTmux` — same call, kept because `tui.Backend`
  has an "open" verb that `terminalBackend` overrides, and `App` and
  `ipc.Client` have to satisfy it to be wrapped. There is no `OpenSession`
  method on the wire any more.
- `CreateSession`'s `req.OpenTerminal` is a statement, not an instruction:
  *a terminal is being opened for this session by the caller*. The core acts
  on it only by stamping `LastOpened` and skipping the "started in
  background — attach with…" hint that would otherwise be the user's only
  way in. It never opens anything.
- `KillTmux` and `DeleteSession` kill tmux and stop there. Closing the tab
  is `terminalBackend`'s, which resolves it *before* the call (the lookup
  below joins on tmux's attached clients, so after the kill there's nothing
  to find) and closes it *after* (closing first can take the tmux client
  down before the kill is issued).

There is no tab handle at all. `session.TermTabID` is gone, and so is the
`TabReopener` interface that produced the handles: each terminal finds the
tab a session is open in by joining `tmux list-clients` to what it can
report about its own tabs — tty (`#{client_tty}`) for iTerm2 and
wezterm, foreground-process pid (`#{client_pid}`) for kitty, which exposes
no tty. Nothing is persisted, and the tab survives a restart of the front
end or of the terminal. A stored handle would have done neither: kitty tab
ids and wezterm pane ids restart from zero with the process, so a remembered
one can name a stranger's tab.

**Session edits** — `SetSessionTags`, `SetSessionPrompt`, `SetSessionAgent`,
`RenameSession`, `SetSessionArchived`, `SetSessionPinned`, `SetSessionProtected`,
`ReorderSessions`.

`SetSessionProtected` (`id`, `on`) sets `protected` on the session.
`DeleteSession` refuses a protected session with an error, so a client
should hide or disable its delete action for one rather than rely on that.

`SetSessionPinned` (`id`, `on`) is display only: a pinned session is listed
first within its group — its project's loose sessions, or its folder's
members — in both `Rows` and `FolderRows`, and its stored `Order` is left
alone so unpinning puts it straight back. A folder is still anchored by its
first *unpinned* member, so pinning a session inside a folder floats it to
the top of that folder without dragging the folder to the top of the
project.

`ReorderSessions` takes the caller's fully-resolved final order (`ids`), not
a session plus a delta. A front end already knows the exact order it is
displaying, including the swap the user's keypress just made; re-deriving
sibling order in the core meant guessing at a list the client had already
filtered and sorted differently, and two rapid moves each carrying their own
delta could complete out of order and revert one another. The one exception
to "verbatim" is pinning: `ids` orders the pinned sessions among themselves
and the unpinned ones among themselves, but each group keeps the stored
slots it already held, so the pins' float to the top of the screen is never
written into `Order`. Sessions not named
in `ids` are untouched, and an id that no longer exists is skipped rather
than failing the whole write.

**Folders** — `CreateFolder`, `SetSessionFolder`, `RenameFolder`,
`SetFolderCollapsed`, `DeleteFolder`, `ReorderFolders`,
`SetProjectCollapsed`.

Folders are **one flat global namespace**, not one per project: the name
*is* the id across every project (trimmed, and rejected if empty or
carrying a control character — see `config.CleanFolderName`; validation is
here rather than in a form handler because a form is one front end's
business). None of these methods takes a project, and `CreateFolder`
therefore refuses a name any project is already using. The old
`projects.*.folders` table is a migration source only: `config.Load` folds
it up into `config.folders` (merging identical names, AND-ing their
collapsed flags) and clears it, so a client reading the per-project map
sees nothing. That migration is destructive to old readers the moment a new
binary saves, which is why there is no version handshake and no
accepted-and-ignored `project` argument here.

The split is otherwise unchanged: a folder's own display state lives in
config under `Config.Folders`, while *membership* lives on each session as
`Session.Folder` — a bare global name now, same JSON, wider scope. So
`RenameFolder` and `DeleteFolder` return a config snapshot but also rewrite
every member session, in every project, and `SetSessionFolder` — which
creates the folder on its first use — is the one session mutator that
returns both a session and a config snapshot. A member pointing at a folder
name that isn't in `Config.Folders` renders as if the metadata were
zero-valued rather than disappearing, which is what keeps those two writes
not needing to be one transaction.

A folder is also deleted automatically when its last member leaves it:
`SetSessionFolder` moving the last member out, or `DeleteSession` removing
it, prunes the folder's `Config.Folders` entry. Only that transition
prunes, so a folder created with `CreateFolder` and never filled stays until
renamed or deleted. Archived members still count as members.

A folder now *does* carry a position: `FolderMeta.Order`, set by
`ReorderFolders(names)`, which takes the complete order and numbers it
`1..N` — the same "the client sends the order it is displaying, the core
never guesses one from a delta" contract as `ReorderSessions`. 0 means
never positioned and sorts last; ties break by name.

Unlike `ReorderSessions`, though, it is **total on its own**: it keeps
counting past `names`, numbering every folder it wasn't handed after them
in their existing relative order. A session left out of a reorder is
normally a *hidden* row the client still knows about and still sends back,
but there is no `Hidden` affordance at the folder level at all — a client
showing a subset of folders is showing its own filtered view and has
nothing to send for the rest. Renumbering only the named ones would leave
two disjoint `1..N` spaces interleaved. Unknown names are skipped rather
than rejected, so a reorder racing someone else's `DeleteFolder` doesn't
fail wholesale.

That position indexes **only the folder-first top level**
(`Snapshot.FolderRows`). The project-first `Rows` still anchor a folder to
its first member, and that is the point. An earlier version stored a
per-folder order in the same units as `Session.Order`, and the two had to
*interleave in one list*: a folder header and a loose session competed for
the same slot in one project's rows, while `ReorderSessions` renumbered
only the sessions it was handed. So they drifted the moment anything was
reordered while a folder was collapsed, and in a project nobody had
manually reordered (every `Order` is 0 there) a collapsed folder rendered
at the bottom of the list instead of where its members were. Folder
`Order` indexes a different *level of the tree* — folders against folders,
in a list `Session.Order` has no entries in — so there is no shared list
for the two spaces to drift apart inside of. That is the structural
difference, not a tidier implementation of the same idea.

`SetProjectCollapsed` is the same idea one level up: whether a project's own
group is collapsed, for a client that renders projects as a tree.
`config.Project.Collapsed` is served like any other config field. The TUI
has no caller for it — it shows one project at a time — and that is fine:
display state belongs with the rest of the state, not in one front end's
private preferences.

### `project_emoji`: a derived glyph that must not become a choice

Every response that carries a config snapshot (`Config`, and every mutator,
which attaches the post-mutation snapshot) also carries `project_emoji`: a
top-level map of every project name to `config.ProjectEmoji(name)` — the
project's own `emoji` if it set one, else the `moomux` -> cow special case,
else a deterministic pick from `ProjectEmojiPalette` by name hash. That is
the glyph the TUI draws, so a client renders the same one without a second
copy of the palette in its own language.

It is serve-only: the server fills it when it builds the response, and no
client ever sends it back. And it is deliberately a top-level map rather
than a field on `config.Project` — `UpdateProject` replaces the whole
project record, so a front end that round-trips a project it was served
would persist a palette pick as the user's own emoji, which is exactly the
trap `collapsed` sets. Keep derived-per-name data out of the record.

Older clients ignore the extra key (`omitempty`), and a client talking to an
older core sees no key at all — fall back to `Project.emoji` there.

### Rows: the list layout, derived once

`Snapshot.Rows` is `Sessions` laid out as display rows, keyed by project:
each entry is a folder header or a session, in the order a client draws
them. Headers carry their collapse state and their member counts for both
the active and archived views; a session inside a collapsed folder is
present but marked `hidden`, and one inside any folder names it, so a
client can indent without joining back to the session.

This exists for the same reason `Sessions` is served in order rather than
sorted per client: grouping sessions under a folder, deciding where a
header goes, and knowing what a collapsed folder is hiding are all
derivations, and a second front end doing them in its own language is a
second chance to disagree about what a project looks like. Clients walk
`Rows` and render.

`Snapshot.FolderRows` is the same layout turned inside out, for a client
that groups by folder first: one global list (not keyed by project) of
`folder` / `project` / `session` rows — folders in `Order`, a project
subheader under each for every project with members there, and that
project's members under it. Memberless folders live here, and only here: a
project's `Rows` emit a header only for a folder with a member in that
project, or every project would sprout a dead header for every folder in
existence. Collapsing a folder marks its subheaders and sessions `hidden`,
the same contract as `Rows`.

A hidden row is still a row. Manual reorder sends back the project's
*entire* order — hidden and archived rows included — because
`Store.Reorder` numbers what it is handed `1..N`, so any session left out
keeps a stale `Order` that then interleaves with the renumbered ones.
`sessionview.Blocks`/`Reorder` are the in-process helpers for computing
that; over the wire it is still just `ReorderSessions` with the full list.

**Projects** — `AddProject`, `InitProjectAndAdd`, `AddPlainProject`,
`UpdateProject`, `RemoveProject`, `MoveProject`.

`projects.<name>.codex_no_daemon` reports the project's Codex launch
preference. `true` opts this project in to running Codex with an embedded
app server. `false` and `null` leave backend selection to Codex. The key is
present even when its value is `null`, so clients can distinguish this
default from an older core that omits the key. In `UpdateProject`, send
`true` or `false` in `args.proj` to change the setting. An omitted key or
`null` preserves the current setting.

`RenameProject` takes `name` (the current name) and `new_name`. It renames
the project in the config and its order, sets `project` on every one of its
sessions (archived ones too), and moves
`~/.config/moomux/userscripts/<name>/` to the new name. Session `id`s,
worktree folders, branches and tmux sessions keep their old names, so live
sessions run on untouched; an `id` is only a key after creation, as it is
after `RenameSession`. It refuses a name already taken, a name that is not a
valid project name or is an event name (`worktree-create`,
`worktree-delete`), an existing userscripts folder for the new name, and a
rename while this core is still creating a session in the project.

**Userscripts** — the setup scripts under `~/.config/moomux/userscripts/`
(see the README). `project` is the scope: empty for every project, or a
configured project's name. `event` is `worktree-create` or
`worktree-delete`.

```jsonc
{"method":"ListUserscripts","args":{"project":"demo"}}
{"result":{"userscripts":[
  {"event":"worktree-create","name":"10-env.sh","executable":true,"size":120},
  {"project":"demo","event":"worktree-create","name":"seed.sh","executable":true,"size":64}]}}
{"method":"ReadUserscript","args":{"project":"demo","event":"worktree-create","name":"seed.sh"}}
{"result":{"data":"IyEvYmluL3NoCg=="}}
{"method":"WriteUserscript","args":{"project":"demo","event":"worktree-create","name":"seed.sh","data":"IyEvYmluL3NoCg=="}}
{"method":"DeleteUserscript","args":{"project":"demo","event":"worktree-create","name":"seed.sh"}}
```

`ListUserscripts` answers the global scripts, then the project's (when
`project` is set), each in the order they run; `userscripts` is absent when
there are none. `data` is base64, capped at 1 MB. `WriteUserscript` creates
or replaces a file atomically: a new script is made executable (only
executable scripts run), and an existing one keeps its mode, so a script
turned off with `chmod -x` stays off. A name must start with a letter or
digit and use only letters, digits, `.`, `_` and `-`. Every path is opened
through an `os.Root` on the userscripts folder, so neither `..` nor a
symlink reaches outside it.

These five methods arrived together. A client probes `ListUserscripts`: an
`unknown method` error means the core has neither, and the client hides
project renaming and the script editor.

**Settings** — `SetTheme`, `SetAutoSubmitDefault`, `SetSortRecentFirst`,
`SetAutoTmux`, `SetCompactDetail`, `SetTerminalPane`, `SetModelExcluded` (`agent`, `model`, `on` = hidden),
`SetAgentExcluded` (`agent`, `on` = hidden).

Front-end-owned settings deliberately have no method here — see "act on the
right one" below.

Every config-mutating method returns the **post-mutation config snapshot** in
its own response, so a settings change costs one round trip rather than two.
Session mutators do the same with the updated session.

**Pairing** — `Pair`, **on the unix socket only**: over the tailnet listener
it is refused before dispatch (see "Where the core listens" above). It takes
no args, turns the tailnet listener on if it isn't, and answers `pairing`:
`link` (the `moomux://connect?host=…&name=…` URL the iPhone scans),
`name` (this machine's Tailscale host name), `owner` (the Tailscale login a
phone must be signed in as), and `turned_on`, present and true only on the
call that saved `tailnet_listen` (it was off in `config.toml` before this
call) — the one after which a front end says who can now reach this
computer. That is not necessarily the call that started the listener.
Pairing again, or a second phone, changes nothing. The contract's errors —
no Tailscale, Tailscale off, a tagged node, Tailscale changed since the
core started, the listener not up yet — are whole sentences, worded once,
in the core, and meant to be shown verbatim by `moomux pair` and the Mac
app; anything else is a diagnostic. It runs `tailscale` three times, 5s
timeout each, and may wait 5s more for the bind, so a client's deadline
should allow over 20s. It returns no config: the `tailnet_listen` it saves
reaches clients on the next snapshot's `cfg`. Cores older than this method
answer `unknown method` — a `brew upgrade` whose service wasn't restarted —
and can't word that themselves, so each front end does: `moomux pair` says
"The running moomux core is older than this command. Restart it
(`brew services restart moomux`), then try again.", and the Mac app says
"This moomux core is too old to pair — upgrade it."

### `CreateSession` is a transaction, not a call

It takes one `session.CreateRequest` and the core runs the whole sequence:

```
worktree + branch  →  tmux pane + agent
                   →  file into folder
                   →  attach PR tag
                   →  compose the first prompt
                   →  store it on the session
                   →  type it into the pane (submit if asked)
```

The terminal is the one step that isn't in there — see "The core never
opens a terminal" above.

Composing that prompt means: prefix the thinking level *for agents with no
launch-time flag for it*, then append the ticket and PR URLs. Which agents
those are is derived from `reasoningEffortFlag`, not from a hardcoded name,
so "codex gets a real `-c model_reasoning_effort` flag, claude and
antigravity an `--effort` flag, everyone else (opencode) the magic word" has
one source. (The one
gap: agy rejects `--effort` alongside `--model`, so a named agy model drops
the level entirely rather than falling back to the prefix — `buildAgentCmd`
logs a warning and the new-session form says so on both rows.)

**Once the pane exists, the session is real.** Nothing after that point may
turn a partial failure back into a failed create — a PR tag or a first prompt
that doesn't land comes back as a `hint` on an otherwise successful result. A
client reporting it as a failure would show nothing while the session, its
worktree and its branch all sat there.

This is a transaction rather than six ordered calls because it is the
sequence a front end most easily gets subtly wrong. It used to be six calls
made in order by the TUI, and `moomux spawn` — the only other caller in this
repo — had already drifted: it composed the prompt differently and never
stored it, so a spawned session showed no prompt in the list, ever.

### Things that stay a pull, on purpose

- **`Sessions`** — the cold start, before the first snapshot, and the moment
  right after a mutation this client made, where the streamed list is a beat
  behind the store.
- **`ChangeSummary`** — the delete dialog's own check: file and commit
  counts, from which it also derives dirty/unpushed. The snapshot carries a
  status, but it can be up to a minute old, and this is the guard before a
  destructive action. It is local git only, on purpose.
- **`WorktreeStatus`** — the same dirty/unpushed answer, but it also
  refreshes the remote ref with a `git fetch` when due. The TUI's dialog
  used it until that fetch (2-4s measured) proved to be most of the wait;
  a stale remote ref can only over-report unpushed commits. Still served.
- **`Diff`** — the session's patch, fetched when someone opens it. It can be
  megabytes and costs a git run each time, so it is not streamed on every
  snapshot.
- **`ReadBaseFile`** — one file's before side, fetched when someone opens that
  file.

## Rules for adding to this

**Serve resolved values, not raw ones.** A Go method that encodes semantics
the JSON doesn't carry is a rule every other front end has to reimplement.
`View.label`, `View.prompt` and the served display order are this pattern
done right; `config.Themes()` is the same idea for colour.

**Ask on the right machine.** Over the socket, the client and the core can be
different hosts, and anything derived from `$HOME`, `os.Getwd()`,
`runtime.GOOS` or the filesystem must be answered by the core.
`SuggestedProject` (the add-project prefill) and `AddProject`'s path warning
both exist because the front end was answering for itself.

**...and act on the right one.** The mirror image: a few things happen on the
*viewer's* machine, not the orchestrator's — opening a window on their
screen, reading their clipboard, launching a GUI app they can see. Those are
the front end's to run, and their settings are the front end's to store, in
`config.Client` (`client.toml`) rather than `Config`. The test is whether the
value describes the machine someone is sitting at or the sessions being
orchestrated. Get this backwards and you get a setting that configures one
host and executes on another: the TUI's diff tool (`diff_tool`, the `D`
shortcut — see `internal/tui/difftool.go`) is the worked example, and the
core has no method for it on purpose. Nothing in `internal/app` or
`internal/ipc` should ever mention `config.Client`.

Terminals are the other worked example, and they were the counter-example
until recently: the core opened them itself, because a tab looked like
session state — `CreateSession` opened one mid-transaction and a
`TermTabID` was stored on the session. It isn't. A tab is a thing on
somebody's screen, and the core is not reliably that machine's process; the
`browser.Remote()` guard it needed was the tell. All of it lives behind
`terminalBackend` in `main.go` now — see "The core never opens a terminal"
above. `internal/app` does not import `internal/terminal`, and
`TestAppDoesNotDependOnTerminal` keeps it that way.

**`omitempty` on a meaningful `false`/`0`/`""` erases it.** A client decoding
into optionals can't tell "absent" from "the answer is no". Keep it off
fields that *are* the answer.

**No new client-side sorting.** If two front ends could disagree about an
order, the order belongs in the snapshot.

## Cross-repo contract

The [Moomux app](https://github.com/afitzgerald/moomux) uses a shared Rust
client and web UI. The [Swift app](https://github.com/afitzgerald/moomux-mac)
decodes optional fields. Check both clients when changing the wire.
Each repo runs its own CI. Test with literal JSON on each side so renaming
a field in a shared struct cannot silently change what a client receives.

### Migrating the Mac client

The reshape that produced this document **breaks the existing Swift client
silently** — it decodes into optionals, so nothing throws; fields just go
nil. What changed:

| Was | Now |
|---|---|
| `snapshotWire` — `states` (keyed by worktree path), `quips` | `sessionview.Snapshot` — `sessions` (ordered) + `views` (keyed by session id) |
| `"state": 3` | `"state": "working"` |
| `TmuxAliveAll` + a client-side join for "parked" | `View.state`, already joined |
| `PRStatus` per session | `View.pr` |
| `WorktreeStatus` polled per session | `View.git_ok` / `dirty` / `unpushed` |
| `SetSessionStatusTitle` called by the client | the core keeps window titles in step |
| `StartFirstPrompt` as a separate call | folded into `CreateSession` |
| `CreateSession` with a dozen flat args | `Args.req` (`session.CreateRequest`) |
| `Projects` | read `Config.projects` / the served order |
| `prstatus.Info` as `{"State":…}` | `{"state":…}` — lowercase, like everything else |
| `OpenSession` (the core spawns a terminal for "Open in terminal") | **removed** — the app opens its own; see "The core never opens a terminal" |
| `session.Session.term_tab_id` | **removed** — never decoded on the Swift side, and nothing stores a tab handle now |
| a client had no way to know a project's fallback emoji | `Result.project_emoji` — additive, so an older client is unaffected |
| `tmux capture-pane` run by the app, per session, every 5s | `Capture` — `args.ids` in, `result.screens` keyed by **session id** out, one tmux invocation for the set |
| `tmux new-window`/`respawn-window` run by the app | `Review` — `args.id` in, a `hint` out |
| `C-b n`/`C-b p` typed into the pane on a swipe | `SelectWindow` — `args.id` and `args.delta` (±1) in, empty result out; additive |
| a phone had no way to see a session's diff | `Diff` — `args.id` in, `result.patch` / `base` / `commit` / `truncated` / `ok` out; additive |
| a phone could read a changed file only as it is now | `ReadBaseFile` — `args.id` / `path` / `commit` in, `result.ok` / `data` / `commit` out; additive |
| `tmux attach` via libghostty's `.exec` backend | `Attach` — the connection becomes the pty; there is no local process |
| the unix socket was the only listener | plus an optional tailnet listener, `tailnet_listen` in `config.toml` |
| `tailnet_listen` could only be turned on by hand, then a restart | `Pair` (unix socket only) turns it on in the running core and answers `pairing`; additive |

A version handshake would be cheap insurance against the next one; there
isn't one today.

### The global folder namespace

The folder reshape ([global-folders.md](global-folders.md)) is the second
such break, and it breaks the same way: `projects.*.folders` doesn't error,
it just decodes to nothing, so a user with folders sees none at all. There is no dual-write period — a new binary's first `Save` stops
writing the old table — so this has to land in the same release window.

| Was | Now |
|---|---|
| `config.projects.<name>.folders` — one table per project | `config.folders` — one global table keyed by name. The per-project field is `json:"-"` now and never reaches the wire again: it survives only as the source `config.Load` migrates out of `config.toml` and then nils |
| a folder had no position | `config.folders.<name>.order` — int; 0 means never positioned and sorts last, ties by name |
| — | `snapshot.folder_rows` — the folder-first layout (`kind` is `folder`/`project`/`session`), one global list alongside the project-keyed `rows` |
| `CreateFolder`/`RenameFolder`/`SetFolderCollapsed`/`DeleteFolder` took a `project` | no `project` argument. `Args.project` still exists for other methods, so an old call **succeeds** and acts on the global folder — nothing errors, so check the call sites rather than waiting for one |
| — | `ReorderFolders` with `Args.names`, the complete folder order |
| `session.folder`, scoped to the session's project | same field, same tag, no Swift edit — but the name is global now, so `auth` is one folder across every project |

So every struct here with a `json` tag is a contract: `sessionview.Snapshot`,
`View`, `Row` and `FolderRow`, `session.Session` and `CreateRequest`, `config.Config`,
`config.Project`, `config.AgentOption`, `config.Theme`, `prstatus.Info`,
`usage.Usage` and `usage.Window`, and
the `Args`/`Result` unions. Check `Sources/Moomux/Core/Models.swift` by hand
when you touch any of them.

The same goes for two things that aren't structs at all: the Mac app attaches
with `tmux -CC` and parses tmux's line protocol, so it depends on the **names**
moomux gives tmux sessions — restructuring `internal/tmux`'s naming is a
change the Swift side feels invisibly. And `watcher.State`'s serialized names
are shared with the theme table's colour keys.
