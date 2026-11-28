# Start fresh: core implementation

The Mac coordinator maintains the shared contract in its worktree at
`.build/fresh-agent-contract.md`. The durable core contract is documented in
[wire-protocol.md](wire-protocol.md).

## Implementation

- Keep orchestration in `internal/app/fresh.go`, with a per-session file lock
  shared by fresh starts and ordinary revival, including separate core processes.
- Keep agent history lookup in `internal/conversation`. Claude and OpenCode
  accept preassigned identities. Codex and Antigravity assign their own:
  record an exclusion set before launch, but never infer ownership from it.
  Unbound references refuse new history, including one candidate. Native hooks
  capture the launched ID, checked against a random per-attempt generation,
  agent, workspace and excluded IDs before atomically binding it.
  Never fall back to a directory's latest conversation.
- Store a core-owned conversation reference on the existing session. Persist
  it before launching, so an interrupted launch remains recoverable and cannot
  select an older conversation. Preserve the original prompt as metadata, but
  never send it during fresh start or revival.
- Expose the lifecycle operation through IPC and its Go client. No TUI or
  terminal-opening behavior belongs in this change.
- No model/thinking/primary-agent values are currently stored on Session;
  fresh launches use defaults rather than importing project creation settings.

## Validation

1. Regression tests for same-agent and switched-agent starts, preservation,
   live/invalid refusal, launch/store errors, and concurrent attach/start.
2. History fixtures for exact resume, old-ID exclusion, missing/ambiguous
   histories, and shell quoting.
3. IPC round trip including ordinary error envelopes.
4. Demonstrate a regression test fails with the implementation disabled.
5. Build, vet, race/shuffle unit and e2e suites. Run e2e alone using a private
   tmux socket and sandbox configuration.
6. Build `.build/fresh-agent/moomux` and send its path and verified results to
   the peer. Keep integration outputs under `.build/fresh-agent/`.

## Progress

- Instructions, IPC protocol, Swift partial decoder, and installed agent CLI
  flags inspected. Coordinator confirmed lazy identity discovery and empty
  unsaved-conversation handling.
- Implemented operation, IPC client/server, persistent identity, lifecycle
  locking, partial-launch cleanup and conversation-scoped status fallback.
- Race/shuffle unit suite, vet and staticcheck pass. The exact-resume
  regression fails with resume disabled by a Go overlay (source untouched).
- Private-socket race/shuffle e2e suite passes. Its existing private-server
  cleanup now checks and stops only the recorded pid.
- Initial isolated real-tmux IPC integration passed for all four agents, including
  same-agent replacement, exact resume after parking, concurrent fresh starts,
  metadata/file preservation, and newline-free requests. Agent CLIs were
  deterministic stubs; no model calls were made.
- Scratch binary built and sent to the coordinator. Coordinator independently
  verified the Mac dropdown/attach flow with Claude and Codex.
- Vet, staticcheck and govulncheck pass. All scratch core/tmux processes stopped.

## Review corrections

- Reproduced ownership failure: an unsaved/failed Codex or Antigravity launch
  could adopt another terminal's sole new conversation in the same folder.
  Resolve now refuses this without changing persisted identity or launching
  tmux. This supersedes the initial automatic ID-discovery behavior and its
  positive stub tests.
- Added generation-bound native hook capture for Codex and Antigravity.
  Codex's --no-daemon keeps the hook environment process-local; the user must
  trust hooks normally in /hooks. Missing/disabled/untrusted hooks fail closed.
  Empty retries rotate the generation; stale/nested/mismatched callbacks cannot
  replace the selected conversation. No wire-method changes.
- Reproduced Claude transcript lookup failure for spaces, punctuation and
  Unicode. Resume now shares the full Claude path encoding with prompt/status
  readers, including UTF-16 surrogate handling.
- Both regression tests failed before the fixes and passed afterwards.
- A Go overlay disabling the generation comparison makes the stale-callback
  regression fail. The normal implementation passes.
- Real Codex SessionStart/UserPromptSubmit hooks captured an ID in an isolated
  home using a closed localhost model endpoint (no remote model calls).
  Real-tmux four-agent stub integration exercises installed hook commands and
  exact resume, plus missing-capture refusal. Native Antigravity hook payloads
  follow its documented interface; authenticated live execution is not tested.
- Final full unit and isolated e2e race/shuffle suites, vet and staticcheck
  pass with ownership capture enabled. Scratch integration/native-probe
   processes are stopped.
- The Mac coordinator's final independent stub retest passes for native-hook
  binding and exact Codex/Antigravity resume. Its refusal regression verifies
  an error causes neither attachment nor a fallback mutation. Metadata, branch,
  dirty files and the historical prompt remain intact.
