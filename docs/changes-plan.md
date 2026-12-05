# Remote Changes: core implementation

The shared wire contract is in the coordinator's worktree:
[`remote-changes-contract.md`](../../../moomux-tauri/am-interested-desktop-app/.build/remote-changes-contract.md).
The desktop behavior reference is `src-tauri/src/desktop_changes.rs` in `moomux-tauri`.

1. Resolve the session in the IPC handler. Give Changes its own result types:
   the existing `ChangeSummary` result already uses `commits` for a count.
2. Keep the Git reads in `internal/gitwt`, using its subprocess timeout, bounded
   patch reader and scratch-index support. Keep the history head and comparison
   refs pinned independently. Read working context from a confined file handle
   and pass its bytes through Git's path-specific clean filters.
3. Check the JSON through a real socket. Exercise the Git operations in temporary
   repositories, including moving refs between pages, root and shallow commits,
   malformed inputs, file confinement, index preservation, Git configuration
   and output limits. Run the unit and tagged end-to-end suites before publishing.
