// Package ipc puts a unix socket in the middle of tui.Backend: Server
// exposes a real backend, Client re-implements the same interface over the
// wire. The TUI can't tell them apart, which is the point — a second front
// end (a native macOS app, say) speaks the same JSON and gets the whole
// orchestration core without linking any Go.
//
// Wire format is one JSON request line in, one JSON response line out, then
// the connection closes. The exceptions are "Watch", which streams
// sessionview.Snapshot lines until the client hangs up, and accepts nudge
// lines back on the same connection; "Conversation", which streams one
// Claude session's transcript as chat.Frame appends the same way; and
// "Attach", after which the connection is a pty.
package ipc

import (
	"encoding/json"
	"errors"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/transcribe"
	"github.com/erickgnclvs/moomux/internal/userscript"
)

// DefaultSocket is where `moomux serve` listens unless told otherwise.
func DefaultSocket(home string) string {
	return home + "/.local/share/moomux/moomux.sock"
}

type request struct {
	Method string `json:"method"`
	Args   Args   `json:"args,omitempty"`
}

type response = responseOf[Result]

type responseOf[T any] struct {
	Result T      `json:"result,omitempty"`
	Err    string `json:"err,omitempty"`
	// Code names a sentinel error the caller branches on, since errors.Is
	// can't survive a string round trip. Only sentinels the TUI actually
	// tests for need one — see sentinels.
	Code string `json:"code,omitempty"`
}

// sentinels maps wire codes to the sentinel errors the TUI branches on.
// tui/update.go's errors.Is(err, gitwt.ErrNotGitRepo) drives the "git init
// it / add as plain" choice; without this the remote TUI would show a dead
// error string and the user could never reach that dialog. voice_setup is
// the chat view's: Transcribe on a core missing whisper-cli, ffmpeg or the
// model shows a setup note rather than a failed clip.
var sentinels = map[string]error{
	"not_git_repo": gitwt.ErrNotGitRepo,
	"voice_setup":  transcribe.ErrNotSetUp,
}

// codeFor returns the wire code for err, or "" if it isn't a sentinel.
func codeFor(err error) string {
	for code, sentinel := range sentinels {
		if errors.Is(err, sentinel) {
			return code
		}
	}
	return ""
}

// Args is a union of every parameter any Backend method takes; each method
// fills the subset it needs.
//
// ponytail: one union beats 29 per-method arg structs at this size. Split it
// if the surface doubles or two methods ever want the same field to mean
// different things.
type Args struct {
	ID  string   `json:"id,omitempty"`
	IDs []string `json:"ids,omitempty"` // ReorderSessions
	// Names is ReorderFolders' complete folder order, the same
	// caller-supplies-the-final-list contract IDs carries for
	// ReorderSessions. Separate from IDs because the two name different
	// things (session ids vs folder names) and a request carrying the
	// wrong one must not decode as plausible.
	Names []string `json:"names,omitempty"`
	Name  string   `json:"name,omitempty"`
	// NewName is RenameFolder's target name; Name carries its oldName, same
	// as every other folder method's single Name/folder-name parameter.
	NewName string `json:"new_name,omitempty"`
	Project string `json:"project,omitempty"`
	Event   string `json:"event,omitempty"` // userscript event: worktree-create or worktree-delete
	Agent   string `json:"agent,omitempty"`
	Model   string `json:"model,omitempty"` // SetModelExcluded
	Ticket  string `json:"ticket,omitempty"`
	PR      string `json:"pr,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	// CodexMessages can offer active conversations in this worktree. Choice
	// selects one for a read, never for a send, attach or resume.
	AllowChoices bool `json:"allow_choices,omitempty"`
	CheckReply   bool `json:"check_reply,omitempty"`
	// Work adds what Codex did between messages. Opt in: it makes every
	// poll of a page larger.
	Work bool `json:"work,omitempty"`
	// Revision is the CodexPage.Revision a client with Work already holds.
	Revision     string   `json:"revision,omitempty"`
	CheckActions []string `json:"check_actions,omitempty"`
	Choice       string   `json:"choice,omitempty"`
	// Reply and turn actions name the exact thread returned by CodexMessages.
	Thread string `json:"thread,omitempty"`
	// Before is the opaque cursor from a conversation page.
	Before string `json:"before,omitempty"`
	// Draft asks Conversation for the reply as Claude writes it. Opt in: it
	// has a cost on the host, and an app that can't show it shouldn't pay.
	Draft bool `json:"draft,omitempty"`
	// PendingPrompt matches the open Conversation. Omitting Token previews
	// the input. A nonempty Token confirms setting aside exactly that input.
	Transcript string `json:"transcript,omitempty"`
	Token      string `json:"token,omitempty"`
	// Keys is SendKeys': tmux key names a Claude Code menu takes.
	Keys []string `json:"keys,omitempty"`
	// Key and Text are SendText's: the menu option that takes typed text,
	// and the answer typed there.
	Key        string `json:"key,omitempty"`
	Text       string `json:"text,omitempty"`
	Theme      string `json:"theme,omitempty"`
	Appearance string `json:"appearance,omitempty"`
	Delta      int    `json:"delta,omitempty"`
	// Cols and Rows are Attach's initial pty size, and ResizeAttach's new
	// one. Zero means "the client didn't say", which reads as 80x24 — see
	// winsize.
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
	// Attach is ResizeAttach's token, from Attach's Result.Attach.
	Attach string `json:"attach,omitempty"`
	// Commit is ReadBaseFile's base commit, from Diff's Result.Commit;
	// empty resolves the base afresh.
	Commit string `json:"commit,omitempty"`
	// Req is CreateSession's whole request. One field rather than a dozen
	// flat ones, because creating a session is a transaction the core runs
	// end to end — see session.CreateRequest.
	Req *session.CreateRequest `json:"req,omitempty"`
	// Request is Changes' tagged request. Decode it in dispatch so a bad
	// request field gets an error reply rather than a closed connection.
	Request json.RawMessage `json:"request,omitempty"`
	// Dangerous is SetSessionAgent's, always an explicit choice — the
	// tri-state "use the project's default" lives on Req.Dangerous instead.
	// Kept a pointer so a nil (which SetSessionAgent never sends) reads as
	// false rather than as something meaningful.
	Dangerous *bool          `json:"dangerous,omitempty"`
	On        bool           `json:"on,omitempty"` // archived / recentFirst / compact / autoTmux
	Proj      config.Project `json:"proj"`
	// Data is SaveFile's contents, base64 on the wire (encoding/json's
	// []byte); Name carries the file's original name. For Transcribe, the
	// recorded clip, in any format ffmpeg reads.
	Data []byte `json:"data,omitempty"`
	// Path is ReadFile's path, as tapped in a pane: absolute, ~-relative,
	// or relative to the pane's cwd or the session's worktree, possibly
	// with a ":line:col" on the end.
	Path string `json:"path,omitempty"`
}

// Result is the shared return shape for the Backend methods. Changes has
// its own results: for example, its commits field is a list, not a count.
type Result struct {
	Session  *session.Session        `json:"session,omitempty"`
	Sessions []session.Session       `json:"sessions,omitempty"`
	Cfg      *config.Config          `json:"cfg,omitempty"`
	OpenCode *config.OpenCodeOptions `json:"opencode,omitempty"`
	Models   []string                `json:"models,omitempty"`
	Agents   []config.AgentOption    `json:"agents,omitempty"`
	Themes   []config.Theme          `json:"themes,omitempty"`
	// TmuxMismatches is CheckTmux's list of user-facing setting diagnostics.
	TmuxMismatches []string `json:"tmux_mismatches,omitempty"`
	// OpenCodeCatalog is the project-free model list for visibility settings.
	OpenCodeCatalog *config.OpenCodeModelCatalog `json:"opencode_catalog,omitempty"`
	// Ghostty is GhosttyConfig's answer, always present for that method —
	// empty text and no files when there's no config.
	Ghostty *GhosttyConfig `json:"ghostty,omitempty"`
	// ProjectEmoji is every project name mapped to Cfg.ProjectEmoji(name):
	// the glyph a client should draw, including the deterministic palette
	// fallback for projects that never chose one. Serve-only — the server
	// fills it, no client sends it back. It is deliberately *not* a field
	// on config.Project: UpdateProject replaces the whole record, so a
	// front end round-tripping a project would persist a palette pick as
	// the user's own emoji (the trap config.Project.Collapsed has).
	ProjectEmoji map[string]string `json:"project_emoji,omitempty"`
	Name         string            `json:"name,omitempty"`
	Hint         string            `json:"hint,omitempty"`
	Dirty        bool              `json:"dirty,omitempty"`
	Unpushed     bool              `json:"unpushed,omitempty"`
	OK           bool              `json:"ok,omitempty"`
	// Attach is a live attach's token, for ResizeAttach. Only valid while
	// that Attach connection is open.
	Attach string `json:"attach,omitempty"`
	// Screens is Capture's answer: one session id to the visible text of
	// its active pane. An id that couldn't be captured is absent.
	Screens map[string]string `json:"screens,omitempty"`
	Files   int               `json:"files,omitempty"`
	Commits int               `json:"commits,omitempty"`
	// Path is SaveFile's answer: where the file now lives on the core's
	// machine, ready to drop into a prompt. For ReadFile, the resolved
	// absolute path that Data was read from; for ResolveFile, that path
	// alone.
	Path string `json:"path,omitempty"`
	// Data is ReadFile's and ReadBaseFile's file contents, base64 on the
	// wire like Args.Data.
	Data []byte `json:"data,omitempty"`
	// Text is Transcribe's answer: what was said, on one line, for the
	// person to edit before sending.
	// PendingPrompt returns the preview in Text and its opaque revision in Token.
	Text      string `json:"text,omitempty"`
	Token     string `json:"token,omitempty"`
	StashOnly bool   `json:"stash_only,omitempty"`
	// The host started a write but did not receive a delivery acknowledgement.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Patch, Base, Commit and Truncated are Diff's answer: raw `git diff`
	// text, headers and all; the ref it was taken against (HEAD means
	// uncommitted work only); the commit it was taken against; and whether
	// it was cut at a file boundary to stay under the cap. Uncommitted
	// names the patch's files that differ from HEAD; the rest are the
	// branch's commits. See gitwt.Patch. Commit is also the commit
	// ReadBaseFile read.
	Patch       string   `json:"patch,omitempty"`
	Base        string   `json:"base,omitempty"`
	Commit      string   `json:"commit,omitempty"`
	Truncated   bool     `json:"truncated,omitempty"`
	Uncommitted []string `json:"uncommitted,omitempty"`
	// Userscripts is ListUserscripts' answer; absent means none.
	Userscripts []userscript.Script `json:"userscripts,omitempty"`
	// Pairing is Pair's answer, always present when it succeeds.
	Pairing *Pairing `json:"pairing,omitempty"`
}

// Pairing is what a phone needs to reach this core over the tailnet: the
// link it scans, the machine it names, and the tailnet login it
// must be signed in as to be admitted.
type Pairing struct {
	Link  string `json:"link"`
	Name  string `json:"name"`
	Owner string `json:"owner"`
	// TurnedOn is whether this call saved tailnet_listen: it was off in
	// config.toml before. Only then does a front end say who can now reach
	// the core; pairing a second phone changes nothing, so it says nothing.
	TurnedOn bool `json:"turned_on,omitempty"`
}

// nudgeRequest is the only thing a client sends on a live "Watch"
// connection after the initial request: "give me a snapshot now". Snapshots
// themselves go the other way as sessionview.Snapshot, encoded as-is — the
// core has already done the deriving, so there's nothing left for a wire
// type to translate.
type nudgeRequest struct {
	Nudge bool `json:"nudge"`
}

// wireErr carries the server's error message while still unwrapping to the
// sentinel it came from, so errors.Is works on the client side.
type wireErr struct {
	msg      string
	sentinel error // nil for ordinary errors
}

func (e wireErr) Error() string { return e.msg }
func (e wireErr) Unwrap() error { return e.sentinel }
