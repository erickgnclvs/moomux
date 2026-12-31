# Messages between sessions

`moomux msg` lets the agent in one session write to the agent in another,
whichever of Claude Code, Codex, OpenCode and Antigravity each one runs. The
recipient is told by its own agent's machinery and can answer the same way, so
nobody has to carry text between windows.

```bash
moomux msg peers                           # who can be messaged
moomux msg send api "Is the schema final?" # or: moomux msg send api - < note.txt
moomux msg read                            # print unread messages, mark them read
moomux msg reply k3v9q2m7xa "Yes, see docs/schema.md."
moomux msg status                          # what became of the ones you sent
moomux msg inbox                           # what you were sent; marks nothing read
moomux msg wait -timeout 10m               # block until a message arrives
```

Agents learn this from the `message` skill, which moomux installs beside `tag`
and `spawn`. OpenCode reads the copy in `~/.agents/skills/`.

## What happens to a message

```
send ──> stored ──────> delivered ─────────────> read
         "queued"       the agent was shown      the recipient ran
                        a notice                 `moomux msg read`
```

Sending only writes a file, so it works whatever the recipient is doing. A
notice then says who wrote and how to read it. It never quotes the message. If
the message is still unread five minutes later, the agent is told once more.

`delivered` means the notice was handed over. `read` means the recipient's
session printed the message; if printing fails, it stays unread. Neither means the agent agreed or acted on it;
only a reply says that.

Sometimes an agent's server doesn't answer, and moomux can't know whether the
notice arrived. The message then stays `queued`, `status` says the notice was
not confirmed, and moomux tries again after five minutes. Codex may then be
told twice. OpenCode won't be: a repeat carries the same ID, which it ignores.

| Agent | Idle | Busy | How |
|---|---|---|---|
| Claude Code | woken within a second or two | told during the turn | a background hook (`asyncRewake`) |
| OpenCode 2 | woken at once | told before its next model call | a synthetic message through `opencode api` |
| Codex, shared server | woken at once | told during the turn | tool output on the thread, through the app server |
| Codex, embedded | told at its next prompt | told as the turn ends | `Stop` and `UserPromptSubmit` hooks |
| Antigravity | told at its next prompt | told before its next model call | `PreInvocation` and `Stop` hooks |

Codex runs embedded when it is started with command-line overrides, as moomux
does for a session with a thinking level or a fresh start.
The shared server must be Codex 0.180 or later. moomux recognizes OpenCode and
Codex by the program in the pane, so one that runs as `node` isn't reached from
outside.

An idle Antigravity can't be reached from outside. An agent there that expects
an answer should leave `moomux msg wait` running as a background command: when
it returns, Antigravity wakes.

A **parked** session keeps its messages and is told after it is reopened.
Sending never reopens it. OpenCode and Codex on the shared server need moomux
or `moomux serve` running for that, and for anything else that couldn't be
delivered at the moment it was sent; the hooks don't.

One folder can have several conversations. moomux delivers only to the one that
is open in the session's pane, and holds the message while it can't tell. It
finds that one by matching what is on screen to a thread's history (Codex, also
for a thread resumed from another folder), or
the title OpenCode gives its terminal to a conversation in that folder. So a new
OpenCode or Codex conversation is reached only after its first prompt, and two
OpenCode conversations with the same title are not reached until one is renamed.
A message is also held while Codex is waiting for you to answer a prompt.

Claude Code's hook waits in the background for up to seven days after the
session's last turn, and then stops. A message sent after that is told at the
session's next prompt, or when it is reopened. `status` shows it as queued until
then.

OpenCode 1 has no way to take a message without typing it for you. A message to
it stays queued, though the agent can still run `moomux msg read` itself.

## Who a message is from

There is no option to name the sender. It is the session the command comes from,
and each agent shows that differently:

| Command runs in | What shows whose it is | What that rests on |
|---|---|---|
| The session's tmux pane (Claude Code, Antigravity, embedded Codex, your own shell) | The command descends from the pane's process, with no shared agent server in between | The process tree |
| OpenCode 2 | OpenCode's server lists a process above the command as one that conversation is running | A process ID the server reports |
| Codex on its shared server | The command runs under that server, names a thread that is open in the session's pane right now, and carries that thread's key | moomux hands the key only to that thread |

A pane or conversation ID in the environment is only a claim, and never enough.
A shared server gives every shell the `TMUX_PANE` of whichever pane happened to
start it, and any program can set a conversation ID. The server may even run
inside that pane, so that all its commands descend from it. moomux therefore
looks for a shared server above the command first, and never uses the pane when
there is one.

**Codex's key.** Codex's shared server doesn't say which thread a process belongs
to, so moomux doesn't guess. It puts a key in each notice, and the agent passes
it back: `moomux msg -key <key> read`. A command without one is refused, and
moomux sends the key to the thread the command *named*, not to the command. So a
second thread on the same server that knows the first one's ID gets nothing,
even when both run the same command at the same moment. The key fits one session
and one thread ID, so a fork that inherits the text can't use it under its own
ID. A thread that isn't open in a session's pane, such as a subagent's, can't get
a key and can't use `moomux msg`.

A copied key is not enough either. It works only for a command that runs under
Codex's shared server, and only while its thread is the one open in that
session's pane. Once the pane shows another thread, after `/clear` for example,
or the thread is opened in another session, the old key is refused. It works
again if the thread returns to that pane.

moomux accepts a key only when it is certain that exactly one session has the
thread open. A thread can be resumed in any folder, so it checks the agent pane
of every session in its list, not only those in the thread's own folder:

- A pane rules itself out if its session is parked, it runs something other than
  Codex, its Codex doesn't have the thread loaded, or its screen matches another
  thread. An untouched local Codex welcome screen with an empty input box also
  rules out that pane. It cannot identify a sender.
- When Codex splits a thread across transcript files, moomux compares the screen
  with the segment the live writer holds. The thread ID still has to match the
  writer lock and the file's metadata.
- If two sessions show the thread, every key for it is refused.
- If any pane can't be settled, every key for that thread is refused, also when
  another pane does match. That happens if Codex asks a question or shows an
  unrecognized screen, including a partial redraw or a draft before the first
  prompt. The refusal names the sessions in the way.

So one Codex session can hold up `moomux msg` in all the others that share its
server. A Codex outside moomux, or in a pane you split off yourself, isn't seen.

What is left: the key proves possession, not which thread started the command.
It appears in the thread's transcript and in command arguments. While a thread
is open, another thread on the same server that has both its key and its ID can
write as that session. A thread gets those only if it is told them or looks them
up. To make every key invalid, delete `~/.config/moomux/messages/secret`; moomux
sends new ones.

An OpenCode conversation belongs to the session that recorded it, or else to the
only session in the folder it started in. A second conversation you open there
speaks as the same session.

If a command can't be placed, or two sessions fit, it fails and sends nothing.
Being in a session's directory is not enough. A message belongs to one session,
not its name: renaming keeps it, and a new session that reuses a deleted one's
name doesn't inherit it.

A hook counts a notice as delivered only when the process that ran it is the
agent the hook is for, in the foreground of the session's agent pane.

All of this stops mistakes and confused agents, not attacks. Any program running
as you can write to the message files or read the secret.

## What a message can't do

- **Type.** Nothing is sent to a terminal, so a prompt you are writing in the
  recipient stays as it was.
- **Speak for you.** Every agent takes the notice as something other than user
  input, the notice says so, and the text is only ever the output of a command
  the agent ran, with each line quoted.
- **Redraw the terminal.** Control characters are removed when it is sent.
- **Run on forever.** One session can have 50 unread messages waiting in
  another, and a session can have 200 waiting from everyone. After that, sending
  fails until some are read. A message file that can't be read counts toward the
  200 of every session, since it can't say whose it is.

Text from another agent is still text a model reads. An agent running with
permission prompts off can act on a bad request from a peer.

A delivered message starts a turn in an idle session, which uses quota.

## Storage

One JSON file per message, in `~/.config/moomux/messages/`, readable only by
you and not encrypted. A message holds up to 16 KiB; put more than that in a
file and send its path. Once `send` succeeds, the message has been synced to
disk.

Messages are deleted 30 days after they were sent, read or not. That happens
when any session sends one, and every hour while moomux or `moomux serve` runs.
With neither, old messages stay. A file that can't be read goes 30 days after it
was last changed.

## Turning it off

The hooks are the entries that run `moomux hook <agent> mail` in
`~/.claude/settings.json`, `~/.codex/hooks.json` and
`~/.gemini/config/hooks.json`. moomux puts back a deleted entry. To keep
Antigravity's off, set `"enabled": false` on `moomux-messages`; in Codex, leave
it untrusted in `/hooks`.
