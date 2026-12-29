package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/erickgnclvs/moomux/internal/codexhook"
	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/gitwt"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/sessionview"
	"github.com/erickgnclvs/moomux/internal/tmux"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

// TestMain shrinks StartFirstPrompt's readiness timings. The fakes answer
// instantly, and a pane stubbed with one constant capture never "changes",
// so at real timings every such test slept out paneReadyTimeout (15s, often
// twice) — most of this package's runtime.
func TestMain(m *testing.M) {
	paneStablePoll = time.Millisecond
	paneReadyTimeout = 100 * time.Millisecond
	os.Exit(m.Run())
}

// fakeGitRunner records git invocations. Keys in failOn (joined args, without
// the dir) make that call fail, so tests can simulate missing remotes,
// missing branches, or worktree failures.
type fakeGitRunner struct {
	calls  [][]string
	failOn map[string]bool
	out    map[string]string
}

func (f *fakeGitRunner) Run(dir string, args ...string) (string, error) {
	f.calls = append(f.calls, append([]string{"@" + dir}, args...))
	if f.failOn[strings.Join(args, " ")] {
		return "", errors.New("git failed: " + strings.Join(args, " "))
	}
	return f.out[strings.Join(args, " ")], nil
}

// fakeTmuxRunner records tmux invocations; failOn works like fakeGitRunner's
// but failures carry an ExitCode so HasSession treats them as "absent".
type fakeTmuxRunner struct {
	calls  [][]string
	out    map[string]string
	failOn map[string]bool
	// failWithOutput, unlike failOn, fails with a non-empty diagnostic —
	// tmux.Client.HasSession treats an exit-1 with empty/"can't find
	// session" output as "no session" (no error); this is for simulating a
	// genuine tmux error instead.
	failWithOutput map[string]string
	events         *[]string
	// seq, when set for a key, returns successive values on each call to
	// that key (staying on the last one once exhausted) instead of out's
	// fixed value — used to simulate pane content actually changing across
	// polls (e.g. idle shell prompt -> agent startup -> agent idle).
	seq    map[string][]string
	seqIdx map[string]int
	// failFirstN[key], when >0, fails that key's next N calls with a
	// transient error before it starts answering normally — for simulating
	// a command that briefly errors (e.g. right after window creation)
	// rather than one that's simply off/absent.
	failFirstN map[string]int
}

type exitErr struct{}

func (exitErr) Error() string { return "exit status 1" }
func (exitErr) ExitCode() int { return 1 }

func (f *fakeTmuxRunner) Run(args ...string) (string, error) {
	recorded := append([]string(nil), args...)
	if args[0] == "paste-buffer" && len(args) >= 3 && args[len(args)-2] == "-b" {
		recorded = append([]string(nil), args[:len(args)-2]...)
	}
	if args[0] == "load-buffer" {
		// PasteText hands load-buffer a temp file path (unpredictable across
		// runs) rather than the text itself; record what it actually staged
		// so assertions can check on content instead of a throwaway path.
		if data, err := os.ReadFile(args[len(args)-1]); err == nil {
			recorded = []string{"load-buffer", string(data)}
		}
	}
	key := strings.Join(recorded, " ")
	f.calls = append(f.calls, recorded)
	if f.events != nil {
		*f.events = append(*f.events, "tmux "+key)
	}
	if f.failOn[key] {
		return "", exitErr{}
	}
	if out, ok := f.failWithOutput[key]; ok {
		return out, exitErr{}
	}
	if f.failFirstN[key] > 0 {
		f.failFirstN[key]--
		return "", exitErr{}
	}
	if _, ok := f.out[key]; !ok {
		if _, seqOK := f.seq[key]; !seqOK && strings.HasSuffix(key, "#{bracket_paste_flag}") {
			// Default panes to "ready for a paste" so tests that aren't
			// about the readiness wait don't have to opt in to it.
			return "1", nil
		}
	}
	if vals, ok := f.seq[key]; ok && len(vals) > 0 {
		if f.seqIdx == nil {
			f.seqIdx = map[string]int{}
		}
		i := f.seqIdx[key]
		if i >= len(vals) {
			i = len(vals) - 1
		}
		f.seqIdx[key] = i + 1
		return vals[i], nil
	}
	return f.out[key], nil
}

func (f *fakeTmuxRunner) called(prefix string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(strings.Join(c, " "), prefix) {
			return true
		}
	}
	return false
}

// noBranch marks the rev-parse existence check for branch as failing, i.e.
// "branch does not exist yet" — the normal case when creating a session.
func noBranch(fr *fakeGitRunner, branch string) {
	fr.failOn["rev-parse --verify --quiet refs/heads/"+branch] = true
}

// boolPtr is CreateSession's dangerous argument: non-nil forces the value
// regardless of the project's own Dangerous setting.
func boolPtr(b bool) *bool { return &b }

func newTestApp(t *testing.T, projects map[string]config.Project) (*App, *fakeGitRunner, *fakeTmuxRunner) {
	t.Helper()
	dir := t.TempDir()
	// claudehook's hook cleanup and codexhook's installer both work on the
	// real os.UserHomeDir() by design (global config — see their doc
	// comments). Sandbox HOME so no test run touches the developer's actual
	// ~/.claude/settings.json or ~/.codex/hooks.json.
	t.Setenv("HOME", t.TempDir())
	// Sandbox against the developer's own remote-session signals (e.g. this
	// suite may itself run inside Moshi) so tests assuming a local
	// environment aren't at the mercy of ambient env vars; tests that want
	// browser.Remote() to report true set these explicitly.
	t.Setenv("SSH_TTY", "")
	t.Setenv("MOSHI_CLIENT", "")
	git := &fakeGitRunner{failOn: map[string]bool{}, out: map[string]string{}}
	tm := &fakeTmuxRunner{out: map[string]string{}, failOn: map[string]bool{}, failWithOutput: map[string]string{}, failFirstN: map[string]int{}}
	store := &session.Store{Path: filepath.Join(dir, "sessions.json")}
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	cfg := &config.Config{Projects: projects}
	// Persist the fixture's initial projects: App methods reload config
	// from CfgPath before every mutation (matching the real startup path,
	// where Cfg always originates from config.Load(CfgPath)), so an
	// in-memory-only Cfg with nothing on disk would look like every
	// project vanished the moment any mutating method ran.
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	a := &App{
		Cfg:          cfg,
		CfgPath:      cfgPath,
		Store:        store,
		Tmux:         &tmux.Client{Runner: tm},
		Git:          &gitwt.Client{Runner: git},
		WorktreeRoot: filepath.Join(dir, "worktrees"),
	}
	return a, git, tm
}

func gitProject(repo string) map[string]config.Project {
	return map[string]config.Project{
		"demo": {Kind: "git", Repo: repo, BaseBranch: "main"},
	}
}

// twoProjects is the fixture for anything about the global folder
// namespace: one folder name has to be able to reach members in more than
// one project for the behaviour to be visible at all.
func twoProjects() map[string]config.Project {
	return map[string]config.Project{
		"demo":  {Kind: "git", Repo: "/repo", BaseBranch: "main"},
		"other": {Kind: "git", Repo: "/other", BaseBranch: "main"},
	}
}

// seedFolders writes names into the global folder table and persists it,
// numbered in the order given. Through the config file, not just a.Cfg,
// since every mutator reloads from disk before it writes.
func seedFolders(t *testing.T, a *App, names ...string) {
	t.Helper()
	a.Cfg.Folders = map[string]config.FolderMeta{}
	for i, name := range names {
		a.Cfg.Folders[name] = config.FolderMeta{Order: int64(i + 1)}
	}
	if err := config.Save(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
}

// TestValidateAgentRejectsAlias pins config.AgentName as the one place that
// knows about the "agy" alias: everything below it (agentCmd, dangerousFlag,
// reasoningEffortFlag, validateAgent, prompt.ForAgent) only ever sees
// "antigravity", so none of them carries a second spelling.
func TestValidateAgentRejectsAlias(t *testing.T) {
	if err := validateAgent("agy"); err == nil {
		t.Error("validateAgent(\"agy\") = nil; the alias must be normalized before it gets here")
	}
}

func TestAgentCmd(t *testing.T) {
	for agent, want := range map[string]string{
		"codex": "codex", "opencode": "opencode", "claude": "claude", "antigravity": "agy", "": "claude", "other": "claude",
	} {
		if got := agentCmd(agent); got != want {
			t.Errorf("agentCmd(%q) = %q, want %q", agent, got, want)
		}
	}
}

// TestAgentOptionsCoversEveryLaunchableAgent guards AgentOptions against
// silently falling out of sync with what CreateSession actually accepts
// (validateAgent) and what buildAgentCmd knows how to launch — the whole
// point of a second front end reading this table instead of a copy of its
// own is that it can't drift from the core.
func TestAgentOptionsCoversEveryLaunchableAgent(t *testing.T) {
	a := &App{}
	opts := a.AgentOptions()
	if len(opts) == 0 {
		t.Fatal("AgentOptions() returned nothing")
	}
	for _, o := range opts {
		if err := validateAgent(o.Name); err != nil {
			t.Errorf("AgentOptions() includes %q, which validateAgent rejects: %v", o.Name, err)
		}
		if len(o.Thinking) == 0 || o.Thinking[0] != "default" {
			t.Errorf("%s: Thinking = %v, want it to start with \"default\"", o.Name, o.Thinking)
		}
		if len(o.Models) > 0 && o.Models[0] != "default" {
			t.Errorf("%s: Models = %v, want it to start with \"default\"", o.Name, o.Models)
		}
	}
	for _, agent := range []string{"claude", "codex", "opencode", "antigravity"} {
		found := slices.ContainsFunc(opts, func(o config.AgentOption) bool { return o.Name == agent })
		if !found {
			t.Errorf("AgentOptions() is missing agent %q, which validateAgent still accepts", agent)
		}
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"login-page":      "login-page",
		"Fix Bug #42":     "Fix-Bug--42",
		"a/b.c":           "a-b-c",
		"--trim--":        "trim",
		"///":             "session",
		"":                "session",
		"under_score_ok9": "under_score_ok9",
		"修复 bug":          "修复-bug",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeriveNameFromBranch(t *testing.T) {
	cases := map[string]string{
		"feature/login-page": "login-page",
		"main":               "main",
		"a/b/c.d":            "c-d",
	}
	for in, want := range cases {
		if got := deriveNameFromBranch(in); got != want {
			t.Errorf("deriveNameFromBranch(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeriveNameFromPrompt(t *testing.T) {
	cases := map[string]string{
		"Add dark mode to the settings page":           "add-dark-mode-settings",
		"Fix the login bug":                            "fix-login-bug",
		"please, can you fix /tmp/shot.png the header": "fix-header",
		"Don't retry on 404s\nmore detail below":       "dont-retry-404s",
		"修复登录错误":                                       "修复登录错误",
		"Réparer écran accueil":                        "réparer-écran-accueil",
		"the a to of":                                  "",
		"/Users/me/Desktop/shot.png":                   "",
		"":                                             "",
		// One token past the cap has no boundary: hard-cut.
		strings.Repeat("x", 150): strings.Repeat("x", 40),
		// Stops at the word that would cross 40 rather than splitting it.
		"refactor authentication middleware internationalization": "refactor-authentication-middleware",
		// A Linear issue link names the session after the ticket's title,
		// wherever it sits in the prompt; the number goes in the tab title.
		"https://linear.app/acme/issue/ENG-42/login-page-crashes-on-safari-after-the-last-update": "login-page-crashes-safari",
		"look at this\nhttps://linear.app/acme/issue/OPS-12/the-db-is-down please":                "db-down",
		// No title in the link: the key is all there is.
		"https://linear.app/acme/issue/OPS-12": "ops-12",
	}
	for in, want := range cases {
		got := deriveNameFromPrompt(in)
		if got != want {
			t.Errorf("deriveNameFromPrompt(%q) = %q, want %q", in, got, want)
		}
		if got != "" && sanitizeName(got) != got {
			t.Errorf("deriveNameFromPrompt(%q) = %q, which sanitizeName would change", in, got)
		}
		if n := utf8.RuneCountInString(got); n > 40 {
			t.Errorf("deriveNameFromPrompt(%q) is %d runes, over the cap", in, n)
		}
	}
}

// A blank name with no branch but a prompt is named after the prompt, and a
// prompt that reduces to a name already in use gets a distinct one instead of
// failing with "already exists".
func TestCreateSessionNamesFromPrompt(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{
		"demo": {Repo: t.TempDir(), BaseBranch: "main"},
	})
	if err := a.Store.Put(session.Session{ID: session.MakeID("demo", "fix-login-bug"), Project: "demo", Name: "fix-login-bug"}); err != nil {
		t.Fatal(err)
	}
	tmuxName := TmuxSessionName(session.MakeID("demo", "fix-login-bug-2"), "fix-login-bug-2")
	tm.out["capture-pane -p -t ="+tmuxName+":^"] = "agent-idle"

	s, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Agent: "claude", Prompt: "Fix the login bug"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "fix-login-bug-2" {
		t.Fatalf("name = %q, want fix-login-bug-2", s.Name)
	}
	// Nothing usable in the prompt, or no prompt at all, still creates
	// under a made-up name rather than failing with "name required".
	for _, prompt := range []string{"the to of", ""} {
		s, _, err = a.CreateSession(session.CreateRequest{Project: "demo", Agent: "claude", Prompt: prompt})
		if err != nil {
			t.Fatalf("prompt %q: %v", prompt, err)
		}
		if !strings.HasPrefix(s.Name, "session-") {
			t.Fatalf("prompt %q: name = %q, want session-<random>", prompt, s.Name)
		}
	}

	// A Linear link is the session's ticket, and its number heads the tab
	// title from the start rather than after the first status change.
	link := "https://linear.app/acme/issue/ENG-9025/curry-up-now-offer"
	tm.calls = nil
	s, _, err = a.CreateSession(session.CreateRequest{Project: "demo", Agent: "claude", Prompt: "fix " + link + " please"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "curry-up-now-offer" || s.Ticket != link {
		t.Fatalf("name, ticket = %q, %q; want curry-up-now-offer, %q", s.Name, s.Ticket, link)
	}
	if !slices.ContainsFunc(tm.calls, func(c []string) bool { return slices.Contains(c, "🔥 9025 curry-up-now-offer") }) {
		t.Fatalf("no tmux call named the window %q: %v", "🔥 9025 curry-up-now-offer", tm.calls)
	}
	// A ticket the user typed wins over a link in the prompt.
	s, _, err = a.CreateSession(session.CreateRequest{Project: "demo", Agent: "claude", Prompt: link, Ticket: "T-1"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Ticket != "T-1" {
		t.Fatalf("ticket = %q, want the typed T-1", s.Ticket)
	}
}

// Tabs are narrow, so a Linear ticket's number leads the title; a name that
// already carries it, or a ticket that isn't a Linear issue, is left as is.
func TestTitleNameShowsTicketNumber(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	link := "https://linear.app/acme/issue/ENG-9025/curry-up"
	cases := []struct{ name, ticket, want string }{
		{"curry-up", link, "🔥 9025 curry-up"},
		{"eng-9025-curry-up", link, "🔥 eng-9025-curry-up"},
		{"curry-up", "https://app.asana.com/0/1/2", "🔥 curry-up"},
		{"curry-up", "", "🔥 curry-up"},
	}
	for _, c := range cases {
		if got := a.titleName(session.Session{Project: "demo", Name: c.name, Ticket: c.ticket}); got != c.want {
			t.Errorf("titleName(%q, %q) = %q, want %q", c.name, c.ticket, got, c.want)
		}
	}
}

func TestNameWithoutTicket(t *testing.T) {
	link := "https://linear.app/acme/issue/ENG-9025"
	cases := []struct{ name, ticket, prompt, want string }{
		{"eng-9025-curry-up", link, "", "curry-up"},
		{"ENG-9025 curry up", link + "/curry-up", "", "curry-up"},
		{"9025-curry-up", link, "", "curry-up"},
		{"eng-9025-curry-up", "", "Pick up " + link + " please", "curry-up"},
		// Another ticket, a longer number, no Linear link, or nothing left.
		{"eng-9026-curry-up", link, "", "eng-9026-curry-up"},
		{"eng-90251-curry-up", link, "", "eng-90251-curry-up"},
		{"fix-9025-curry-up", link, "", "fix-9025-curry-up"},
		{"eng-9025-curry-up", "", "", "eng-9025-curry-up"},
		{"eng-9025-curry-up", "T-1", link, "eng-9025-curry-up"},
		{"eng-9025", link, "", "eng-9025"},
		{"", link, "", ""},
	}
	for _, c := range cases {
		if got := NameWithoutTicket(c.name, c.ticket, c.prompt); got != c.want {
			t.Errorf("NameWithoutTicket(%q, %q, %q) = %q, want %q", c.name, c.ticket, c.prompt, got, c.want)
		}
	}
}

func TestUniqueNameFromBranch(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	if got := a.uniqueNameFromBranch("demo", "feature/login"); got != "login" {
		t.Fatalf("got %q, want login", got)
	}
	for _, name := range []string{"login", "login-2"} {
		if err := a.Store.Put(session.Session{ID: session.MakeID("demo", name), Project: "demo", Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.uniqueNameFromBranch("demo", "feature/login"); got != "login-3" {
		t.Fatalf("got %q, want login-3", got)
	}
}

func TestTmuxSessionNameUniqueAcrossProjects(t *testing.T) {
	a := TmuxSessionName("proja:feat", "feat")
	b := TmuxSessionName("projb:feat", "feat")
	if a == b {
		t.Fatalf("same tmux name %q for two projects", a)
	}
	if !strings.HasPrefix(a, "moomux-feat-") {
		t.Fatalf("name = %q", a)
	}
}

func TestWorktreeRootDefault(t *testing.T) {
	got := WorktreeRootDefault()
	if !strings.HasSuffix(got, filepath.Join(".local", "share", "moomux", "worktrees")) {
		t.Fatalf("got %q", got)
	}
}

func TestCreateSessionWorktree(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	s, hint, err := a.createSession("demo", "feat", "", "", "https://ticket/1", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if hint != "" {
		t.Fatalf("hint = %q", hint)
	}
	wantWt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	if s.WorktreePath != wantWt || s.Branch != "feat" || !s.NewBranch || s.TmuxSession != tn || s.Ticket != "https://ticket/1" {
		t.Fatalf("session = %+v", s)
	}
	if s.BaseBranch != "main" {
		t.Fatalf("session.BaseBranch = %q, want the project's configured %q", s.BaseBranch, "main")
	}
	if s.AgentName() != "claude" {
		t.Fatalf("agent = %q", s.AgentName())
	}
	// worktree add -b for a fresh branch, based on origin/main (remote present).
	found := false
	for _, c := range git.calls {
		if strings.Join(c, " ") == "@/repo worktree add "+wantWt+" -b feat origin/main" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no worktree add call; calls = %v", git.calls)
	}
	if !tm.called("new-session -d -s " + tn + " -c " + wantWt) {
		t.Fatalf("no tmux new-session; calls = %v", tm.calls)
	}
	if _, ok := a.Store.Get("demo:feat"); !ok {
		t.Fatal("session not persisted")
	}
}

// TestCreateSessionRetriesLaunchCommandIfShellSwallowsEnter reproduces a real
// incident: NewSession's send-keys types the agent launch command and Enter
// into a shell pane that has *just* forked — if the shell hasn't finished its
// own startup (rc files, prompt theme) yet, that Enter can be swallowed by
// its still-initializing line editor, leaving the command sitting typed but
// never run. waitForPaneReady then sees the shell's own late prompt render as
// "the pane changed and stabilized" and StartFirstPrompt goes on to paste the
// user's task into a bare shell prompt instead of the agent — with the CLI
// still reporting success and no error anywhere. CreateSession must notice
// the launch command never left the input line and retry Enter itself.
// Nobody opening a terminal means the session is only reachable by hand,
// so the core says so.
func TestCreateSessionHintsHowToAttachWhenNothingOpensATerminal(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	_, report, err := a.CreateSessionReport(session.CreateRequest{
		Project: "demo", Name: "feat", Dangerous: boolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.Hint, "tmux attach -t "+tn) {
		t.Fatalf("want a manual-attach hint, got %q", report.Hint)
	}
}

func TestCreateSessionRetriesLaunchCommandIfShellSwallowsEnter(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")
	// enterConfirmPolls (5) identical "still pending" captures exhaust the
	// first wait entirely — only a real retry Enter, not just a slower poll
	// catching up, can move it past this.
	tm.seq = map[string][]string{
		"capture-pane -p -t =" + tn + ":^": {
			"$ claude", "$ claude", "$ claude", "$ claude", "$ claude",
			"Claude Code\n\nagent idle", // only after the retried Enter
		},
	}

	if _, _, err := a.createSession("demo", "feat", "", "", "", false, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}

	if !tm.called("send-keys -t =" + tn + ":^ Enter") {
		t.Fatalf("launch command never actually ran but no retry Enter was sent; calls = %v", tm.calls)
	}
}

// A launch command that ran and left its echo on screen (here a missing
// binary; an agent that doesn't clear the screen looks the same) is
// submitted: retrying Enter types into the shell, and waiting out the retries
// cost every e2e session in CI five seconds.
func TestCreateSessionDoesNotRetryAnEchoedLaunchCommand(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")
	tm.seq = map[string][]string{
		"capture-pane -p -t =" + tn + ":^": {"$ claude\nsh: claude: command not found\n$ \n\n"},
	}

	if _, _, err := a.createSession("demo", "feat", "", "", "", false, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}

	if tm.called("send-keys -t =" + tn + ":^ Enter") {
		t.Fatalf("launch command already ran but Enter was retried; calls = %v", tm.calls)
	}
}

// TestCreateSessionStampsLastOpened guards against a session created with
// openTerminal=true — which drops the user straight into it, same as
// OpenSession's attach — being treated as "never opened" by the
// most-recently-opened sort (see OpenSession's own LastOpened stamp and
// session.SortByRecent) just because it was never *re*-opened afterward.
func TestCreateSessionStampsLastOpened(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	before := time.Now()
	s, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.LastOpened.Before(before) {
		t.Fatalf("LastOpened = %v, want at/after %v", s.LastOpened, before)
	}
}

// TestCreateSessionBackgroundLeavesLastOpenedZero covers the openTerminal=false
// path (e.g. `moomux spawn`): nothing actually attached the user to the
// session, so it should sort as never-opened, not as just-opened.
func TestCreateSessionBackgroundLeavesLastOpenedZero(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	s, _, err := a.createSession("demo", "feat", "", "", "", false, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !s.LastOpened.IsZero() {
		t.Fatalf("LastOpened = %v, want zero", s.LastOpened)
	}
}

// oldClaudeHooks is a ~/.claude/settings.json as an older moomux left it:
// its needs-input hooks next to one of the user's own.
const oldClaudeHooks = `{"hooks": {
	"Notification": [{"matcher": "permission_prompt|idle_prompt|agent_needs_input", "hooks": [{"type": "command", "command": "moomux hook claude set"}]}],
	"PreToolUse": [{"matcher": "*", "hooks": [{"type": "command", "command": "moomux hook claude clear"}]}],
	"Stop": [{"hooks": [{"type": "command", "command": "echo done"}]}]
}}`

func writeOldClaudeHooks(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(oldClaudeHooks), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCreateSessionRemovesOldClaudeHooks(t *testing.T) {
	// Claude's settings are global (see claudehook.RemoveHooks), not
	// per-worktree — newTestApp already sandboxes HOME so this doesn't touch
	// the real developer's ~/.claude/settings.json.
	a, git, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	path := writeOldClaudeHooks(t, home)
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	if _, _, err := a.createSession("demo", "feat", "claude", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The message hook, which is current, may be there.
	if strings.Contains(string(data), "moomux hook claude set") || strings.Contains(string(data), "moomux hook claude clear") {
		t.Errorf("settings.json still has the old moomux hooks: %s", data)
	}
	if !strings.Contains(string(data), "echo done") {
		t.Errorf("settings.json lost the user's own hook: %s", data)
	}
}

func TestCreateSessionInstallsTagCommand(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	if _, _, err := a.createSession("demo", "feat", "claude", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "commands", "tag.md")); err != nil {
		t.Fatalf("expected ~/.claude/commands/tag.md to be written: %v", err)
	}
}

func TestCreateSessionSkipsClaudeHooksForOtherAgents(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	// opencode has no needs-input installer at all, unlike claude/codex —
	// picking it here keeps this test's assertion (no settings.json)
	// meaningful without also asserting anything about claude's or codex's
	// own hooks file.
	if _, _, err := a.createSession("demo", "feat", "opencode", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no ~/.claude/settings.json for a non-claude agent, stat err = %v", err)
	}
}

func TestCreateSessionInstallsCodexHooks(t *testing.T) {
	// Codex hooks install globally (see codexhook.EnsureHooks's doc comment),
	// not per-worktree — newTestApp already sandboxes HOME so this doesn't
	// touch the real developer's ~/.codex/hooks.json.
	a, git, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	if _, _, err := a.createSession("demo", "feat", "codex", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("expected ~/.codex/hooks.json to be written: %v", err)
	}
	if !strings.Contains(string(data), "moomux hook codex set") || !strings.Contains(string(data), "moomux hook codex clear") {
		t.Fatalf("hooks.json missing moomux hooks: %s", data)
	}
}

func TestCreateSessionInstallsKillCommand(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	if _, _, err := a.createSession("demo", "feat", "claude", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "commands", "kill.md")); err != nil {
		t.Fatalf("expected ~/.claude/commands/kill.md to be written: %v", err)
	}
}

func TestCreateSessionInstallsCodexKillCommand(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	if _, _, err := a.createSession("demo", "feat", "codex", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "prompts", "kill.md")); err != nil {
		t.Fatalf("expected legacy ~/.codex/prompts/kill.md to be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "kill", "SKILL.md")); err != nil {
		t.Fatalf("expected current ~/.agents/skills/kill/SKILL.md to be written: %v", err)
	}
}

func TestInstallKnownCommandsBackfillsExistingCodexSessions(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	if err := a.Store.Put(session.Session{
		ID: "demo:codex", Project: "demo", Name: "codex", Agent: "codex",
	}); err != nil {
		t.Fatal(err)
	}

	a.InstallKnownCommands()

	for _, name := range []string{"kill", "tag", "spawn", "reseed"} {
		path := filepath.Join(home, ".agents", "skills", name, "SKILL.md")
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected existing Codex session to backfill %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("startup command backfill must not install untrusted hooks: %v", err)
	}
}

func TestCreateSessionDangerousAppendsAgentFlag(t *testing.T) {
	cases := []struct {
		agent   string
		wantCmd string
	}{
		{"claude", "claude --dangerously-skip-permissions"},
		{"codex", "codex --yolo"},
		{"opencode", "opencode"},
		{"antigravity", "env AGY_CLI_OSC7501=on agy --dangerously-skip-permissions"},
	}
	for _, tc := range cases {
		t.Run(tc.agent, func(t *testing.T) {
			a, git, tm := newTestApp(t, gitProject("/repo"))
			tn := TmuxSessionName("demo:feat", "feat")
			tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
			noBranch(git, "feat")

			s, _, err := a.createSession("demo", "feat", tc.agent, "", "", true, boolPtr(true), "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if !s.Dangerous {
				t.Fatalf("session.Dangerous = false, want true")
			}
			found := false
			for _, c := range tm.calls {
				if slices.Contains(c, tc.wantCmd) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no send-keys with %q; calls = %v", tc.wantCmd, tm.calls)
			}
		})
	}
}

// TestCreateSessionDangerousDefaultsFromProject guards the fix for a real
// cross-front-end bug: a caller that leaves dangerous unset (nil) — which is
// what a client with no way to know the project's own setting does, e.g. the
// macOS app — must get the project's Dangerous value, not a hardcoded false.
// An explicit true or false must still override the project regardless.
func TestCreateSessionDangerousDefaultsFromProject(t *testing.T) {
	cases := []struct {
		name          string
		projDangerous bool
		override      *bool
		want          bool
	}{
		{"unset inherits a dangerous project", true, nil, true},
		{"unset inherits a non-dangerous project", false, nil, false},
		{"explicit true overrides a non-dangerous project", false, boolPtr(true), true},
		{"explicit false overrides a dangerous project", true, boolPtr(false), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projects := gitProject("/repo")
			p := projects["demo"]
			p.Dangerous = tc.projDangerous
			projects["demo"] = p
			a, git, tm := newTestApp(t, projects)
			tm.out["list-panes -t ="+TmuxSessionName("demo:feat", "feat")+":^ -F #{pane_id}"] = "%0\n"
			noBranch(git, "feat")

			s, _, err := a.createSession("demo", "feat", "claude", "", "", true, tc.override, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if s.Dangerous != tc.want {
				t.Fatalf("session.Dangerous = %v, want %v", s.Dangerous, tc.want)
			}
			gotFlag := slices.ContainsFunc(tm.calls, func(c []string) bool {
				return slices.Contains(c, "claude --dangerously-skip-permissions")
			})
			if gotFlag != tc.want {
				t.Fatalf("--dangerously-skip-permissions present = %v, want %v; calls = %v", gotFlag, tc.want, tm.calls)
			}
		})
	}
}

// TestCreateSessionRemembersLastAgent: a create with no agent uses whichever
// agent the previous create launched, and passes no model or thinking flag —
// those are chosen per session and never remembered.
func TestCreateSessionRemembersLastAgent(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	for _, name := range []string{"one", "two"} {
		tm.out["list-panes -t ="+TmuxSessionName("demo:"+name, name)+":^ -F #{pane_id}"] = "%0\n"
		noBranch(git, name)
	}

	if _, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Name: "one", Agent: "codex", Model: "o3", OpenTerminal: true, Dangerous: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LastAgent != "codex" {
		t.Fatalf("persisted LastAgent = %q, want codex", loaded.LastAgent)
	}

	tm.calls = nil
	s, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Name: "two", OpenTerminal: true, Dangerous: boolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	if s.AgentName() != "codex" {
		t.Fatalf("agent = %q, want the last-used codex", s.AgentName())
	}
	for _, c := range tm.calls {
		if slices.ContainsFunc(c, func(arg string) bool { return strings.Contains(arg, "--model") }) {
			t.Fatalf("model was remembered: %v", c)
		}
	}
}

// TestCreateSessionSpawnedKeepsLastAgent: `moomux spawn` is an agent
// delegating, not the user choosing, so its agent must not become the
// user's next default. Another process's remembered agent is picked up too,
// without this core reloading first.
func TestCreateSessionSpawnedKeepsLastAgent(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	for _, name := range []string{"one", "two"} {
		tm.out["list-panes -t ="+TmuxSessionName("demo:"+name, name)+":^ -F #{pane_id}"] = "%0\n"
		noBranch(git, name)
	}
	// A second process remembers opencode; a.Cfg never sees it.
	other := a.Cfg.Clone()
	other.LastAgent = "opencode"
	if err := config.Save(a.CfgPath, &other); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Name: "one", Agent: "codex", Spawned: true, OpenTerminal: true, Dangerous: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	s, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Name: "two", OpenTerminal: true, Dangerous: boolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	if s.AgentName() != "opencode" {
		t.Fatalf("agent = %q, want opencode: the spawn must not have replaced it", s.AgentName())
	}
}

func TestCreateSessionFilesIntoFolder(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t ="+TmuxSessionName("demo:one", "one")+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "one")

	s, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Name: "one", Folder: " auth ", OpenTerminal: true, Dangerous: boolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	if stored, _ := a.Store.Get(s.ID); stored.Folder != "auth" {
		t.Fatalf("stored folder = %q, want auth", stored.Folder)
	}
	if _, ok := a.Cfg.Folders["auth"]; !ok {
		t.Fatalf("folder auth not created: %v", a.Cfg.Folders)
	}

	if _, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Name: "two", Folder: "  ", OpenTerminal: true}); err == nil {
		t.Fatal("blank folder accepted, want an error before anything is created")
	}
	if _, ok := a.Store.Get("demo:two"); ok {
		t.Fatal("session created despite an invalid folder")
	}
}

// TestCreateSessionModelAppendsFlag guards buildAgentCmd/modelFlag: a chosen
// model must be appended as --model, and "default" (or empty) must omit the
// flag entirely rather than passing it through literally.
func TestCreateSessionModelAppendsFlag(t *testing.T) {
	cases := []struct {
		agent   string
		model   string
		wantCmd string
	}{
		{"claude", "sonnet", "claude --model sonnet"},
		{"codex", "opus", "codex --model opus"},
		{"antigravity", "Gemini 3.8 Flash (High)", `env AGY_CLI_OSC7501=on agy --model 'Gemini 3.8 Flash (High)'`},
		{"claude", "default", "claude"},
		{"claude", "", "claude"},
	}
	for _, tc := range cases {
		t.Run(tc.agent+"/"+tc.model, func(t *testing.T) {
			a, git, tm := newTestApp(t, gitProject("/repo"))
			tn := TmuxSessionName("demo:feat", "feat")
			tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
			noBranch(git, "feat")

			if _, _, err := a.createSession("demo", "feat", tc.agent, "", "", true, boolPtr(false), "", tc.model, ""); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, c := range tm.calls {
				if slices.Contains(c, tc.wantCmd) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no send-keys with %q; calls = %v", tc.wantCmd, tm.calls)
			}
		})
	}
}

// TestCreateSessionThinkingAppendsCodexFlag guards reasoningEffortFlag: a
// chosen thinking level is a real -c model_reasoning_effort flag for codex,
// --effort for claude and antigravity, "default"/empty omits it, and opencode
// never gets a flag at all (it has no such launch-time flag — FirstPrompt
// prefixes the prompt instead).
func TestCreateSessionThinkingAppendsCodexFlag(t *testing.T) {
	cases := []struct {
		agent    string
		thinking string
		wantCmd  string
	}{
		{"codex", "high", `codex -c 'model_reasoning_effort="high"'`},
		{"codex", "default", "codex"},
		{"codex", "", "codex"},
		{"antigravity", "high", "env AGY_CLI_OSC7501=on agy --effort high"},
		{"antigravity", "xhigh", "env AGY_CLI_OSC7501=on agy --effort xhigh"},
		{"antigravity", "max", "env AGY_CLI_OSC7501=on agy --effort max"},
		{"antigravity", "default", "env AGY_CLI_OSC7501=on agy"},
		{"antigravity", "", "env AGY_CLI_OSC7501=on agy"},
		{"claude", "max", "claude --effort max"},
		{"claude", "default", "claude"},
		{"opencode", "high", "opencode"},
	}
	for _, tc := range cases {
		t.Run(tc.agent+"/"+tc.thinking, func(t *testing.T) {
			a, git, tm := newTestApp(t, gitProject("/repo"))
			tn := TmuxSessionName("demo:feat", "feat")
			tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
			noBranch(git, "feat")

			if _, _, err := a.createSession("demo", "feat", tc.agent, "", "", true, boolPtr(false), "", "", tc.thinking); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, c := range tm.calls {
				if slices.Contains(c, tc.wantCmd) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no send-keys with %q; calls = %v", tc.wantCmd, tm.calls)
			}
		})
	}
}

func TestCreateSessionBranchPrefix(t *testing.T) {
	projects := map[string]config.Project{
		"demo": {Kind: "git", Repo: "/repo", BaseBranch: "main", BranchPrefix: "user"},
	}
	a, git, tm := newTestApp(t, projects)
	tm.out["list-panes -t ="+TmuxSessionName("demo:feat", "feat")+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "user/feat")

	s, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Branch != "user/feat" {
		t.Fatalf("branch = %q", s.Branch)
	}
}

func TestCreateSessionBranchPrefixTrailingSlash(t *testing.T) {
	projects := map[string]config.Project{
		"demo": {Kind: "git", Repo: "/repo", BaseBranch: "main", BranchPrefix: "user/"},
	}
	a, git, tm := newTestApp(t, projects)
	tm.out["list-panes -t ="+TmuxSessionName("demo:feat", "feat")+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "user/feat")

	s, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Branch != "user/feat" {
		t.Fatalf("branch = %q", s.Branch)
	}
}

// TestCreateSessionBaseBranchOverride guards the new-session "base branch"
// field: when set, a fresh branch must be cut from it instead of the
// project's configured BaseBranch.
func TestCreateSessionBaseBranchOverride(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t ="+TmuxSessionName("demo:feat", "feat")+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	s, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "develop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Branch != "feat" {
		t.Fatalf("branch = %q", s.Branch)
	}
	if s.BaseBranch != "develop" {
		t.Fatalf("session.BaseBranch = %q, want %q (the review feature needs this to diff against the right ref)", s.BaseBranch, "develop")
	}
	wantWt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	found := false
	for _, c := range git.calls {
		if strings.Join(c, " ") == "@/repo worktree add "+wantWt+" -b feat origin/develop" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no worktree add cut from the overridden base branch; calls = %v", git.calls)
	}
}

// A missing base branch is fixed wherever the name came from: the form's
// base-branch field when the user typed one there, the project's settings
// otherwise. Sending a form user to the settings had them fix the wrong thing.
func TestCreateSessionMissingBaseBranchNamesTheField(t *testing.T) {
	for _, tc := range []struct{ base, ref, want string }{
		{"", "main", "project's settings"},
		{"develpo", "develpo", "fix the base branch field"},
	} {
		a, git, _ := newTestApp(t, gitProject("/repo"))
		noBranch(git, "feat")
		git.failOn["rev-parse --verify --quiet origin/"+tc.ref+"^{commit}"] = true
		_, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), tc.base, "", "")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("base %q: err = %v, want it to mention %q", tc.base, err, tc.want)
		}
	}
}

func TestCreateSessionExistingBranch(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t ="+TmuxSessionName("demo:login-page", "login-page")+":^ -F #{pane_id}"] = "%0\n"

	s, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "login-page" || s.Branch != "feature/login-page" || s.NewBranch {
		t.Fatalf("session = %+v", s)
	}
	if s.BaseBranch != "" {
		t.Fatalf("session.BaseBranch = %q, want empty — a resumed branch has no base to diff against", s.BaseBranch)
	}
	wantWt := filepath.Join(a.WorktreeRoot, "demo", "login-page")
	found := false
	for _, c := range git.calls {
		if strings.Join(c, " ") == "@/repo worktree add "+wantWt+" feature/login-page" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no worktree add (existing) call; calls = %v", git.calls)
	}
}

// A branch name typed into the branch field that doesn't resolve anywhere
// (no local branch, no origin/<branch>) is a typo: fail with a message the
// user can act on, and create nothing, so the form can stay open for a fix.
func TestCreateSessionUnknownBranchFailsWithoutCreating(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t ="+TmuxSessionName("demo:merchant-physical", "merchant-physical")+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "merchant-physical")
	git.failOn["rev-parse --verify --quiet refs/remotes/origin/merchant-physical"] = true

	_, _, err := a.createSession("demo", "", "", "merchant-physical", "", true, boolPtr(false), "", "", "")
	if err == nil {
		t.Fatal("want an error for a branch that doesn't exist")
	}
	if !strings.Contains(err.Error(), "no branch \"merchant-physical\"") {
		t.Fatalf("err = %v", err)
	}
	for _, c := range git.calls {
		if slices.Contains(c, "add") && slices.Contains(c, "worktree") {
			t.Fatalf("worktree was created anyway: %v", git.calls)
		}
	}
	if len(a.Store.All()) != 0 {
		t.Fatalf("session stored despite failure: %v", a.Store.All())
	}
}

// A worktree folder no session record knows about — left by a crashed
// create, say — makes git refuse the add. A name the core picks steps around
// it; a name the user typed fails before anything is created, saying which
// field to change, rather than with git's bare "already exists".
func TestCreateSessionLeftoverWorktreeFolder(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	if err := os.MkdirAll(filepath.Join(a.WorktreeRoot, "demo", "fix-login-bug"), 0o755); err != nil {
		t.Fatal(err)
	}
	tn := TmuxSessionName("demo:fix-login-bug-2", "fix-login-bug-2")
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
	tm.out["capture-pane -p -t ="+tn+":^"] = "agent-idle"
	noBranch(git, "fix-login-bug-2")

	s, _, err := a.CreateSession(session.CreateRequest{Project: "demo", Agent: "claude", Prompt: "Fix the login bug"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "fix-login-bug-2" {
		t.Fatalf("name = %q, want fix-login-bug-2", s.Name)
	}

	git.calls = nil
	_, _, err = a.CreateSession(session.CreateRequest{Project: "demo", Name: "fix-login-bug"})
	if err == nil || !strings.Contains(err.Error(), "pick another session name") {
		t.Fatalf("err = %v", err)
	}
	for _, c := range git.calls {
		if slices.Contains(c, "worktree") && slices.Contains(c, "add") {
			t.Fatalf("worktree add attempted anyway: %v", git.calls)
		}
	}
}

// A create that fails at tmux, after the worktree exists, removes the
// worktree and the branch it made, so retrying with the same name and
// prompt works instead of failing on the attempt's own leftovers.
func TestCreateSessionTmuxFailureRollsBackWorktree(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	noBranch(git, "feat")
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	tn := TmuxSessionName("demo:feat", "feat")
	tm.failWithOutput["new-session -d -s "+tn+" -c "+wt+" -n "+a.Cfg.ProjectEmoji("demo")+" feat"] = "server exited unexpectedly"

	if _, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("want the tmux failure")
	}
	var removed, deleted bool
	for _, c := range git.calls {
		joined := strings.Join(c, " ")
		removed = removed || strings.HasPrefix(joined, "@/repo worktree remove "+wt)
		deleted = deleted || joined == "@/repo branch -D feat"
	}
	if !removed || !deleted {
		t.Fatalf("removed=%v deleted=%v; calls = %v", removed, deleted, git.calls)
	}
}

func TestCreateSessionExistingBranchRemovesStaleCleanWorktree(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t ="+TmuxSessionName("demo:login-page", "login-page")+":^ -F #{pane_id}"] = "%0\n"
	staleWT := filepath.Join(a.WorktreeRoot, "demo", "old-login-page")
	git.out["worktree list --porcelain"] = "worktree " + staleWT + "\nbranch refs/heads/feature/login-page\n"

	s, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Branch != "feature/login-page" {
		t.Fatalf("session = %+v", s)
	}
	wantRemove := "@/repo worktree remove " + staleWT + " --force --force"
	found := false
	for _, c := range git.calls {
		if strings.Join(c, " ") == wantRemove {
			found = true
		}
	}
	if !found {
		t.Fatalf("no stale worktree removal; calls = %v", git.calls)
	}
}

func TestCreateSessionExistingBranchLiveStaleWorktreeBlocks(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	staleWT := filepath.Join(a.WorktreeRoot, "demo", "old-login-page")
	git.out["worktree list --porcelain"] = "worktree " + staleWT + "\nbranch refs/heads/feature/login-page\n"

	staleTmux := TmuxSessionName("demo:old-login-page", "old-login-page")
	if err := a.Store.Put(session.Session{
		ID:           "demo:old-login-page",
		Project:      "demo",
		Name:         "old-login-page",
		Branch:       "feature/login-page",
		WorktreePath: staleWT,
		TmuxSession:  staleTmux,
	}); err != nil {
		t.Fatal(err)
	}
	// has-session succeeds by default (no failOn entry), simulating a still-live pane.

	_, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", "")
	if err == nil {
		t.Fatal("expected error for stale worktree still in use by a live tmux session")
	}
	for _, c := range git.calls {
		if strings.HasPrefix(strings.Join(c, " "), "@/repo worktree remove") {
			t.Fatalf("should not remove worktree in use by a live tmux session; calls = %v", git.calls)
		}
	}
	if !tm.called("has-session -t =" + staleTmux) {
		t.Fatalf("expected HasSession check for stale tmux session; calls = %v", tm.calls)
	}
}

func TestCreateSessionExistingBranchDirtyStaleWorktreeBlocks(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	staleWT := filepath.Join(a.WorktreeRoot, "demo", "old-login-page")
	git.out["worktree list --porcelain"] = "worktree " + staleWT + "\nbranch refs/heads/feature/login-page\n"
	git.out["status --porcelain"] = " M dirty/file.go\n"

	_, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", "")
	if err == nil {
		t.Fatal("expected error for dirty stale worktree")
	}
	for _, c := range git.calls {
		if strings.HasPrefix(strings.Join(c, " "), "@/repo worktree remove") {
			t.Fatalf("should not remove dirty worktree; calls = %v", git.calls)
		}
	}
}

func TestCreateSessionOpenCodeModel(t *testing.T) {
	const model = "provider/model's name#high"
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t ="+TmuxSessionName("demo:oc", "oc")+":^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "oc")
	s, _, err := a.createSession("demo", "oc", "opencode", "", "", true, boolPtr(false), "", model, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.AgentPort != 0 {
		t.Errorf("allocated obsolete port %d", s.AgentPort)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !tm.called("send-keys -t %0 " + shellQuote(exe) + ` hook opencode launch-model 'provider/model'\''s name#high' Enter`) {
		t.Fatalf("missing quoted model launch: %v", tm.calls)
	}
}

func TestCreateSessionPlainProject(t *testing.T) {
	projects := map[string]config.Project{
		"notes": {Kind: "plain", Repo: "/notes"},
	}
	a, git, tm := newTestApp(t, projects)
	tm.out["list-panes -t ="+TmuxSessionName("notes:todo", "todo")+":^ -F #{pane_id}"] = "%0\n"

	s, _, err := a.createSession("notes", "todo", "", "", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.WorktreePath != "/notes" || s.Branch != "" || s.NewBranch || s.BaseBranch != "" {
		t.Fatalf("session = %+v", s)
	}
	if len(git.calls) != 0 {
		t.Fatalf("plain project must not touch git; calls = %v", git.calls)
	}
}

func TestCreateSessionRejectsBogusAgent(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	if _, _, err := a.createSession("demo", "feat", "clude", "", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("bogus agent must be rejected, not silently coerced to claude")
	}
}

func TestCreateSessionRejectsBogusLastAgent(t *testing.T) {
	// A hand-edited config.toml with a typo'd last_agent must fail session
	// creation instead of silently launching claude while storing the bogus
	// name (agentCmd's switch defaults unrecognized values to "claude").
	a, _, _ := newTestApp(t, gitProject("/repo"))
	if err := a.rememberAgent("clude"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("bogus last agent must be rejected")
	}
}

func TestCreateSessionErrors(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))

	if _, _, err := a.createSession("nope", "x", "", "", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("unknown project must fail")
	}
	if _, _, err := a.createSession("demo", "", "", "", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("empty name+branch must fail")
	}

	// git worktree add fails
	noBranch(git, "bad")
	git.failOn["worktree add "+filepath.Join(a.WorktreeRoot, "demo", "bad")+" -b bad origin/main"] = true
	if _, _, err := a.createSession("demo", "bad", "", "", "", true, boolPtr(false), "", "", ""); err == nil || !strings.Contains(err.Error(), "git worktree add") {
		t.Fatalf("err = %v", err)
	}

	// tmux new-session fails
	noBranch(git, "tmuxfail")
	tm.failOn["new-session -d -s "+TmuxSessionName("demo:tmuxfail", "tmuxfail")+" -c "+filepath.Join(a.WorktreeRoot, "demo", "tmuxfail")+" -n 🔥 tmuxfail"] = true
	if _, _, err := a.createSession("demo", "tmuxfail", "", "", "", true, boolPtr(false), "", "", ""); err == nil || !strings.Contains(err.Error(), "tmux new-session") {
		t.Fatalf("err = %v", err)
	}

	// store.Put fails: nothing could ever clean up the running tmux session,
	// worktree and new branch (no record), so all three are rolled back.
	noBranch(git, "storefail")
	storefailTn := TmuxSessionName("demo:storefail", "storefail")
	tm.out["list-panes -t ="+storefailTn+":^ -F #{pane_id}"] = "%0\n"
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	a.Store.Path = filepath.Join(blocker, "sessions.json")
	_, _, err := a.createSession("demo", "storefail", "", "", "", false, boolPtr(false), "", "", "")
	if err == nil || !strings.Contains(err.Error(), "store:") {
		t.Fatalf("err = %v", err)
	}
	if !tm.called("kill-session -t =" + storefailTn) {
		t.Fatalf("tmux session not rolled back; calls = %v", tm.calls)
	}
	sfWT := filepath.Join(a.WorktreeRoot, "demo", "storefail")
	var rmWT, rmBranch bool
	for _, c := range git.calls {
		j := strings.Join(c, " ")
		rmWT = rmWT || strings.HasPrefix(j, "@/repo worktree remove "+sfWT)
		rmBranch = rmBranch || j == "@/repo branch -D storefail"
	}
	if !rmWT || !rmBranch {
		t.Fatalf("worktree/branch not rolled back (wt=%v branch=%v); calls = %v", rmWT, rmBranch, git.calls)
	}
}

// A half-made checkout (git killed at the timeout) must not wedge the retry
// on "a folder already exists".
func TestCreateSessionRollsBackHalfMadeCheckout(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	noBranch(git, "half")
	wt := filepath.Join(a.WorktreeRoot, "demo", "half")
	git.failOn["worktree add "+wt+" -b half origin/main"] = true
	a.Git = &gitwt.Client{Runner: gitSpy{git, func(args []string) {
		if len(args) > 1 && args[0] == "worktree" && args[1] == "add" {
			_ = os.MkdirAll(wt, 0o755) // what the killed git left behind
		}
	}}}
	if _, _, err := a.createSession("demo", "half", "", "", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("expected failure")
	}
	var rmWT bool
	for _, c := range git.calls {
		rmWT = rmWT || strings.HasPrefix(strings.Join(c, " "), "@/repo worktree remove "+wt)
	}
	if !rmWT {
		t.Fatalf("half-made checkout not removed; calls = %v", git.calls)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("half-made checkout still on disk: %v", err)
	}
}

// A branch or base starting with "-" would reach git as an option.
func TestCreateSessionRejectsOptionLikeRefs(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	for _, c := range []struct{ branch, base string }{{"--upload-pack=x", ""}, {"", "--upload-pack=x"}} {
		if _, _, err := a.createSession("demo", "n", "", c.branch, "", true, boolPtr(false), c.base, "", ""); err == nil {
			t.Fatalf("branch=%q base=%q: expected error", c.branch, c.base)
		}
	}
	if len(git.calls) != 0 {
		t.Fatalf("git ran before validation: %v", git.calls)
	}
}

func staleWorktreeFixture(t *testing.T, staleWT string) (*App, *fakeGitRunner) {
	t.Helper()
	a, git, _ := newTestApp(t, gitProject("/repo"))
	git.out["worktree list --porcelain"] = "worktree " + staleWT + "\nbranch refs/heads/feature/login-page\n"
	return a, git
}

func assertNoWorktreeRemove(t *testing.T, git *fakeGitRunner) {
	t.Helper()
	for _, c := range git.calls {
		if strings.HasPrefix(strings.Join(c, " "), "@/repo worktree remove") {
			t.Fatalf("must not remove the worktree; calls = %v", git.calls)
		}
	}
}

// A parked session's checkout is not "stale": its record would point at nothing.
func TestCreateSessionExistingBranchKeepsParkedSessionWorktree(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	staleWT := filepath.Join(a.WorktreeRoot, "demo", "parked")
	git.out["worktree list --porcelain"] = "worktree " + staleWT + "\nbranch refs/heads/feature/login-page\n"
	_ = a.Store.Put(session.Session{
		ID: "demo:parked", Project: "demo", Name: "parked", Branch: "feature/login-page",
		WorktreePath: staleWT, TmuxSession: "moomux-parked",
	})
	a.Tmux = &tmux.Client{Runner: &fakeTmuxRunner{out: map[string]string{}, failOn: map[string]bool{"has-session -t =moomux-parked": true}, failWithOutput: map[string]string{}, failFirstN: map[string]int{}}}

	if _, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("expected error: worktree belongs to a parked session")
	}
	assertNoWorktreeRemove(t, git)
}

// A worktree made by hand outside WorktreeRoot may hold gitignored files and a lock.
func TestCreateSessionExistingBranchKeepsWorktreeOutsideRoot(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "my-own-checkout")
	a, git := staleWorktreeFixture(t, outside)
	if _, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("expected error for a worktree outside WorktreeRoot")
	}
	assertNoWorktreeRemove(t, git)
}

// git prints the resolved path; a symlinked root must still match the session's.
func TestCreateSessionExistingBranchKeepsLiveWorktreeUnderSymlinkedRoot(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	real := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(filepath.Join(real, "demo", "live"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	a.WorktreeRoot = link
	git.out["worktree list --porcelain"] = "worktree " + filepath.Join(real, "demo", "live") + "\nbranch refs/heads/feature/login-page\n"
	_ = a.Store.Put(session.Session{
		ID: "demo:live", Project: "demo", Name: "live", Branch: "feature/login-page",
		WorktreePath: filepath.Join(link, "demo", "live"), TmuxSession: "moomux-live",
	})
	if _, _, err := a.createSession("demo", "", "", "feature/login-page", "", true, boolPtr(false), "", "", ""); err == nil {
		t.Fatal("expected error: live session's worktree")
	}
	assertNoWorktreeRemove(t, git)
}

func TestChangeSummaryFailsClosedOnUnpushedCountError(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", WorktreePath: "/wt"})
	git.failOn["rev-parse --abbrev-ref --symbolic-full-name @{u}"] = false
	git.failOn["rev-list --count @{u}..HEAD"] = true
	if _, _, ok := a.ChangeSummary("demo:feat"); ok {
		t.Fatal("a git error must not read as a safe 0 unpushed")
	}
}

func deleteCalls(git *fakeGitRunner) (removed, branchDeleted bool) {
	for _, c := range git.calls {
		j := strings.Join(c, " ")
		removed = removed || strings.Contains(j, "worktree remove")
		branchDeleted = branchDeleted || strings.Contains(j, "branch -D")
	}
	return
}

func TestDeleteSessionKeepsBranchWhenWorktreeSwitched(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	git.out["rev-parse --abbrev-ref HEAD"] = "other-branch"
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true, TmuxSession: "moomux-feat", WorktreePath: wt})

	hint, err := a.DeleteSession("demo:feat")
	if err != nil {
		t.Fatal(err)
	}
	if removed, deleted := deleteCalls(git); !removed || deleted {
		t.Fatalf("removed=%v branchDeleted=%v; calls = %v", removed, deleted, git.calls)
	}
	if !strings.Contains(hint, "kept branch feat") {
		t.Fatalf("hint = %q", hint)
	}
}

func TestDeleteSessionKeepsBranchWithPrunedUpstreamCommits(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	git.out["rev-parse --abbrev-ref HEAD"] = "feat"
	git.failOn["rev-parse --abbrev-ref --symbolic-full-name feat@{u}"] = true
	git.out["rev-list --count refs/heads/feat --not --remotes"] = "2"
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true, TmuxSession: "moomux-feat", WorktreePath: wt})

	hint, err := a.DeleteSession("demo:feat")
	if err != nil {
		t.Fatal(err)
	}
	if _, deleted := deleteCalls(git); deleted {
		t.Fatalf("branch with commits no remote has was deleted; calls = %v", git.calls)
	}
	if !strings.Contains(hint, "upstream is gone") {
		t.Fatalf("hint = %q", hint)
	}
}

func TestDeleteSessionDeletesPrunedBranchFullyOnRemote(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	git.out["rev-parse --abbrev-ref HEAD"] = "feat"
	git.failOn["rev-parse --abbrev-ref --symbolic-full-name feat@{u}"] = true
	git.out["rev-list --count refs/heads/feat --not --remotes"] = "0"
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true, TmuxSession: "moomux-feat", WorktreePath: wt})

	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if _, deleted := deleteCalls(git); !deleted {
		t.Fatalf("merged branch should be deleted; calls = %v", git.calls)
	}
}

// A hand-edited store entry pointing at the repo, or outside WorktreeRoot,
// must never reach RemoveWorktree's RemoveAll fallback.
func TestDeleteSessionNeverRemovesPathsOutsideWorktreeRoot(t *testing.T) {
	for name, path := range map[string]string{"repo": "/repo", "outside": filepath.Join(t.TempDir(), "elsewhere")} {
		t.Run(name, func(t *testing.T) {
			a, git, _ := newTestApp(t, gitProject("/repo"))
			_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true, TmuxSession: "moomux-feat", WorktreePath: path})
			hint, err := a.DeleteSession("demo:feat")
			if err != nil {
				t.Fatal(err)
			}
			if removed, deleted := deleteCalls(git); removed || deleted {
				t.Fatalf("removed=%v branchDeleted=%v; calls = %v", removed, deleted, git.calls)
			}
			if !strings.Contains(hint, "not a moomux worktree") {
				t.Fatalf("hint = %q", hint)
			}
			if _, ok := a.Store.Get("demo:feat"); ok {
				t.Fatal("record should still be deleted")
			}
		})
	}
}

// OpenSession revives what's needed and returns the hint, and opens no
// terminal — that's the front end's (see main.go's terminalBackend). It is
// EnsureTmux by another name, kept only so App satisfies tui.Backend.
func TestOpenSessionIsEnsureTmux(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: "/wt/feat", Agent: "codex",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = "/wt/feat\n"

	hint, err := a.OpenSession("demo:feat")
	if err != nil {
		t.Fatal(err)
	}
	// The one-time Codex hooks notice is EnsureTmux's, and reaching it is
	// how we know OpenSession is that call and nothing more.
	if !strings.Contains(hint, "~/.codex/hooks.json") {
		t.Fatalf("want EnsureTmux's hint passed straight through, got %q", hint)
	}
	if tm.called("new-session") {
		t.Fatalf("must not recreate a live session; calls = %v", tm.calls)
	}
	s, _ := a.Store.Get("demo:feat")
	if s.LastOpened.IsZero() {
		t.Fatalf("want LastOpened stamped, as EnsureTmux does")
	}
}

// TestEnsureTmuxKeepsLiveWindowName: opening a session whose tmux is already
// live must not rename its window, or the watcher's status glyph (and any
// manual rename) is wiped until the next state change.
func TestEnsureTmuxKeepsLiveWindowName(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: "/wt/feat",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = "/wt/feat\n"
	if _, err := a.EnsureTmux("demo:feat"); err != nil {
		t.Fatal(err)
	}
	for _, c := range tm.calls {
		if len(c) > 0 && c[0] == "rename-window" {
			t.Fatalf("live session's window was renamed: %v", c)
		}
	}
}

func TestOpenSessionStampsLastOpened(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	if _, err := codexhook.EnsureHooks(home); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: "/wt/feat", Agent: "codex",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = "/wt/feat\n"

	before := time.Now()
	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	sess, ok := a.Store.Get("demo:feat")
	if !ok {
		t.Fatal("session vanished")
	}
	if sess.LastOpened.Before(before) {
		t.Fatalf("LastOpened = %v, want at/after %v", sess.LastOpened, before)
	}
}

func TestOpenSessionCwdMismatchRecreates(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	// This session's agent defaults to claude, so OpenSession's agent
	// support repair (see repairAgentSupport) will run against the sandboxed
	// HOME (see newTestApp) — harmless here since this test only cares about
	// tmux recreation.
	wt := filepath.Join(t.TempDir(), "feat")
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat", WorktreePath: wt})
	tn := TmuxSessionName("demo:feat", "feat")
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = "/somewhere/else\n"
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"

	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if !tm.called("kill-session -t =moomux-feat") {
		t.Fatalf("expected kill-session; calls = %v", tm.calls)
	}
	// Recreation happens under the lazily-migrated hashed name.
	if !tm.called("new-session -d -s " + tn + " -c " + wt) {
		t.Fatalf("expected recreation; calls = %v", tm.calls)
	}
}

// A worktree reached through a symlink is not a cwd mismatch: tmux reports
// the pane's cwd resolved, so comparing it verbatim against the stored path
// killed a live session (and its agent) on every open. Common on macOS,
// where /tmp and /var are symlinks, and anywhere the projects directory is.
func TestOpenSessionSymlinkedWorktreeIsNotAMismatch(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	real := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat", WorktreePath: link})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = real + "\n"

	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if tm.called("kill-session") {
		t.Fatalf("live session killed over a symlinked worktree path; calls = %v", tm.calls)
	}
}

func TestOpenSessionDeadRecreatesWithAgent(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{
		ID: "demo:oc", Project: "demo", Name: "oc", TmuxSession: "moomux-oc",
		WorktreePath: "/wt/oc", Agent: "opencode", AgentPort: 4099,
	})
	tm.failOn["has-session -t =moomux-oc"] = true
	tm.out["list-panes -t ="+TmuxSessionName("demo:oc", "oc")+":^ -F #{pane_id}"] = "%0\n"

	if _, err := a.OpenSession("demo:oc"); err != nil {
		t.Fatal(err)
	}
	if !tm.called("send-keys -t %0 opencode Enter") {
		t.Fatalf("expected opencode relaunch without legacy port; calls = %v", tm.calls)
	}
}

func TestOpenSessionDeadRecreatesWithDangerousFlag(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:c", "c")
	_ = a.Store.Put(session.Session{
		ID: "demo:c", Project: "demo", Name: "c", TmuxSession: tn,
		WorktreePath: "/wt/c", Agent: "codex", Dangerous: true,
	})
	tm.failOn["has-session -t ="+tn] = true
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"

	if _, err := a.OpenSession("demo:c"); err != nil {
		t.Fatal(err)
	}
	if !tm.called("send-keys -t %0 codex --yolo Enter") {
		t.Fatalf("expected dangerous-flag relaunch; calls = %v", tm.calls)
	}
}

// TestOpenSessionRemovesOldClaudeHooks covers the upgrade path: a session
// created by an older moomux, whose hooks and markers are still on disk.
func TestOpenSessionRemovesOldClaudeHooks(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	path := writeOldClaudeHooks(t, home)
	marker := filepath.Join(home, ".claude", "sessions", "sess1.notify.json")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(`{"cwd":"/wt/a","status":"needs-input"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: wt, Agent: "claude",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = wt + "\n"

	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The message hook, which is current, may be there.
	if strings.Contains(string(data), "moomux hook claude set") || strings.Contains(string(data), "moomux hook claude clear") {
		t.Errorf("settings.json still has the old moomux hooks: %s", data)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("old marker not removed: stat err = %v", err)
	}
}

func TestOpenSessionRepairsMissingCodexHooks(t *testing.T) {
	// Codex hooks install globally (see codexhook.EnsureHooks's doc comment),
	// not per-worktree — newTestApp already sandboxes HOME so this doesn't
	// touch the real developer's ~/.codex/hooks.json.
	a, _, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	wt := filepath.Join(t.TempDir(), "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: wt, Agent: "codex",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = wt + "\n"

	// Predates the needs-input feature: no ~/.codex/hooks.json yet.
	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("expected OpenSession to backfill ~/.codex/hooks.json: %v", err)
	}
	if !strings.Contains(string(data), "moomux hook codex set") {
		t.Fatalf("hooks.json missing moomux hooks: %s", data)
	}
}

func TestOpenSessionRepairsMissingKillCommand(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	wt := filepath.Join(t.TempDir(), "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: wt, Agent: "claude",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = wt + "\n"

	// Session predates the /kill feature: no ~/.claude/commands/kill.md yet.
	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "commands", "kill.md")); err != nil {
		t.Fatalf("expected OpenSession to backfill ~/.claude/commands/kill.md: %v", err)
	}
}

func TestOpenSessionRepairsMissingCodexKillCommand(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	wt := filepath.Join(t.TempDir(), "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: wt, Agent: "codex",
	})
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_current_path}"] = wt + "\n"

	// Session predates the Codex command: neither the legacy prompt nor current
	// skill exists yet.
	if _, err := a.OpenSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "prompts", "kill.md")); err != nil {
		t.Fatalf("expected OpenSession to backfill legacy ~/.codex/prompts/kill.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "kill", "SKILL.md")); err != nil {
		t.Fatalf("expected OpenSession to backfill current ~/.agents/skills/kill/SKILL.md: %v", err)
	}
}

func TestOpenSessionSkipsHookRepairForOtherAgents(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	home, _ := os.UserHomeDir()
	wt := filepath.Join(t.TempDir(), "oc")
	_ = a.Store.Put(session.Session{
		ID: "demo:oc", Project: "demo", Name: "oc", TmuxSession: "moomux-oc",
		WorktreePath: wt, Agent: "opencode",
	})
	tm.out["list-panes -t =moomux-oc:^ -F #{pane_current_path}"] = wt + "\n"

	if _, err := a.OpenSession("demo:oc"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no ~/.claude/settings.json for a non-claude agent, stat err = %v", err)
	}
}

func TestOpenSessionUnknown(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	if _, err := a.OpenSession("demo:nope"); err == nil {
		t.Fatal("expected error")
	}
}

func TestEnsureTmuxRevives(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	tn := TmuxSessionName("demo:feat", "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", TmuxSession: "moomux-feat",
		WorktreePath: "/wt/feat", Agent: "claude",
	})
	tm.failOn["has-session -t =moomux-feat"] = true
	tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"

	before := time.Now()
	if _, err := a.EnsureTmux("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if !tm.called("new-session -d -s " + tn + " -c /wt/feat") {
		t.Fatalf("expected tmux recreate; calls = %v", tm.calls)
	}
	sess, ok := a.Store.Get("demo:feat")
	if !ok {
		t.Fatal("session vanished")
	}
	if sess.LastOpened.Before(before) {
		t.Fatalf("LastOpened = %v, want at/after %v", sess.LastOpened, before)
	}
}

func TestTmuxAliveAll(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a"})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", TmuxSession: "moomux-b"})
	tm.out["list-panes -a -F #{session_name}\t#{pane_pipe_pid}\t#{?pane_pipe,#{@moomux_codex_state},}\t#{pane_current_command}"] = "moomux-a\t\t\tzsh\nunrelated\t\t\tzsh\n"

	got := a.TmuxStates()
	if _, ok := got["demo:a"]; !ok || len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestKillTmux(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a"})

	if err := a.KillTmux("demo:a"); err != nil {
		t.Fatal(err)
	}
	if !tm.called("kill-session -t =moomux-a") {
		t.Fatalf("calls = %v", tm.calls)
	}

	// dead session: no-op, no error
	tm.calls = nil
	tm.failOn["has-session -t =moomux-a"] = true
	if err := a.KillTmux("demo:a"); err != nil {
		t.Fatal(err)
	}
	if tm.called("kill-session") {
		t.Fatalf("must not kill a dead session; calls = %v", tm.calls)
	}

	if err := a.KillTmux("demo:nope"); err == nil {
		t.Fatal("unknown id must fail")
	}
}

func TestWorktreeStatusFetchesOnceUntilStale(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat",
		WorktreePath: "/wt/feat",
	})

	fetchCalls := func() int {
		n := 0
		for _, c := range git.calls {
			if len(c) >= 4 && c[1] == "fetch" && c[2] == "origin" && c[3] == "feat" {
				n++
			}
		}
		return n
	}

	if _, _, ok := a.WorktreeStatus("demo:feat"); !ok {
		t.Fatal("WorktreeStatus not ok")
	}
	if n := fetchCalls(); n != 1 {
		t.Fatalf("fetch calls after first check = %d, want 1", n)
	}

	if _, _, ok := a.WorktreeStatus("demo:feat"); !ok {
		t.Fatal("WorktreeStatus not ok")
	}
	if n := fetchCalls(); n != 1 {
		t.Fatalf("fetch calls after second immediate check = %d, want still 1 (not due yet)", n)
	}

	a.lastFetch["demo:feat"] = time.Now().Add(-gitFetchStaleAfter - time.Second)
	if _, _, ok := a.WorktreeStatus("demo:feat"); !ok {
		t.Fatal("WorktreeStatus not ok")
	}
	if n := fetchCalls(); n != 2 {
		t.Fatalf("fetch calls after threshold elapsed = %d, want 2", n)
	}
}

func TestReorderSessionsPersistsGivenOrder(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Order: 1})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", Order: 2})

	if err := a.ReorderSessions([]string{"demo:b", "demo:a"}); err != nil {
		t.Fatal(err)
	}
	if got := a.Store.ByProject("demo"); got[0].ID != "demo:b" || got[1].ID != "demo:a" {
		t.Fatalf("order = %v, %v", got[0].ID, got[1].ID)
	}
}

// A reorder sends the order on screen, pins floated to the top. Persisting
// that verbatim would leave a session at the top after it is unpinned, so
// the pinned and unpinned groups keep the stored slots they had and ids
// only orders each group within its own slots.
func TestReorderSessionsKeepsPinsOutOfOrder(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	for i, id := range []string{"a", "b", "c", "d"} {
		_ = a.Store.Put(session.Session{ID: "demo:" + id, Project: "demo", Name: id, Order: int64(i + 1),
			Pinned: id == "b" || id == "d"})
	}
	order := func() string {
		var got []string
		for _, s := range a.Store.ByProject("demo") {
			got = append(got, strings.TrimPrefix(s.ID, "demo:"))
		}
		return strings.Join(got, " ")
	}

	// On screen: b d a c. Moving d above b swaps the two pins' slots.
	if err := a.ReorderSessions([]string{"demo:d", "demo:b", "demo:a", "demo:c"}); err != nil {
		t.Fatal(err)
	}
	if got, want := order(), "a d c b"; got != want {
		t.Fatalf("after moving a pin: order = %q, want %q", got, want)
	}
	// On screen: d b a c. Moving c above a swaps the unpinned slots only.
	if err := a.ReorderSessions([]string{"demo:d", "demo:b", "demo:c", "demo:a"}); err != nil {
		t.Fatal(err)
	}
	if got, want := order(), "c d a b"; got != want {
		t.Fatalf("after moving an unpinned session: order = %q, want %q", got, want)
	}
}

// TestReorderSessionsSkipsUnknownIDs guards against an unknown id (e.g. a
// session deleted by another moomux process between the TUI reading its
// displayed order and this call landing) aborting the whole reorder — it
// should simply be dropped from the persisted order rather than erroring.
func TestReorderSessionsSkipsUnknownIDs(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Order: 1})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", Order: 2})

	if err := a.ReorderSessions([]string{"demo:b", "demo:nope", "demo:a"}); err != nil {
		t.Fatal(err)
	}
	if got := a.Store.ByProject("demo"); got[0].ID != "demo:b" || got[1].ID != "demo:a" {
		t.Fatalf("order = %v, %v", got[0].ID, got[1].ID)
	}
}

// TestReorderSessionsUsesCallerOrderNotStoreOrder is a regression test for
// the bug where MoveSession (ReorderSessions' predecessor) recomputed peers
// via Store.ByProject (sorted by Order) instead of using the caller-supplied
// order. That diverges from Store order whenever the TUI's displayed list
// does — e.g. a pinned session floats to the top of the list — so
// reordering against ByProject's own recomputed peers either silently
// no-ops or reorders a pair the user never saw adjacent on screen.
// Here the caller's order is the reverse of the sessions' stored Order,
// simulating exactly that divergence, and the persisted order must follow
// it, not Order.
func TestReorderSessionsUsesCallerOrderNotStoreOrder(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Order: 1})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", Order: 2})
	_ = a.Store.Put(session.Session{ID: "demo:c", Project: "demo", Name: "c", Order: 3})

	// Store order is a, b, c — but the caller (simulating "b" floated to the
	// top for being tmux-alive, then "a" moved up past it) displays a, b, c.
	if err := a.ReorderSessions([]string{"demo:a", "demo:b", "demo:c"}); err != nil {
		t.Fatal(err)
	}
	got := a.Store.ByProject("demo")
	want := []string{"demo:a", "demo:b", "demo:c"}
	for i, w := range want {
		if got[i].ID != w {
			t.Fatalf("order[%d] = %s, want %s (full: %v)", i, got[i].ID, w, got)
		}
	}
}

// TestReorderSessionsLeavesArchivedSessionsUntouched is a regression test
// for the bug where MoveSession's ByProject-derived peers included archived
// sessions (ByProject never filters them) while the TUI's displayed order
// never does — a mismatch that could shift an archived session's Order as a
// side effect of reordering the active list. Passing only the active ids
// (as the TUI does) must never touch the archived one.
func TestReorderSessionsLeavesArchivedSessionsUntouched(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Order: 1})
	_ = a.Store.Put(session.Session{ID: "demo:archived", Project: "demo", Name: "old", Order: 2, Archived: true})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", Order: 3})

	if err := a.ReorderSessions([]string{"demo:b", "demo:a"}); err != nil {
		t.Fatal(err)
	}
	archived, ok := a.Store.Get("demo:archived")
	if !ok || archived.Order != 2 {
		t.Fatalf("archived session's Order changed: %+v", archived)
	}
}

// A folder does carry a position now — but only in the folder-first
// view's own 1..N space (config.FolderMeta.Order), never interleaved with
// session.Session.Order, which is what made the previous stored folder
// order drift every time Store.Reorder renumbered a subset of a project's
// sessions. Creating one puts it after every folder that already has a
// place, so Order 0 stays reserved for "written before this existed".
func TestCreateFolderPositionsLast(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Order: 1})

	for i, name := range []string{"first", "second"} {
		if err := a.CreateFolder(name); err != nil {
			t.Fatal(err)
		}
		if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
			t.Fatal(err)
		}
		meta, ok := a.Cfg.Folders[name]
		if !ok {
			t.Fatalf("expected folder %q to be created", name)
		}
		if want := int64(i + 1); meta.Order != want {
			t.Fatalf("folder %q Order = %d, want %d", name, meta.Order, want)
		}
	}
}

// A folder name that can't be drawn as a list row must be refused at the
// core, not in a form handler: internal/ipc reaches these same mutators
// from another front end, where no form ever ran.
func TestFolderNamesAreValidatedAtTheCore(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})

	// "" is not in this list: it is SetSessionFolder's own "put this back at
	// top level", and CreateFolder rejects it on its own below.
	for _, name := range []string{"   ", "a\nb", "with\ttab", strings.Repeat("x", config.FolderNameMax+1)} {
		if err := a.CreateFolder(name); err == nil {
			t.Errorf("CreateFolder(%q) succeeded, want an error", name)
		}
		if _, err := a.SetSessionFolder("demo:a", name); err == nil {
			t.Errorf("SetSessionFolder(%q) succeeded, want an error", name)
		}
	}
	if err := a.CreateFolder(""); err == nil {
		t.Error("CreateFolder(\"\") succeeded, want an error")
	}

	// Surrounding whitespace is trimmed rather than rejected, so " auth "
	// and "auth" can't become two folders that look identical on screen.
	if err := a.CreateFolder(" auth "); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Cfg.Folders["auth"]; !ok {
		t.Fatalf("expected the name to be trimmed to \"auth\", got %v", a.Cfg.Folders)
	}
	if _, err := a.SetSessionFolder("demo:a", " auth "); err != nil {
		t.Fatal(err)
	}
	if s, _ := a.Store.Get("demo:a"); s.Folder != "auth" {
		t.Fatalf("session filed under %q, want the trimmed \"auth\"", s.Folder)
	}
}

// The folder namespace is global, so a name is taken even when its only
// members live in another project — deliberately, since merging into that
// folder is the whole point of the namespace. Nothing else would notice
// the difference: with per-project folders this second call succeeded.
func TestCreateFolderRejectsDuplicateNameAcrossProjects(t *testing.T) {
	a, _, _ := newTestApp(t, twoProjects())
	if err := a.CreateFolder("dup"); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateFolder("dup"); err == nil {
		t.Fatal("expected an error creating a folder that already exists")
	}

	// Same again, for a folder that exists only because a session of some
	// other project was filed into it.
	_ = a.Store.Put(session.Session{ID: "other:x", Project: "other", Name: "x"})
	if _, err := a.SetSessionFolder("other:x", "auth"); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateFolder("auth"); err == nil {
		t.Fatal("expected an error: \"auth\" already exists in the global namespace")
	}
}

// A folder's members can span projects: filing a session into a folder
// first used by another project joins them rather than making a second
// folder that happens to share a string.
func TestSetSessionFolderSpansProjects(t *testing.T) {
	a, _, _ := newTestApp(t, twoProjects())
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})
	_ = a.Store.Put(session.Session{ID: "other:b", Project: "other", Name: "b"})

	if _, err := a.SetSessionFolder("demo:a", "auth"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSessionFolder("other:b", "auth"); err != nil {
		t.Fatal(err)
	}
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	if len(a.Cfg.Folders) != 1 {
		t.Fatalf("folders = %v, want the single shared \"auth\"", a.Cfg.Folders)
	}
	if meta := a.Cfg.Folders["auth"]; meta.Order != 1 {
		t.Fatalf("auth meta = %+v, want the Order from its first use kept", meta)
	}
	for _, id := range []string{"demo:a", "other:b"} {
		if s, _ := a.Store.Get(id); s.Folder != "auth" {
			t.Fatalf("%s filed under %q, want auth", id, s.Folder)
		}
	}
}

// ReorderFolders numbers what it is given 1..N and then keeps counting
// through everything it wasn't given, so the result is always one complete
// 1..N space — there is no Hidden flag at the folder level, so a client
// showing a subset is showing a filtered view, not the whole list.
func TestReorderFoldersNumbersNamedThenTheRest(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	for _, name := range []string{"a", "b", "c", "d"} {
		if err := a.CreateFolder(name); err != nil {
			t.Fatal(err)
		}
	}

	if err := a.ReorderFolders([]string{"c", "nope", "a"}); err != nil {
		t.Fatal(err)
	}
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	// c, a named first; then b and d after them, keeping the relative
	// order they already had (b was 2, d was 4).
	want := map[string]int64{"c": 1, "a": 2, "b": 3, "d": 4}
	for name, order := range want {
		if got := a.Cfg.Folders[name].Order; got != order {
			t.Errorf("folder %q Order = %d, want %d (all: %v)", name, got, order, a.Cfg.Folders)
		}
	}
}

func TestSetSessionFolderCreatesFolderOnFirstUse(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Order: 3})

	got, err := a.SetSessionFolder("demo:a", "auth")
	if err != nil {
		t.Fatal(err)
	}
	if got.Folder != "auth" {
		t.Fatalf("session.Folder = %q, want auth", got.Folder)
	}
	if _, ok := a.Cfg.Folders["auth"]; !ok {
		t.Fatal("expected folder \"auth\" to be created")
	}
}

func TestSetSessionFolderEmptyRemovesFromFolder(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Folder: "auth"})

	got, err := a.SetSessionFolder("demo:a", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Folder != "" {
		t.Fatalf("session.Folder = %q, want empty (top-level)", got.Folder)
	}
}

func folderExists(t *testing.T, a *App, name string) bool {
	t.Helper()
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	_, ok := a.Cfg.Folders[name]
	return ok
}

func TestSetSessionFolderPrunesFolderWhenLastMemberLeaves(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Folder: "auth"})
	seedFolders(t, a, "auth")

	if _, err := a.SetSessionFolder("demo:a", ""); err != nil {
		t.Fatal(err)
	}
	if folderExists(t, a, "auth") {
		t.Fatal("folder auth should be pruned once its last member leaves")
	}
}

func TestSetSessionFolderKeepsFolderWithOtherMembers(t *testing.T) {
	a, _, _ := newTestApp(t, twoProjects())
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Folder: "auth"})
	_ = a.Store.Put(session.Session{ID: "other:a", Project: "other", Name: "a", Folder: "auth"})
	seedFolders(t, a, "auth")

	if _, err := a.SetSessionFolder("demo:a", ""); err != nil {
		t.Fatal(err)
	}
	if !folderExists(t, a, "auth") {
		t.Fatal("folder auth still has a member in another project and must be kept")
	}
}

func TestSetSessionFolderKeepsFolderCreatedButNeverFilled(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Folder: "auth"})
	seedFolders(t, a, "auth")
	if err := a.CreateFolder("fresh"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.SetSessionFolder("demo:a", ""); err != nil {
		t.Fatal(err)
	}
	if !folderExists(t, a, "fresh") {
		t.Fatal("a folder that never had a member was not emptied by this move and must be kept")
	}
}

func TestRenameFolderUpdatesMembersAndRejectsCollision(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Folder: "old"})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", Folder: "other"})
	seedFolders(t, a, "old", "other")

	if err := a.RenameFolder("old", "new"); err != nil {
		t.Fatal(err)
	}
	if _, exists := a.Cfg.Folders["old"]; exists {
		t.Fatal("old folder name should no longer exist")
	}
	if _, exists := a.Cfg.Folders["new"]; !exists {
		t.Fatal("expected folder \"new\" to exist")
	}
	member, ok := a.Store.Get("demo:a")
	if !ok || member.Folder != "new" {
		t.Fatalf("member session.Folder = %+v, want \"new\"", member)
	}
	other, ok := a.Store.Get("demo:b")
	if !ok || other.Folder != "other" {
		t.Fatalf("unrelated session's folder changed: %+v", other)
	}

	if err := a.RenameFolder("new", "other"); err == nil {
		t.Fatal("expected an error renaming onto an existing folder name")
	}
}

func TestSetFolderCollapsedPersists(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	seedFolders(t, a, "auth")

	if err := a.SetFolderCollapsed("auth", true); err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.Folders["auth"].Collapsed {
		t.Fatal("expected auth folder to be collapsed")
	}
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.Folders["auth"].Collapsed {
		t.Fatal("collapsed state did not persist to disk")
	}
}

// Deleting a folder un-parents its members wherever they are: membership
// spans projects now, so stopping at the current one would leave sessions
// filed under a folder that no longer exists.
func TestDeleteFolderUnparentsMembersInEveryProject(t *testing.T) {
	a, _, _ := newTestApp(t, twoProjects())
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Folder: "auth"})
	_ = a.Store.Put(session.Session{ID: "other:a", Project: "other", Name: "a", Folder: "auth"})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", Folder: "other"})
	seedFolders(t, a, "auth", "other")

	if err := a.DeleteFolder("auth"); err != nil {
		t.Fatal(err)
	}
	if _, exists := a.Cfg.Folders["auth"]; exists {
		t.Fatal("expected auth folder to be deleted")
	}
	for _, id := range []string{"demo:a", "other:a"} {
		member, ok := a.Store.Get(id)
		if !ok || member.Folder != "" {
			t.Fatalf("%s should be un-parented to top-level, got %+v", id, member)
		}
	}
	other, ok := a.Store.Get("demo:b")
	if !ok || other.Folder != "other" {
		t.Fatalf("unrelated session's folder changed: %+v", other)
	}
}

func TestMoveProject(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"alpha": {Repo: "/a"}, "beta": {Repo: "/b"},
	})

	if err := a.MoveProject("beta", -1); err != nil {
		t.Fatal(err)
	}
	if got := a.Projects(); got[0] != "beta" || got[1] != "alpha" {
		t.Fatalf("order = %v", got)
	}
	// out of bounds: no-op
	if err := a.MoveProject("beta", -1); err != nil {
		t.Fatal(err)
	}
	if err := a.MoveProject("nope", 1); err == nil {
		t.Fatal("unknown project must fail")
	}
}

// TestProjectMutationsSurviveConcurrentWriter mirrors the session store's
// TestConcurrentWriterSurvivesMutation: two App instances (e.g. two moomux
// TUIs, or a TUI + `moomux spawn`) sharing the same config.toml must not
// let one's write clobber a project the other added in the meantime.
func TestProjectMutationsSurviveConcurrentWriter(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := config.Save(cfgPath, &config.Config{Projects: map[string]config.Project{}}); err != nil {
		t.Fatal(err)
	}

	newApp := func() *App {
		return &App{
			Cfg:          &config.Config{Projects: map[string]config.Project{}},
			CfgPath:      cfgPath,
			Store:        &session.Store{Path: filepath.Join(dir, "sessions.json")},
			Tmux:         &tmux.Client{Runner: &fakeTmuxRunner{out: map[string]string{}, failOn: map[string]bool{}}},
			Git:          &gitwt.Client{Runner: &fakeGitRunner{failOn: map[string]bool{}, out: map[string]string{}}},
			WorktreeRoot: filepath.Join(dir, "worktrees"),
		}
	}
	first, second := newApp(), newApp()

	if err := second.AddPlainProject("beta", config.Project{Repo: filepath.Join(dir, "beta")}); err != nil {
		t.Fatal(err)
	}
	// first's Cfg was built before beta was added; its own mutation must
	// not overwrite beta with a stale in-memory snapshot.
	if err := first.AddPlainProject("alpha", config.Project{Repo: filepath.Join(dir, "alpha")}); err != nil {
		t.Fatal(err)
	}

	final, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := final.Projects["beta"]; !ok {
		t.Fatal("project \"beta\" added by a concurrent App was lost")
	}
	if _, ok := final.Projects["alpha"]; !ok {
		t.Fatal("project \"alpha\" missing")
	}
}

func TestSetSessionTags(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})

	s, err := a.SetSessionTags("demo:a", "https://ticket/1", "https://pr/2")
	if err != nil {
		t.Fatal(err)
	}
	if s.Ticket != "https://ticket/1" || s.PR != "https://pr/2" {
		t.Fatalf("session = %+v", s)
	}
	if _, err := a.SetSessionTags("demo:nope", "", ""); err == nil {
		t.Fatal("unknown id must fail")
	}
}

func TestSessionForPath(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "a")
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", WorktreePath: wt})

	if s, ok := a.SessionForPath(wt); !ok || s.ID != "demo:a" {
		t.Fatalf("exact match: s=%+v ok=%v", s, ok)
	}
	if s, ok := a.SessionForPath(filepath.Join(wt, "sub", "dir")); !ok || s.ID != "demo:a" {
		t.Fatalf("subdirectory match: s=%+v ok=%v", s, ok)
	}
	if _, ok := a.SessionForPath(filepath.Join(a.WorktreeRoot, "b")); ok {
		t.Fatal("sibling worktree must not match")
	}
	if _, ok := a.SessionForPath(filepath.Dir(a.WorktreeRoot)); ok {
		t.Fatal("worktree's own parent must not match")
	}
}

func TestSessionForPathThroughSymlink(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	worktree := t.TempDir()
	subdir := filepath.Join(worktree, "src")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(worktree, alias); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Put(session.Session{ID: "demo:a", WorktreePath: alias}); err != nil {
		t.Fatal(err)
	}
	if s, ok := a.SessionForPath(subdir); !ok || s.ID != "demo:a" {
		t.Fatalf("resolved worktree subdirectory: s=%+v ok=%v", s, ok)
	}
}

func TestSessionForTmuxName(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a-1234"})
	_ = a.Store.Put(session.Session{ID: "demo:b", Project: "demo", Name: "b", TmuxSession: "moomux-b-5678"})

	if s, ok := a.SessionForTmuxName("moomux-b-5678"); !ok || s.ID != "demo:b" {
		t.Fatalf("s=%+v ok=%v", s, ok)
	}
	if _, ok := a.SessionForTmuxName("moomux-nonexistent"); ok {
		t.Fatal("unknown tmux session must not match")
	}
}

func TestSetSessionArchived(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})

	s, err := a.SetSessionArchived("demo:a", true)
	if err != nil || !s.Archived {
		t.Fatalf("s=%+v err=%v", s, err)
	}
	s, err = a.SetSessionArchived("demo:a", false)
	if err != nil || s.Archived {
		t.Fatalf("s=%+v err=%v", s, err)
	}
}

func TestAddProject(t *testing.T) {
	repo := t.TempDir()
	mustGit(t, repo, "init", "-b", "main")
	a, _, _ := newTestApp(t, map[string]config.Project{})

	if _, err := a.AddProject("demo", config.Project{Repo: repo}); err != nil {
		t.Fatal(err)
	}
	p := a.Cfg.Projects["demo"]
	if p.Kind != "git" || p.BaseBranch != "main" {
		t.Fatalf("project = %+v", p)
	}
	if _, err := os.Stat(a.CfgPath); err != nil {
		t.Fatalf("config not saved: %v", err)
	}
}

func TestUpdateProject(t *testing.T) {
	repo := t.TempDir()
	mustGit(t, repo, "init", "-b", "main")
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: repo, BaseBranch: "main"},
	})

	updated := config.Project{
		Repo: repo, BaseBranch: "trunk", BranchPrefix: "alan",
		NoWorktree: true,
	}
	if err := a.UpdateProject("demo", updated); err != nil {
		t.Fatal(err)
	}
	got := a.Cfg.Projects["demo"]
	if got.Kind != "git" || got.BaseBranch != "trunk" ||
		got.BranchPrefix != "alan" || !got.NoWorktree {
		t.Fatalf("project = %+v", got)
	}

	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Projects["demo"]; got.BranchPrefix != "alan" || got.Kind != "git" {
		t.Fatalf("persisted project = %+v", got)
	}
}

func TestSetAutoSubmitDefault(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})

	if err := a.SetAutoSubmitDefault(true); err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.AutoSubmitDefault {
		t.Fatal("AutoSubmitDefault not set in memory")
	}

	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.AutoSubmitDefault {
		t.Fatal("AutoSubmitDefault not persisted")
	}
}

func TestSetSortRecentFirst(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})

	if err := a.SetSortRecentFirst(true); err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.SortRecentFirst {
		t.Fatal("SortRecentFirst not set in memory")
	}

	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.SortRecentFirst {
		t.Fatal("SortRecentFirst not persisted")
	}
}

// TestSetTailnetListenReportsChange guards what Pair announces: only the
// call that actually turned the flag on says so.
func TestSetTailnetListenReportsChange(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})

	changed, err := a.SetTailnetListen(true)
	if err != nil || !changed {
		t.Fatalf("first SetTailnetListen(true) = (%v, %v), want (true, nil)", changed, err)
	}
	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.TailnetListen {
		t.Fatal("TailnetListen not persisted")
	}

	changed, err = a.SetTailnetListen(true)
	if err != nil || changed {
		t.Fatalf("second SetTailnetListen(true) = (%v, %v), want (false, nil)", changed, err)
	}
}

// TestSetTailnetListenReportsChangeOnceUnderConcurrency: two front ends
// pairing at the same moment must not both say they opened the tailnet —
// the before and after are read under one hold of cfgMu.
func TestSetTailnetListenReportsChangeOnceUnderConcurrency(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})

	const n = 8
	results := make(chan bool, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			changed, err := a.SetTailnetListen(true)
			if err != nil {
				t.Error(err)
			}
			results <- changed
		}()
	}
	wg.Wait()
	close(results)
	turnedOn := 0
	for changed := range results {
		if changed {
			turnedOn++
		}
	}
	if turnedOn != 1 {
		t.Fatalf("%d calls reported turning the listener on, want exactly 1", turnedOn)
	}
}

func TestSetAutoTmux(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})

	if err := a.SetAutoTmux(true); err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.AutoTmux {
		t.Fatal("AutoTmux not set in memory")
	}

	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.AutoTmux {
		t.Fatal("AutoTmux not persisted")
	}
}

// TestSetTerminalPaneDropsTheShellSplit guards the "terminal pane" setting:
// on (the zero value) keeps the agent + shell split, off opens the agent
// alone, and the choice survives a reload.
func TestSetTerminalPaneDropsTheShellSplit(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})
	splits := func() int {
		n := 0
		for _, c := range tm.calls {
			if len(c) > 0 && c[0] == "split-window" {
				n++
			}
		}
		return n
	}

	if err := a.newTmuxSession("moomux-a", t.TempDir(), "", "", "a"); err != nil {
		t.Fatal(err)
	}
	if splits() != 1 {
		t.Fatalf("default: %d split-window calls, want 1", splits())
	}

	if err := a.SetTerminalPane(false); err != nil {
		t.Fatal(err)
	}
	if loaded, err := config.Load(a.CfgPath); err != nil || !loaded.NoTerminalPane {
		t.Fatalf("NoTerminalPane not persisted (err %v)", err)
	}
	if err := a.newTmuxSession("moomux-b", t.TempDir(), "", "", "b"); err != nil {
		t.Fatal(err)
	}
	if splits() != 1 {
		t.Fatalf("terminal pane off: %d split-window calls total, want still 1", splits())
	}
}

func TestSessionsSortsByLastOpenedWhenSortRecentFirstIsOn(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{
		"demo": {Kind: "git", Repo: t.TempDir()},
	})
	t0 := time.Now()
	_ = a.Store.Put(session.Session{ID: "opened-earlier", Project: "demo", CreatedAt: t0.Add(-time.Hour), LastOpened: t0.Add(-time.Minute)})
	_ = a.Store.Put(session.Session{ID: "opened-later", Project: "demo", CreatedAt: t0.Add(-2 * time.Hour), LastOpened: t0})

	// Default (manual order unset on both): falls back to CreatedAt desc.
	if got := a.Sessions(); got[0].ID != "opened-earlier" {
		t.Fatalf("expected manual-order default to sort by CreatedAt desc, got %s first", got[0].ID)
	}

	if err := a.SetSortRecentFirst(true); err != nil {
		t.Fatal(err)
	}
	if got := a.Sessions(); got[0].ID != "opened-later" {
		t.Fatalf("expected recent-first sort to put most-recently-opened first, got %s first", got[0].ID)
	}
}

func TestUpdatePlainProjectPreservesKindAndClearsGitSettings(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "notes")
	a, _, _ := newTestApp(t, map[string]config.Project{
		"notes": {Kind: "plain", Repo: t.TempDir()},
	})

	err := a.UpdateProject("notes", config.Project{
		Kind: "git", Repo: repo, BaseBranch: "main", BranchPrefix: "x",
		NoWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := a.Cfg.Projects["notes"]
	if got.Kind != "plain" || got.Repo != repo ||
		got.BaseBranch != "" || got.BranchPrefix != "" || got.NoWorktree {
		t.Fatalf("project = %+v", got)
	}
	if _, err := os.Stat(repo); err != nil {
		t.Fatalf("plain repo was not created: %v", err)
	}
}

func TestUpdateProjectNoWorktreeFlipBlockedWithSessions(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", WorktreePath: "/wt/feat"})

	p := a.Cfg.Projects["demo"]
	p.NoWorktree = true
	if err := a.UpdateProject("demo", p); err == nil {
		t.Fatal("flipping worktree mode with live sessions must fail")
	}
	if a.Cfg.Projects["demo"].NoWorktree {
		t.Fatal("config must be unchanged after rejected update")
	}
}

func TestUpdateProjectValidationAndRollback(t *testing.T) {
	repo := t.TempDir()
	mustGit(t, repo, "init", "-b", "main")
	original := config.Project{Kind: "git", Repo: repo, BaseBranch: "main"}
	a, _, _ := newTestApp(t, map[string]config.Project{"demo": original})

	if err := a.UpdateProject("missing", original); err == nil {
		t.Fatal("unknown project must fail")
	}
	invalid := original
	invalid.Repo = t.TempDir()
	if err := a.UpdateProject("demo", invalid); !errors.Is(err, gitwt.ErrNotGitRepo) {
		t.Fatalf("non-repository error = %v", err)
	}

	a.CfgPath = t.TempDir()
	updated := original
	updated.BranchPrefix = "alan"
	if err := a.UpdateProject("demo", updated); err == nil {
		t.Fatal("config write must fail")
	}
	if got := a.Cfg.Projects["demo"]; !reflect.DeepEqual(got, original) {
		t.Fatalf("project after rollback = %+v, want %+v", got, original)
	}
}

// TestSessionsPicksUpExternallySpawnedSession covers `moomux spawn`: a
// second process shares the same sessions.json and writes a new session via
// its own *Store while this App's Store is already loaded in memory.
// Sessions() must see it without requiring a mutating call (archive,
// delete, reorder) on this App's Store first.
func TestSessionsPicksUpExternallySpawnedSession(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))

	other := &session.Store{Path: a.Store.Path}
	if err := other.Load(); err != nil {
		t.Fatal(err)
	}
	spawned := session.Session{ID: "demo:spawned", Project: "demo", Name: "spawned"}
	if err := other.Put(spawned); err != nil {
		t.Fatal(err)
	}

	got := a.Sessions()
	found := false
	for _, s := range got {
		if s.ID == spawned.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("Sessions() = %v, want it to include externally spawned session %q", got, spawned.ID)
	}
}

func TestSetSessionStatusTitle(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	s := session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	tm.calls = nil

	if err := a.SetSessionStatusTitle(s.ID, watcher.Working); err != nil {
		t.Fatal(err)
	}
	wantCalls := [][]string{
		{"display-message", "-p", "-t", "=moomux-a:^", "#{window_name}"},
		{"rename-window", "-t", "=moomux-a:^", "● 🔥 a"},
	}
	if calls := withoutWindowLookup(tm.calls); !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", calls, wantCalls)
	}

	if err := a.SetSessionStatusTitle("demo:missing", watcher.Working); err != nil {
		t.Fatalf("unknown session should be a no-op, got err %v", err)
	}
}

// TestSetSessionStatusTitlePreservesUserRename verifies a status update only
// swaps the leading glyph and leaves a name the user typed directly via
// tmux's own rename-window (Ctrl-B ,) untouched, instead of clobbering it
// with the session's stored name.
func TestSetSessionStatusTitlePreservesUserRename(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	s := session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	tm.out = map[string]string{
		"display-message -p -t =moomux-a:^ #{window_name}": "● my custom name",
	}
	tm.calls = nil

	if err := a.SetSessionStatusTitle(s.ID, watcher.NeedsInput); err != nil {
		t.Fatal(err)
	}
	want := []string{"rename-window", "-t", "=moomux-a:^", "⚠ my custom name"}
	if calls := withoutWindowLookup(tm.calls); len(calls) != 2 || !reflect.DeepEqual(calls[1], want) {
		t.Fatalf("calls = %v, want rename call %v", calls, want)
	}
}

// TestSetSessionStatusTitleHealsMangledName covers the emoji-eating loop:
// tmux can hand back a window name with every non-ASCII character replaced
// by "_" (per display cell), and writing that back both lost the project
// emoji for good and hid the status glyph from stripStatusGlyph, so each
// update prepended another one. The canonical name must win instead.
func TestSetSessionStatusTitleHealsMangledName(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	s := session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	tm.out = map[string]string{
		"display-message -p -t =moomux-a:^ #{window_name}": "⚠ _ _ __ a",
	}
	tm.calls = nil

	if err := a.SetSessionStatusTitle(s.ID, watcher.Working); err != nil {
		t.Fatal(err)
	}
	want := []string{"rename-window", "-t", "=moomux-a:^", "● 🔥 a"}
	if calls := withoutWindowLookup(tm.calls); len(calls) != 2 || !reflect.DeepEqual(calls[1], want) {
		t.Fatalf("calls = %v, want rename call %v", calls, want)
	}
}

// withoutWindowLookup drops tmux.Client's one-off "which window is the agent
// in" query, which it caches per session, from an exact call-sequence
// assertion.
func withoutWindowLookup(calls [][]string) [][]string {
	var out [][]string
	for _, call := range calls {
		if len(call) > 0 && call[0] != "list-windows" {
			out = append(out, call)
		}
	}
	return out
}

// TestRenameSession verifies a rename updates the display name, the live
// tmux session, and the window title, while leaving ID/worktree/branch
// alone — the failure mode without the fix is the tmux session and its
// window title going stale, out of sync with the new stored name.
func TestRenameSession(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	s := session.Session{
		ID: "demo:a", Project: "demo", Name: "a",
		TmuxSession: "moomux-a", WorktreePath: "/wt/a", Branch: "a",
	}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	tm.out["display-message -p -t =moomux-a:^ #{window_name}"] = "🔥 a"
	tm.calls = nil

	got, err := a.RenameSession(s.ID, "b")
	if err != nil {
		t.Fatal(err)
	}
	wantTmux := TmuxSessionName(s.ID, "b")
	if got.Name != "b" || got.ID != "demo:a" || got.TmuxSession != wantTmux ||
		got.WorktreePath != "/wt/a" || got.Branch != "a" {
		t.Fatalf("session = %+v", got)
	}
	wantCalls := [][]string{
		{"has-session", "-t", "=moomux-a"},
		{"display-message", "-p", "-t", "=moomux-a:^", "#{window_name}"},
		{"rename-window", "-t", "=moomux-a:^", "🔥 b"},
		{"rename-session", "-t", "=moomux-a", wantTmux},
	}
	if calls := withoutWindowLookup(tm.calls); !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", calls, wantCalls)
	}

	stored, ok := a.Store.Get(s.ID)
	if !ok || stored.Name != "b" || stored.TmuxSession != wantTmux {
		t.Fatalf("stored session = %+v, ok=%v", stored, ok)
	}
}

// TestRenameSessionPreservesUserWindowRename mirrors
// TestSetSessionStatusTitlePreservesUserRename: a window name the user set
// directly (not the plain session name) must not be clobbered by a rename.
func TestRenameSessionPreservesUserWindowRename(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	s := session.Session{ID: "demo:a", Project: "demo", Name: "a", TmuxSession: "moomux-a"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	tm.out["display-message -p -t =moomux-a:^ #{window_name}"] = "my custom name"
	tm.calls = nil

	if _, err := a.RenameSession(s.ID, "b"); err != nil {
		t.Fatal(err)
	}
	for _, c := range tm.calls {
		if len(c) > 0 && c[0] == "rename-window" {
			t.Fatalf("must not overwrite a manually renamed window, got %v", c)
		}
	}
}

func TestRenameSessionRejectsCollision(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	for _, name := range []string{"a", "b"} {
		if err := a.Store.Put(session.Session{ID: "demo:" + name, Project: "demo", Name: name}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := a.RenameSession("demo:a", "b"); err == nil {
		t.Fatal("renaming onto an existing session's name must fail")
	}
}

func TestRenameSessionUnknownID(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	if _, err := a.RenameSession("demo:missing", "b"); err == nil {
		t.Fatal("unknown session must fail")
	}
}

func TestSetSessionAgentDoesNotTouchTmux(t *testing.T) {
	a, _, tm := newTestApp(t, gitProject("/repo"))
	original := session.Session{
		ID: "demo:a", Project: "demo", Name: "a",
		Agent: "claude", AgentPort: 4099,
	}
	if err := a.Store.Put(original); err != nil {
		t.Fatal(err)
	}
	tm.calls = nil

	got, err := a.SetSessionAgent(original.ID, "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Agent != "codex" || got.AgentPort != 4099 {
		t.Fatalf("session = %+v", got)
	}
	if len(tm.calls) != 0 {
		t.Fatalf("tmux calls = %v", tm.calls)
	}

	stored, ok := a.Store.Get(original.ID)
	if !ok || stored.Agent != "codex" {
		t.Fatalf("stored session = %+v, ok=%v", stored, ok)
	}
}

func TestSetSessionAgentValidationAndRollback(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	original := session.Session{ID: "demo:a", Project: "demo", Name: "a", Agent: "claude"}
	if err := a.Store.Put(original); err != nil {
		t.Fatal(err)
	}

	if _, err := a.SetSessionAgent("demo:missing", "codex", false); err == nil {
		t.Fatal("unknown session must fail")
	}
	if _, err := a.SetSessionAgent(original.ID, "other", false); err == nil {
		t.Fatal("unknown agent must fail")
	}

	a.Store.Path = t.TempDir()
	if _, err := a.SetSessionAgent(original.ID, "codex", false); err == nil {
		t.Fatal("session write must fail")
	}
	got, ok := a.Store.Get(original.ID)
	if !ok || got != original {
		t.Fatalf("session after rollback = %+v, ok=%v", got, ok)
	}
}

func TestAddProjectNotARepo(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{})
	_, err := a.AddProject("demo", config.Project{Repo: t.TempDir()})
	if !errors.Is(err, gitwt.ErrNotGitRepo) {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateProjectErrors(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{"exists": {Repo: "/x"}})
	cases := []struct {
		name string
		p    config.Project
	}{
		{"", config.Project{Repo: "/x"}},
		{"has space", config.Project{Repo: "/x"}},
		{"has/slash", config.Project{Repo: "/x"}},
		{"exists", config.Project{Repo: "/x"}},
		{"norepo", config.Project{}},
	}
	for _, c := range cases {
		p := c.p
		if err := a.validateProjectLocked(c.name, &p); err == nil {
			t.Errorf("validateProjectLocked(%q, %+v) should fail", c.name, c.p)
		}
	}
	// home expansion + base branch default
	p := config.Project{Repo: "~/somewhere"}
	if err := a.validateProjectLocked("ok", &p); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if p.Repo != filepath.Join(home, "somewhere") || p.BaseBranch != "main" {
		t.Fatalf("project = %+v", p)
	}
}

func TestInitProjectAndAdd(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{})
	repo := filepath.Join(t.TempDir(), "fresh")

	if err := a.InitProjectAndAdd("demo", config.Project{Repo: repo, BaseBranch: "trunk"}); err != nil {
		t.Fatal(err)
	}
	if err := gitwt.IsRepo(repo); err != nil {
		t.Fatalf("repo not initialized: %v", err)
	}
	if p := a.Cfg.Projects["demo"]; p.Kind != "git" || p.BaseBranch != "trunk" {
		t.Fatalf("project = %+v", p)
	}
}

func TestAddPlainProject(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{})
	dir := filepath.Join(t.TempDir(), "notes")

	if err := a.AddPlainProject("notes", config.Project{Repo: dir, BaseBranch: "main", BranchPrefix: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("dir not created: %v", err)
	}
	p := a.Cfg.Projects["notes"]
	if p.Kind != "plain" || p.BaseBranch != "" || p.BranchPrefix != "" {
		t.Fatalf("project = %+v", p)
	}
}

func TestRemoveProject(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{"demo": {Repo: "/x"}})

	if err := a.RemoveProject("nope"); err == nil {
		t.Fatal("unknown project must fail")
	}
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})
	if err := a.RemoveProject("demo"); err == nil || !strings.Contains(err.Error(), "still has sessions") {
		t.Fatalf("err = %v", err)
	}
	// archived sessions block removal too
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a", Archived: true})
	if err := a.RemoveProject("demo"); err == nil || !strings.Contains(err.Error(), "still has sessions") {
		t.Fatalf("archived err = %v", err)
	}
	_ = a.Store.Delete("demo:a")
	if err := a.RemoveProject("demo"); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Cfg.Projects["demo"]; ok {
		t.Fatal("project not removed")
	}
}

// Folders outlive the project they were used in now, and RemoveProject
// leaves them alone. It refuses while the project has any session left
// (archived included), so by the time it runs the project is filed under
// nothing — which means a "delete the folders that ended up memberless"
// sweep would not be scoped to this project at all, it would take every
// empty folder in the namespace, including one the user just created in
// the overlay for a project they are not touching.
func TestRemoveProjectKeepsFolders(t *testing.T) {
	a, _, _ := newTestApp(t, twoProjects())
	_ = a.Store.Put(session.Session{ID: "other:x", Project: "other", Name: "x", Folder: "shared"})
	seedFolders(t, a, "shared", "stranded")

	if err := a.RemoveProject("demo"); err != nil {
		t.Fatal(err)
	}
	if err := config.Reload(a.CfgPath, a.Cfg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shared", "stranded"} {
		if _, exists := a.Cfg.Folders[name]; !exists {
			t.Fatalf("removing a project deleted folder %q: %v", name, a.Cfg.Folders)
		}
	}
}

func TestDeleteSessionPrunesFolderWhenLastMemberGoes(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true,
		TmuxSession: "moomux-feat", WorktreePath: wt, Folder: "auth",
	})
	seedFolders(t, a, "auth")

	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if folderExists(t, a, "auth") {
		t.Fatal("folder auth should be pruned once its last member is deleted")
	}
}

func TestDeleteSessionWorktree(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat") // never created on disk
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true,
		TmuxSession: "moomux-feat", WorktreePath: wt,
	})

	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if !tm.called("kill-session -t =moomux-feat") {
		t.Fatalf("tmux calls = %v", tm.calls)
	}
	var sawRemove, sawBranchDelete bool
	for _, c := range git.calls {
		joined := strings.Join(c, " ")
		if joined == "@/repo worktree remove "+wt+" --force --force" {
			sawRemove = true
		}
		if joined == "@/repo branch -D feat" {
			sawBranchDelete = true
		}
	}
	if !sawRemove || !sawBranchDelete {
		t.Fatalf("git calls = %v", git.calls)
	}
	if _, ok := a.Store.Get("demo:feat"); ok {
		t.Fatal("session still in store")
	}
}

// gitSpy wraps a fakeGitRunner with a hook that sees each call first, for
// tests that care what the filesystem looked like when git was invoked.
type gitSpy struct {
	*fakeGitRunner
	before func(args []string)
}

func (g gitSpy) Run(dir string, args ...string) (string, error) {
	g.before(args)
	return g.fakeGitRunner.Run(dir, args...)
}

// linkedWorktree lays out a checkout the way `git worktree add` does: a .git
// *file* pointing back at the main repo, plus some content.
func linkedWorktree(t *testing.T, wt string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(wt, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /repo/.git/worktrees/feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "node_modules", "x.js"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Deleting a session used to wait on `git worktree remove` unlinking every
// file in the checkout — seconds per session once node_modules is in it.
// The checkout is renamed aside first, so git only has to unregister it,
// and the folder is emptied in the background.
func TestDeleteSessionTrashesWorktreeBeforeGit(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	linkedWorktree(t, wt)
	checkoutAtRemove := false
	a.Git = &gitwt.Client{Runner: gitSpy{git, func(args []string) {
		if strings.Join(args, " ") == "worktree remove "+wt+" --force --force" {
			_, err := os.Stat(wt)
			checkoutAtRemove = err == nil
		}
	}}}
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true,
		TmuxSession: "moomux-feat", WorktreePath: wt,
	})

	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if checkoutAtRemove {
		t.Fatal("git worktree remove ran with the checkout still in place")
	}
	a.trashWG.Wait()
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still on disk: %v", err)
	}
	if left, _ := os.ReadDir(a.trashDir()); len(left) != 0 {
		t.Fatalf("trash not emptied: %v", left)
	}
}

// A .git directory is a real repository, not a linked worktree: git refuses
// to remove one, and the trash shortcut must not route around that refusal.
func TestDeleteSessionNeverTrashesARealRepo(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	if err := os.MkdirAll(filepath.Join(wt, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	git.failOn["worktree remove "+wt+" --force --force"] = true
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat",
		TmuxSession: "moomux-feat", WorktreePath: wt,
	})

	if _, err := a.DeleteSession("demo:feat"); err == nil {
		t.Fatal("expected git's refusal to surface")
	}
	a.trashWG.Wait()
	if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
		t.Fatalf("real repo was touched: %v", err)
	}
}

// A process that quits mid-removal leaves the rest in the trash for the
// next start to finish.
func TestEmptyTrash(t *testing.T) {
	a, _, _ := newTestApp(t, nil)
	linkedWorktree(t, filepath.Join(a.trashDir(), "feat-123", "wt"))
	a.EmptyTrash()
	if _, err := os.Stat(a.trashDir()); !os.IsNotExist(err) {
		t.Fatalf("trash still there: %v", err)
	}
}

// A worktree another session already deleted must not block this delete.
func TestDeleteSessionMissingWorktree(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat") // gone from disk and from git
	git.failOn["worktree remove "+wt+" --force"] = true
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true,
		TmuxSession: "moomux-feat", WorktreePath: wt,
	})

	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Store.Get("demo:feat"); ok {
		t.Fatal("session still in store")
	}
}

func TestDeleteSessionRefusesProtected(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Protected: true})

	if _, err := a.DeleteSession("demo:feat"); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("err = %v", err)
	}
	if _, ok := a.Store.Get("demo:feat"); !ok {
		t.Fatal("protected session was deleted")
	}
	if _, err := a.SetSessionProtected("demo:feat", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
}

func TestCreateSessionDuplicateName(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")
	if _, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}
	_, _, err := a.createSession("demo", "feat", "", "", "", true, boolPtr(false), "", "", "")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
}

// TestCreateSessionTrustsClaudeWorktree guards against the "Do you trust the
// files in this folder?" dialog Claude Code shows on first launch in a
// directory it hasn't seen — every moomux session runs in a brand-new
// worktree, so without pre-trusting it, that dialog eats the agent's first
// real input (including StartFirstPrompt's typed prompt) with nobody there
// to click through it.
func TestCreateSessionTrustsClaudeWorktree(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	s, _, err := a.createSession("demo", "feat", "claude", "", "", true, boolPtr(false), "", "", "")
	if err != nil {
		t.Fatal(err)
	}

	home := os.Getenv("HOME")
	data, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		t.Fatalf("read .claude.json: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	// Claude Code's own trust checks read root.projects[dir], never root[dir]
	// directly — a top-level entry looks plausible but is silently ignored.
	projects, ok := root["projects"].(map[string]any)
	if !ok {
		t.Fatalf("no projects object: %v", root)
	}
	entry, ok := projects[s.WorktreePath].(map[string]any)
	if !ok {
		t.Fatalf("no projects entry for worktree %q: %v", s.WorktreePath, projects)
	}
	if entry["hasTrustDialogAccepted"] != true {
		t.Fatalf("hasTrustDialogAccepted = %v, want true", entry["hasTrustDialogAccepted"])
	}
}

// TestCreateSessionDoesNotTrustNonClaudeAgent guards the flip side: writing
// into ~/.claude.json for a codex/opencode session would be a no-op for that
// agent but still an unnecessary write nobody asked for.
func TestCreateSessionDoesNotTrustNonClaudeAgent(t *testing.T) {
	a, git, tm := newTestApp(t, gitProject("/repo"))
	tm.out["list-panes -t =moomux-feat:^ -F #{pane_id}"] = "%0\n"
	noBranch(git, "feat")

	if _, _, err := a.createSession("demo", "feat", "codex", "", "", true, boolPtr(false), "", "", ""); err != nil {
		t.Fatal(err)
	}

	home := os.Getenv("HOME")
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); !os.IsNotExist(err) {
		t.Fatalf(".claude.json should not exist for a non-claude session, stat err = %v", err)
	}
}

// A worktree-delete userscript's stdout should reach the caller as a hint,
// the same way a worktree-create script's output does for CreateSession.
func TestDeleteSessionSurfacesUserscriptOutput(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat", NewBranch: true,
		TmuxSession: "moomux-feat", WorktreePath: wt,
	})

	home := os.Getenv("HOME")
	scriptDir := filepath.Join(home, ".config", "moomux", "userscripts", "worktree-delete")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(scriptDir, "10-hello.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho bye from script\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	hint, err := a.DeleteSession("demo:feat")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hint, "bye from script") {
		t.Fatalf("hint = %q, want it to contain script output", hint)
	}
}

func TestDeleteSessionKeepsUserBranch(t *testing.T) {
	a, git, _ := newTestApp(t, gitProject("/repo"))
	wt := filepath.Join(a.WorktreeRoot, "demo", "feat")
	_ = a.Store.Put(session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feature/existing", NewBranch: false,
		TmuxSession: "moomux-feat", WorktreePath: wt,
	})
	git.failOn["has-session"] = true

	if _, err := a.DeleteSession("demo:feat"); err != nil {
		t.Fatal(err)
	}
	for _, c := range git.calls {
		if strings.Contains(strings.Join(c, " "), "branch -D") {
			t.Fatalf("must not delete a pre-existing branch; calls = %v", git.calls)
		}
	}
}

func TestDeleteSessionOrphanedProject(t *testing.T) {
	// Session whose project was removed from config: its worktree dir is
	// cleaned up (no git calls) — but only when moomux created it, i.e. it
	// lives under WorktreeRoot.
	a, git, _ := newTestApp(t, map[string]config.Project{})
	wt := filepath.Join(a.WorktreeRoot, "gone", "x")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.Put(session.Session{ID: "gone:x", Project: "gone", Name: "x", TmuxSession: "moomux-x", WorktreePath: wt})

	if _, err := a.DeleteSession("gone:x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree dir not removed: %v", err)
	}
	if len(git.calls) != 0 {
		t.Fatalf("git calls = %v", git.calls)
	}
	if _, err := a.DeleteSession("gone:nope"); err == nil {
		t.Fatal("unknown id must fail")
	}
}

func TestDeleteSessionOrphanedProjectKeepsRealFolder(t *testing.T) {
	// For a plain/no-worktree session, WorktreePath is the user's actual
	// project folder. If the project vanishes from config, deleting the
	// session must NOT delete that folder.
	a, _, _ := newTestApp(t, map[string]config.Project{})
	repo := filepath.Join(t.TempDir(), "real-project")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.Put(session.Session{ID: "gone:x", Project: "gone", Name: "x", TmuxSession: "moomux-x", WorktreePath: repo})

	if _, err := a.DeleteSession("gone:x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(repo); err != nil {
		t.Fatalf("user's project folder was deleted: %v", err)
	}
	if _, ok := a.Store.Get("gone:x"); ok {
		t.Fatal("store entry should still be deleted")
	}
}

func TestStartFirstPromptWaitsForPaneThenPastesTextThenSeparateEnter(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	// A transition from the pre-launch shell to the agent's idle screen —
	// see waitForPaneReady's doc comment for why a constant value here
	// wouldn't actually exercise the readiness wait (it would either look
	// "stable" from the very first poll, or, with the fix in place, run out
	// the full paneChangeTimeout waiting for a change that never comes).
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {"$ claude", "agent-idle", "agent-idle"},
	}

	if err := a.StartFirstPrompt("demo:x", "do the thing", true); err != nil {
		t.Fatal(err)
	}

	if !tm.called("capture-pane -p -t =demo:x:^") {
		t.Fatalf("did not poll pane readiness before sending: %v", tm.calls)
	}
	// The prompt must be delivered via tmux's paste buffer (load-buffer +
	// paste-buffer), not send-keys -l: send-keys submits text as individual
	// synthetic keystrokes, so a multi-line prompt's embedded newlines each
	// arrive as their own Enter — paste-buffer hands the terminal one atomic
	// block instead (see Client.PasteText's doc comment).
	if !tm.called("load-buffer do the thing") {
		t.Fatalf("did not stage the prompt via load-buffer: %v", tm.calls)
	}
	if !tm.called("paste-buffer -p -d -t =demo:x:^") {
		t.Fatalf("did not paste the staged buffer into the pane: %v", tm.calls)
	}
	// Enter must be a separate step from the paste — bundling it in is what a
	// terminal-raw-mode TUI's paste detection swallows.
	if !tm.called("send-keys -t =demo:x:^ Enter") {
		t.Fatalf("did not send a separate Enter to actually start the work: %v", tm.calls)
	}
}

// TestStartFirstPromptWaitsForActualPaneChangeBeforeStabilizing guards the
// exact bug reported in practice: a pane still showing the idle shell prompt
// right after the launch command was typed looks just as "stable" (same
// content on two consecutive polls) as an idle agent input box does, so a
// naive stability check fires immediately and types the prompt onto the
// shell before the agent has even opened. waitForPaneReady must wait for the
// pane to visibly change at least once before it starts checking for
// stability.
func TestStartFirstPromptWaitsForActualPaneChangeBeforeStabilizing(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {
			"$ claude", "$ claude", "$ claude", // idle shell, right after launch was typed
			"claude ready>", "claude ready>", "claude ready>", // agent took over and is idle
		},
	}

	if err := a.StartFirstPrompt("demo:x", "do the thing", true); err != nil {
		t.Fatal(err)
	}

	sendIdx := -1
	captureBeforeSend := 0
	for i, c := range tm.calls {
		joined := strings.Join(c, " ")
		if sendIdx == -1 && strings.HasPrefix(joined, "capture-pane") {
			captureBeforeSend++
		}
		if strings.HasPrefix(joined, "paste-buffer") {
			sendIdx = i
			break
		}
	}
	if sendIdx == -1 {
		t.Fatalf("never sent the prompt: %v", tm.calls)
	}
	// A naive "stable after 2 identical polls" check fires after just 2-3
	// captures of the still-idle shell, before the agent ever rendered.
	// Requiring more captures than that proves the pane's actual change was
	// waited for first.
	if captureBeforeSend < 4 {
		t.Fatalf("sent after only %d capture-pane polls — looks like it fired on the pre-launch shell, not the agent: %v", captureBeforeSend, tm.calls)
	}
}

// TestStartFirstPromptWaitsForPaneToSettleAfterTypingBeforePressingEnter
// guards the same class of race waitForPaneReady already guards against
// before typing, but on the other side of PasteText: a CLI that's still
// re-rendering the just-pasted text (e.g. collapsing a multi-line paste, or
// just a slower machine) can still be changing when a fixed, unconditional
// delay elapses, and pressing Enter into that mid-render state is exactly
// what swallows it instead of submitting. Enter must wait for the pane to
// actually stop changing after the prompt was typed, the same way typing
// waits for the pane to start changing after the agent was launched.
func TestStartFirstPromptWaitsForPaneToSettleAfterTypingBeforePressingEnter(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {
			"$ claude", "agent-idle", "agent-idle", // pre-type: change then stable
			"agent-idle: settling", "agent-idle: settled", "agent-idle: settled", // post-type: still re-rendering, then stable
		},
	}

	if err := a.StartFirstPrompt("demo:x", "do the thing", true); err != nil {
		t.Fatal(err)
	}

	sendIdx, enterIdx, capturesAfterSend := -1, -1, 0
	for i, c := range tm.calls {
		joined := strings.Join(c, " ")
		switch {
		case strings.HasPrefix(joined, "paste-buffer"):
			sendIdx = i
		case joined == "send-keys -t =demo:x:^ Enter":
			enterIdx = i
		case sendIdx != -1 && enterIdx == -1 && strings.HasPrefix(joined, "capture-pane"):
			capturesAfterSend++
		}
	}
	if sendIdx == -1 {
		t.Fatalf("never typed the prompt: %v", tm.calls)
	}
	if enterIdx == -1 {
		t.Fatalf("never pressed Enter: %v", tm.calls)
	}
	if capturesAfterSend < 2 {
		t.Fatalf("pressed Enter after only %d capture-pane polls following the typed text — looks like a blind sleep rather than waiting for the pane to actually settle: %v", capturesAfterSend, tm.calls)
	}
}

// TestStartFirstPromptRetriesEnterWhenPromptStillShowing guards the bug
// reported in practice on Claude specifically: waitForPaneReady's "stable for
// two polls" check can latch onto an early plateau in a multi-phase startup
// (splash screen frozen momentarily before the real input box renders)
// rather than the agent's actual final idle state. When that happens, the
// first Enter press can land in the narrow window where the agent's paste
// heuristic swallows it, leaving the typed prompt still sitting in the pane
// un-submitted. StartFirstPrompt must notice that and press Enter again
// rather than silently leaving the prompt untouched.
func TestStartFirstPromptRetriesEnterWhenPromptStillShowing(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {
			"$ claude", "agent-idle", "agent-idle", // pre-type: change then stable
			"agent-idle: do the thing", "agent-idle: do the thing", "agent-idle: do the thing", // consumed by waitForPaneReady's own stability check
			"agent-idle: do the thing", "agent-idle: do the thing", "agent-idle: do the thing", // post-type: settled
			// first Enter: swallowed — prompt is still sitting there for every
			// confirm poll, exhausting the attempt.
			"agent-idle: do the thing", "agent-idle: do the thing", "agent-idle: do the thing",
			"agent-idle: do the thing", "agent-idle: do the thing",
			// second Enter: actually submits.
			"agent-idle",
		},
	}

	if err := a.StartFirstPrompt("demo:x", "do the thing", true); err != nil {
		t.Fatal(err)
	}

	enterCount := 0
	for _, c := range tm.calls {
		if strings.Join(c, " ") == "send-keys -t =demo:x:^ Enter" {
			enterCount++
		}
	}
	if enterCount < 2 {
		t.Fatalf("prompt was still showing after the first Enter but no retry was sent: %v", tm.calls)
	}
}

func TestOpenCodeLaunchErrorLeavesFirstPromptOutOfShell(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	if err := a.Store.Put(session.Session{ID: "demo:oc", TmuxSession: "oc", Agent: "opencode"}); err != nil {
		t.Fatal(err)
	}
	tm.seq = map[string][]string{"capture-pane -p -t =oc:^": {"$ opencode", "OpenCode usage\n$ ", "OpenCode usage\n$ "}}
	tm.out["display-message -p -t =oc:^ #{pane_current_command}\t#{bracket_paste_flag}"] = "zsh\t1"
	if err := a.StartFirstPrompt("oc", "review the branch", true); err == nil || tm.called("load-buffer") {
		t.Fatalf("launch failure delivered prompt, error %v", err)
	}
}

func TestOpenCodeChecksFirstPromptSubmission(t *testing.T) {
	ready := "New session\n  ┃\n  ┃\n  ┃\n  ┃  Build · Model\n  ╹▀▀▀"
	draft := strings.Replace(ready, "  ┃\n  ┃\n", "  ┃\n  ┃  do the thing\n", 1)
	transcript := "  ┃\n  ┃  do the thing\n  ┃\nLocal reply\n" + ready
	for _, tc := range []struct {
		name, afterEnter string
		wantError        bool
	}{
		{name: "prompt moved to transcript", afterEnter: transcript},
		{name: "prompt stayed in composer", afterEnter: draft, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, tm := newTestApp(t, nil)
			if err := a.Store.Put(session.Session{ID: "demo:oc", TmuxSession: "oc", Agent: "opencode"}); err != nil {
				t.Fatal(err)
			}
			tm.seq = map[string][]string{"capture-pane -p -t =oc:^": {ready, draft, tc.afterEnter}}
			tm.out["display-message -p -t =oc:^ #{pane_current_command}\t#{bracket_paste_flag}"] = "opencode\t1"
			if err := a.StartFirstPrompt("oc", "do the thing", true); (err != nil) != tc.wantError {
				t.Fatalf("submission error = %v, want error: %t", err, tc.wantError)
			}
			count := 0
			for _, call := range tm.calls {
				if slices.Equal(call, []string{"send-keys", "-t", "=oc:^", "Enter"}) {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("sent Enter %d times, want 1", count)
			}
		})
	}
}

func TestOpenCodeWaitsForFirstPromptComposer(t *testing.T) {
	a, _, tm := newTestApp(t, nil)
	if err := a.Store.Put(session.Session{ID: "demo:oc", TmuxSession: "oc", Agent: "opencode"}); err != nil {
		t.Fatal(err)
	}
	capture := "capture-pane -p -t =oc:^"
	loading := "New session\n  ┃\n  ┃\n  ┃\n  ╹▀▀▀"
	ready := "New session\n  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · Model\n  ╹▀▀▀"
	draft := "New session\n  ┃\n  ┃  [Pasted ~3 lines]\n  ┃\n  ┃  Build · Model\n  ╹▀▀▀"
	tm.seq = map[string][]string{
		capture: {"$ opencode", loading, loading, loading, loading, ready, draft},
	}
	tm.out["display-message -p -t =oc:^ #{pane_current_command}\t#{bracket_paste_flag}"] = "opencode\t1"
	if err := a.StartFirstPrompt("oc", "line one\nline two\nline three", false); err != nil {
		t.Fatal(err)
	}
	captures := 0
	for _, call := range tm.calls {
		switch strings.Join(call, " ") {
		case capture:
			captures++
		case "load-buffer line one\nline two\nline three":
			if captures < 6 {
				t.Fatalf("pasted before OpenCode finished loading after %d captures", captures)
			}
		}
	}
	if !tm.called("paste-buffer") || tm.called("send-keys") {
		t.Fatalf("expected a draft without Enter: %v", tm.calls)
	}
}

func TestOpenCodeReportsDroppedFirstPromptPaste(t *testing.T) {
	a, _, tm := newTestApp(t, nil)
	if err := a.Store.Put(session.Session{ID: "demo:oc", TmuxSession: "oc", Agent: "opencode"}); err != nil {
		t.Fatal(err)
	}
	tm.out["capture-pane -p -t =oc:^"] = "New session\n  ┃\n  ┃\n  ┃\n  ┃  Build · Model\n  ╹▀▀▀"
	tm.out["display-message -p -t =oc:^ #{pane_current_command}\t#{bracket_paste_flag}"] = "opencode\t1"
	if err := a.StartFirstPrompt("oc", "do the thing", true); err == nil {
		t.Fatal("reported success even though the paste never appeared")
	}
	if !tm.called("paste-buffer") || tm.called("send-keys") {
		t.Fatalf("expected a paste attempt without Enter: %v", tm.calls)
	}
}

// TestStartFirstPromptRefusesStuckSSHPassphrasePrompt reproduces the
// incident this guards against: a worktree-create userscript (or the
// agent's launch command itself) needs to auth over SSH, a stale
// SSH_AUTH_SOCK forces a fallback to an interactive tty passphrase prompt,
// and that prompt sits there looking exactly as "stable" as an idle agent
// input box. StartFirstPrompt must recognize it and refuse to type the task
// text into it — which would otherwise get consumed character-by-character
// as wrong passphrase attempts — rather than silently reporting success.
func TestStartFirstPromptRefusesStuckSSHPassphrasePrompt(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {
			"$ claude",
			"Enter passphrase for key '/home/user/.ssh/id_ed25519':",
			"Enter passphrase for key '/home/user/.ssh/id_ed25519':",
		},
	}

	err := a.StartFirstPrompt("demo:x", "do the thing", true)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("error %q does not mention the stuck prompt", err)
	}
	if tm.called("load-buffer") || tm.called("paste-buffer") {
		t.Fatalf("must not type the prompt into a stuck passphrase prompt: %v", tm.calls)
	}
}

// TestStartFirstPromptRefusesStuckTrustDialog reproduces a real spawn
// incident: back-to-back `moomux spawn` calls raced on ~/.claude.json (see
// claudehook.TrustDirectory) and one session's pre-approval got silently
// dropped, so `claude` stopped at its own "Do you trust the files in this
// folder?" dialog instead of ever reaching its chat input. That dialog is a
// Yes/No chooser, not a text field, so it looks exactly as "stable" as an
// idle agent — StartFirstPrompt must recognize it and refuse, rather than
// typing the task text into it (which does nothing) and pressing Enter
// (which dismisses the dialog and silently discards the prompt while still
// reporting success).
func TestStartFirstPromptRefusesStuckTrustDialog(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {
			"$ claude",
			"Do you trust the files in this folder?",
			"Do you trust the files in this folder?",
		},
	}

	err := a.StartFirstPrompt("demo:x", "do the thing", true)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "trust the files") {
		t.Fatalf("error %q does not mention the stuck trust dialog", err)
	}
	if tm.called("load-buffer") || tm.called("paste-buffer") {
		t.Fatalf("must not type the prompt into a stuck trust dialog: %v", tm.calls)
	}
}

// TestStartFirstPromptRefusesWhenPromptAppearsAfterTyping guards the case
// where the pane looked like an idle agent when typing started, but an
// interactive prompt (e.g. a delayed SSH auth from a slower userscript)
// shows up by the time the typed text has settled — StartFirstPrompt must
// not press Enter (which would submit another failed credential attempt)
// and must report the failure instead of silently declaring success.
func TestStartFirstPromptRefusesWhenPromptAppearsAfterTyping(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {
			"$ claude", "agent-idle", "agent-idle", // pre-type: looks ready
			"Password:", "Password:", "Password:", // post-type: actually a stuck prompt
		},
	}

	err := a.StartFirstPrompt("demo:x", "do the thing", true)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if tm.called("send-keys -t =demo:x:^ Enter") {
		t.Fatalf("must not press Enter into a stuck prompt discovered after typing: %v", tm.calls)
	}
}

// Codex enables bracketed paste during terminal setup, before its composer
// exists. A stable startup screen with that flag set must not receive text.
func TestStartFirstPromptCodexWaitsForComposer(t *testing.T) {
	for _, autoSubmit := range []bool{false, true} {
		t.Run(fmt.Sprint(autoSubmit), func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{})
			if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "codex", TmuxSession: "demo:x"}); err != nil {
				t.Fatal(err)
			}
			startup := []string{"$ codex", "Starting Codex", "Starting Codex", "Starting Codex", "Starting Codex", "Starting Codex"}
			tm.seq = map[string][]string{"capture-pane -p -t =demo:x:^": append(startup, "› Ask Codex to do anything", "› Ask Codex to do anything", "› Ask Codex to do anything")}
			if err := a.StartFirstPrompt("demo:x", "do the thing", autoSubmit); err != nil {
				t.Fatal(err)
			}
			captures := 0
			for _, call := range tm.calls {
				if call[0] == "capture-pane" {
					captures++
				}
				if call[0] == "load-buffer" && captures <= len(startup) {
					t.Fatalf("pasted into startup screen after %d captures", captures)
				}
			}
			if !tm.called("load-buffer do the thing") {
				t.Fatal("never pasted prompt")
			}
		})
	}
}

func TestStartFirstPromptCodexRefusesUnreadyPane(t *testing.T) {
	for _, screen := range []string{"Starting Codex", "", "Do you trust the files in this folder?"} {
		t.Run(screen, func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{})
			if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "codex", TmuxSession: "demo:x"}); err != nil {
				t.Fatal(err)
			}
			tm.out["capture-pane -p -t =demo:x:^"] = screen
			if err := a.StartFirstPrompt("demo:x", "do the thing", true); err == nil {
				t.Fatal("expected readiness error")
			}
			if tm.called("load-buffer") || tm.called("send-keys") {
				t.Fatalf("sent input to unready Codex: %v", tm.calls)
			}
		})
	}
}

func TestStartFirstPromptCodexRefusesHookReview(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "codex", TmuxSession: "demo:x"}); err != nil {
		t.Fatal(err)
	}
	tm.out["capture-pane -p -t =demo:x:^"] = "UserPromptSubmit hooks\n1 hook needs review before it can run\n› [!] 4 Unnamed hook"

	err := a.StartFirstPrompt("demo:x", "do the thing", true)
	if err == nil || !strings.Contains(err.Error(), "hook needs review") {
		t.Fatalf("expected hook review error, got %v", err)
	}
	if tm.called("load-buffer") || tm.called("send-keys") {
		t.Fatalf("sent prompt into Codex hook review: %v", tm.calls)
	}
}

func TestStartFirstPromptCodexRequiresPasteMode(t *testing.T) {
	for _, flagError := range []bool{false, true} {
		t.Run(fmt.Sprint(flagError), func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{})
			if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "codex", TmuxSession: "demo:x"}); err != nil {
				t.Fatal(err)
			}
			tm.out["capture-pane -p -t =demo:x:^"] = "  › Ask Codex to do anything"
			flag := "display-message -p -t =demo:x:^ #{bracket_paste_flag}"
			tm.out[flag] = "0"
			tm.failOn[flag] = flagError
			if err := a.StartFirstPrompt("demo:x", "do the thing", false); err == nil {
				t.Fatal("expected readiness error")
			}
			if tm.called("load-buffer") {
				t.Fatal("pasted without bracketed paste enabled")
			}
		})
	}
}

// Antigravity (`agy`) enables bracketed paste on startup while still signing
// in or showing its workspace trust dialog. A stable startup screen with that
// flag set must not receive the first prompt.
func TestStartFirstPromptAntigravityWaitsForComposer(t *testing.T) {
	rule := strings.Repeat("─", 40)
	ready := rule + "\n> Auto mode: edits & safe commands auto-approved\n" + rule + "\n? for shortcuts"
	for _, autoSubmit := range []bool{false, true} {
		t.Run(fmt.Sprint(autoSubmit), func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{})
			if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "antigravity", TmuxSession: "demo:x"}); err != nil {
				t.Fatal(err)
			}
			startup := []string{
				"env AGY_CLI_OSC7501=on agy --dangerously-skip-permissions",
				"Welcome to the Antigravity CLI. Signing in..",
				"Welcome to the Antigravity CLI. Signing in..",
				"Welcome to the Antigravity CLI. Signing in..",
				"Welcome to the Antigravity CLI. Signing in..",
			}
			tm.seq = map[string][]string{
				"capture-pane -p -t =demo:x:^": append(startup, ready, ready, ready),
			}
			if err := a.StartFirstPrompt("demo:x", "do the thing", autoSubmit); err != nil {
				t.Fatal(err)
			}
			captures := 0
			for _, call := range tm.calls {
				if call[0] == "capture-pane" {
					captures++
				}
				if call[0] == "load-buffer" && captures <= len(startup) {
					t.Fatalf("pasted into startup screen after %d captures", captures)
				}
			}
			if !tm.called("load-buffer do the thing") {
				t.Fatal("never pasted prompt")
			}
		})
	}
}

func TestStartFirstPromptAntigravityRefusesUnreadyPane(t *testing.T) {
	screens := []struct {
		name   string
		screen string
	}{
		{"signing in", "Welcome to the Antigravity CLI. You are currently not signed in.\nSigning in.."},
		{"empty", ""},
		{"shell failure", "zsh: command not found: agy"},
		{"trust dialog", "Accessing workspace:\n/tmp\nDo you trust the contents of this project?\n> Yes, I trust this folder\n  No, exit"},
		{"unbordered prompt", "> Yes, I trust this folder\n  No, exit"},
	}
	for _, tc := range screens {
		t.Run(tc.name, func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{})
			if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "antigravity", TmuxSession: "demo:x"}); err != nil {
				t.Fatal(err)
			}
			tm.out["capture-pane -p -t =demo:x:^"] = tc.screen
			if err := a.StartFirstPrompt("demo:x", "do the thing", true); err == nil {
				t.Fatal("expected readiness error")
			}
			if tm.called("load-buffer") || tm.called("send-keys") {
				t.Fatalf("sent input to unready Antigravity pane: %v", tm.calls)
			}
		})
	}
}

func TestStartFirstPromptAntigravityRequiresPasteMode(t *testing.T) {
	rule := strings.Repeat("─", 40)
	composer := rule + "\n>\n" + rule + "\n? for shortcuts"
	for _, flagError := range []bool{false, true} {
		t.Run(fmt.Sprint(flagError), func(t *testing.T) {
			a, _, tm := newTestApp(t, map[string]config.Project{})
			if err := a.Store.Put(session.Session{ID: "demo:x", Agent: "antigravity", TmuxSession: "demo:x"}); err != nil {
				t.Fatal(err)
			}
			tm.out["capture-pane -p -t =demo:x:^"] = composer
			flag := "display-message -p -t =demo:x:^ #{bracket_paste_flag}"
			tm.out[flag] = "0"
			tm.failOn[flag] = flagError
			if err := a.StartFirstPrompt("demo:x", "do the thing", false); err == nil {
				t.Fatal("expected readiness error")
			}
			if tm.called("load-buffer") {
				t.Fatal("pasted without bracketed paste enabled")
			}
		})
	}
}

func TestStartFirstPromptNoopOnEmptyPrompt(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	if err := a.StartFirstPrompt("demo:x", "", true); err != nil {
		t.Fatal(err)
	}
	if len(tm.calls) != 0 {
		t.Fatalf("empty prompt should be a no-op: %v", tm.calls)
	}
}

// TestStartFirstPromptSkipsEnterWhenAutoSubmitFalse guards the auto-submit
// toggle's off state: the prompt still gets typed into the pane so the user
// can review it, but Enter must never be pressed on their behalf.
func TestStartFirstPromptSkipsEnterWhenAutoSubmitFalse(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {"$ claude", "agent-idle", "agent-idle"},
	}

	if err := a.StartFirstPrompt("demo:x", "do the thing", false); err != nil {
		t.Fatal(err)
	}

	if !tm.called("load-buffer do the thing") || !tm.called("paste-buffer -p -d -t =demo:x:^") {
		t.Fatalf("did not paste the prompt: %v", tm.calls)
	}
	if tm.called("send-keys -t =demo:x:^ Enter") {
		t.Fatalf("Enter must not be pressed when autoSubmit is false: %v", tm.calls)
	}
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := runGit(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
}

func runGit(dir string, args ...string) (string, error) {
	return gitwt.ExecRunner().Run(dir, args...)
}

// TestStartFirstPromptWaitsForBracketedPasteBeforePasting guards the ordering
// that keeps a prompt from half-landing: the pane can look "stable" during an
// earlier phase of the agent's startup, and pasting then drops most of the
// text on the floor, because nothing is reading the tty yet. The agent turning
// bracketed paste on is the signal that it is, so no load-buffer/paste-buffer
// may happen while the flag is still 0.
func TestStartFirstPromptWaitsForBracketedPasteBeforePasting(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {"$ claude", "agent-idle", "agent-idle"},
		// Off while the agent is still starting up, on once its input layer
		// is installed.
		"display-message -p -t =demo:x:^ #{bracket_paste_flag}": {"0", "0", "1"},
	}

	if err := a.StartFirstPrompt("demo:x", "do the thing", true); err != nil {
		t.Fatal(err)
	}

	flagPolls := 0
	for _, c := range tm.calls {
		joined := strings.Join(c, " ")
		if joined == "display-message -p -t =demo:x:^ #{bracket_paste_flag}" {
			flagPolls++
		}
		if strings.HasPrefix(joined, "load-buffer") && flagPolls < 3 {
			t.Fatalf("pasted after only %d bracketed-paste polls, before the pane was accepting input: %v", flagPolls, tm.calls)
		}
	}
	if flagPolls == 0 {
		t.Fatalf("never checked whether the pane was accepting a paste: %v", tm.calls)
	}
}

// TestStartFirstPromptRetriesBracketedPasteErrorInsteadOfPastingEarly guards
// against treating a transient tmux error (e.g. right after window creation,
// before the pane is fully up) the same as "bracketed paste is on": it must
// keep polling, not paste into a pane whose input layer isn't ready.
func TestStartFirstPromptRetriesBracketedPasteErrorInsteadOfPastingEarly(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{})
	tm.seq = map[string][]string{
		"capture-pane -p -t =demo:x:^": {"$ claude", "agent-idle", "agent-idle"},
	}
	tm.failFirstN["display-message -p -t =demo:x:^ #{bracket_paste_flag}"] = 2
	tm.out["display-message -p -t =demo:x:^ #{bracket_paste_flag}"] = "1"

	if err := a.StartFirstPrompt("demo:x", "do the thing", false); err != nil {
		t.Fatal(err)
	}

	flagPolls := 0
	for _, c := range tm.calls {
		joined := strings.Join(c, " ")
		if joined == "display-message -p -t =demo:x:^ #{bracket_paste_flag}" {
			flagPolls++
		}
		if strings.HasPrefix(joined, "load-buffer") && flagPolls < 3 {
			t.Fatalf("pasted after only %d bracketed-paste polls (2 of which errored), before the pane was confirmed ready: %v", flagPolls, tm.calls)
		}
	}
	if flagPolls < 3 {
		t.Fatalf("want at least 3 polls (2 errors + 1 success), got %d: %v", flagPolls, tm.calls)
	}
}

// TestFirstPromptComposition covers the rules that used to live in
// internal/tui, where every other front end had to replay them by hand — and
// `moomux spawn` already didn't. The thinking level is applied exactly once:
// as a magic-word prefix for an agent with no launch-time flag for it, and
// not at all for one that got a real flag on its launch command.
func TestFirstPromptComposition(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{})
	for _, tc := range []struct {
		name string
		req  session.CreateRequest
		want string
	}{
		{"no prompt means nothing is typed",
			session.CreateRequest{Agent: "claude", Thinking: "max", Ticket: "https://t/1"},
			""},
		{"plain prompt passes through",
			session.CreateRequest{Agent: "claude", Prompt: "do it"},
			"do it"},
		{"default thinking adds nothing",
			session.CreateRequest{Agent: "claude", Prompt: "do it", Thinking: "default"},
			"do it"},
		{"opencode gets the magic word, having no flag for it",
			session.CreateRequest{Agent: "opencode", Prompt: "do it", Thinking: "think hard"},
			"think hard: do it"},
		{"claude does not: it got --effort on its launch command",
			session.CreateRequest{Agent: "claude", Prompt: "do it", Thinking: "max"},
			"do it"},
		{"codex does not: it got -c model_reasoning_effort on its launch command",
			session.CreateRequest{Agent: "codex", Prompt: "do it", Thinking: "high"},
			"do it"},
		{"ticket and PR are appended as context",
			session.CreateRequest{Agent: "claude", Prompt: "do it", Ticket: "https://t/1", PR: "https://p/2"},
			"do it\n\nTicket: https://t/1\nPR: https://p/2"},
		{"either one alone",
			session.CreateRequest{Agent: "claude", Prompt: "do it", PR: "https://p/2"},
			"do it\n\nPR: https://p/2"},
		{"prefix and context together",
			session.CreateRequest{Agent: "opencode", Prompt: "do it", Thinking: "think", Ticket: "https://t/1"},
			"think: do it\n\nTicket: https://t/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.FirstPrompt(tc.req); got != tc.want {
				t.Errorf("FirstPrompt = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCreateSessionRunsTheWholeTransaction: one call brings up the session,
// attaches the PR tag, stores the composed first prompt, and types it into
// the pane. Front ends used to make these six calls in order themselves.
func TestCreateSessionRunsTheWholeTransaction(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{
		"demo": {Repo: t.TempDir(), BaseBranch: "main"},
	})
	// Deterministic from the session id, so it can be predicted before the
	// session that will carry it exists.
	tmuxName := TmuxSessionName(session.MakeID("demo", "feat"), "feat")
	tm.seq = map[string][]string{
		"capture-pane -p -t =" + tmuxName + ":^": {"$ claude", "agent-idle", "agent-idle"},
	}

	s, hint, err := a.CreateSession(session.CreateRequest{
		Project: "demo", Name: "feat", Agent: "claude",
		Ticket: "https://t/1", PR: "https://p/2",
		Thinking: "max", Prompt: "do it", AutoSubmit: true,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v (hint %q)", err, hint)
	}

	// claude's level went onto its launch command as --effort, so the
	// prompt carries none.
	want := "do it\n\nTicket: https://t/1\nPR: https://p/2"
	if s.PR != "https://p/2" || s.Ticket != "https://t/1" {
		t.Errorf("tags not attached: %+v", s)
	}
	if s.Prompt != want {
		t.Errorf("stored prompt = %q, want %q", s.Prompt, want)
	}
	if !tm.called("load-buffer " + want) {
		t.Errorf("composed prompt was not typed into the pane: %v", tm.calls)
	}
}

// TestCreateSessionDegradesToHint: once the worktree and tmux pane exist the
// session is real, so a follow-up step that fails must come back as a hint
// on a successful create, never as an error that discards it. Reported as a
// failure, a front end would show nothing — while the session, its worktree
// and its branch all sat there.
func TestCreateSessionDegradesToHint(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{
		"demo": {Repo: t.TempDir(), BaseBranch: "main"},
	})
	// A pane that reads as ready immediately (a constant value is stable
	// from the first poll), but whose paste fails — so the failure is
	// StartFirstPrompt's, deterministically, with no readiness timing in
	// the way.
	tmuxName := TmuxSessionName(session.MakeID("demo", "feat"), "feat")
	tm.out["capture-pane -p -t ="+tmuxName+":^"] = "agent-idle"
	tm.failOn["paste-buffer -p -d -t ="+tmuxName+":^"] = true

	s, hint, err := a.CreateSession(session.CreateRequest{
		Project: "demo", Name: "feat", Agent: "claude", Prompt: "do it",
	})
	if err != nil {
		t.Fatalf("a first-prompt failure must not fail the create: %v", err)
	}
	if s.ID == "" {
		t.Fatal("no session returned; the worktree and tmux pane exist regardless")
	}
	if !strings.Contains(hint, "first prompt") {
		t.Errorf("hint = %q, want it to mention the prompt that didn't land", hint)
	}
}

// TestSuggestedProjectAnswersForThisMachine: the add-project prefill has to
// name a path the core can actually clone and run agents in. It used to be
// computed by the front end, which over the socket is the wrong machine
// entirely.
func TestSuggestedProjectAnswersForThisMachine(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{})

	dir := t.TempDir()
	t.Chdir(dir)
	name, repo := a.SuggestedProject()
	// macOS hands out /var/... symlinked temp dirs; Getwd resolves them.
	if want := filepath.Base(repo); name != want || repo == "" {
		t.Errorf("SuggestedProject() = (%q, %q), want the cwd and its base name", name, repo)
	}
	if !strings.HasSuffix(repo, filepath.Base(dir)) {
		t.Errorf("repo = %q, want the process's own cwd (%q)", repo, dir)
	}

	// "/" is not a repo anyone means to add, so it prefills nothing rather
	// than offering a path that would surprise.
	t.Chdir("/")
	if name, repo := a.SuggestedProject(); name != "" || repo != "" {
		t.Errorf("SuggestedProject() at / = (%q, %q), want empty", name, repo)
	}
}

// TestFirstPromptUsesResolvedAgent: an empty Agent means "the last agent
// used", which createSession resolves before building the launch command.
// Composing the prompt off the *unresolved* name applied the thinking level
// both ways for a codex-default project asked for with no explicit agent —
// the launch flag and the magic-word prefix — which is exactly what
// FirstPrompt promises never to do.
func TestFirstPromptUsesResolvedAgent(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{
		"demo": {Repo: t.TempDir(), BaseBranch: "main"},
	})
	if err := a.rememberAgent("codex"); err != nil {
		t.Fatal(err)
	}
	tmuxName := TmuxSessionName(session.MakeID("demo", "feat"), "feat")
	tm.out["capture-pane -p -t ="+tmuxName+":^"] = "› Ask Codex to do anything"

	s, _, err := a.CreateSession(session.CreateRequest{
		Project: "demo", Name: "feat", // no Agent: use the last one
		Thinking: "high", Prompt: "do it",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.AgentName() != "codex" {
		t.Fatalf("setup: session agent = %q, want the last-used codex", s.AgentName())
	}
	if s.Prompt != "do it" {
		t.Errorf("stored prompt = %q, want no magic-word prefix — codex got the real flag", s.Prompt)
	}
	if !tm.called("load-buffer do it") {
		t.Errorf("typed prompt was not the composed one: %v", tm.calls)
	}
}

// TestCreateSessionReportNamesTheFailedStep: `moomux spawn` exits non-zero
// when the first prompt never lands, which it can only know if the create
// says which step degraded rather than flattening everything into one
// display string.
func TestCreateSessionReportNamesTheFailedStep(t *testing.T) {
	a, _, tm := newTestApp(t, map[string]config.Project{
		"demo": {Repo: t.TempDir(), BaseBranch: "main"},
	})
	tmuxName := TmuxSessionName(session.MakeID("demo", "feat"), "feat")
	tm.out["capture-pane -p -t ="+tmuxName+":^"] = "agent-idle"
	tm.failOn["paste-buffer -p -d -t ="+tmuxName+":^"] = true

	_, report, err := a.CreateSessionReport(session.CreateRequest{
		Project: "demo", Name: "feat", Agent: "claude", Prompt: "do it",
	})
	if err != nil {
		t.Fatalf("the create itself must still succeed: %v", err)
	}
	if report.PromptErr == nil {
		t.Error("PromptErr not set; spawn would exit 0 with an agent that has no task")
	}
	if !strings.Contains(report.Hint, "first prompt") {
		t.Errorf("Hint = %q, want it to mention the prompt too", report.Hint)
	}
}

// fakeGHRunner stands in for the gh CLI, recording the directory and args of
// each call — a branch-scoped `gh pr view` only resolves the right PR when it
// runs inside the session's worktree.
type fakeGHRunner struct {
	out string
	err error
	// during, when set, runs inside each call: a change another process
	// makes while gh is still answering.
	during func()
	dirs   []string
	args   [][]string
}

func (f *fakeGHRunner) Run(dir string, args ...string) (string, error) {
	f.dirs = append(f.dirs, dir)
	f.args = append(f.args, args)
	if f.during != nil {
		f.during()
	}
	if f.err != nil {
		return "", f.err
	}
	return f.out, nil
}

func ghJSON(url, body string) string { return ghJSONState(url, body, "OPEN") }

func ghJSONState(url, body, state string) string {
	return `{"url":"` + url + `","title":"Fix the thing","body":"` + body + `","state":"` + state + `","mergeable":"MERGEABLE","statusCheckRollup":[]}`
}

// TestPRStatusBranchAdoptsOnlyOpenPRs: `gh pr view` matches a branch name
// against closed and merged PRs too, so reusing a branch name resolves
// whatever shipped under it last time. That must not get adopted; a PR
// tagged by URL still reports its merged/closed state.
func TestPRStatusBranchAdoptsOnlyOpenPRs(t *testing.T) {
	const prURL = "https://github.com/example/repo/pull/3"
	cases := []struct {
		name      string
		tagged    bool
		state     string
		wantOK    bool
		wantStore string
	}{
		{name: "branch form, merged PR is not adopted", state: "MERGED"},
		{name: "branch form, closed PR is not adopted", state: "CLOSED"},
		{name: "branch form, open PR is adopted", state: "OPEN", wantOK: true, wantStore: prURL},
		{name: "tagged PR still reports merged", tagged: true, state: "MERGED", wantOK: true, wantStore: prURL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newTestApp(t, gitProject("/repo"))
			a.PR = &prstatus.Client{Runner: &fakeGHRunner{out: ghJSONState(prURL, "no ticket", tc.state)}}
			s := session.Session{ID: "demo:a", Name: "a", Project: "demo", WorktreePath: "/wt/a"}
			if tc.tagged {
				s.PR = prURL
			}
			if err := a.Store.Put(s); err != nil {
				t.Fatal(err)
			}

			info, ok := a.PRStatus(s.ID)
			if ok != tc.wantOK {
				t.Fatalf("PRStatus() = (%+v, %v), want ok=%v", info, ok, tc.wantOK)
			}
			if ok && info.State != tc.state {
				t.Errorf("PRStatus() state = %q, want %q", info.State, tc.state)
			}
			if got, _ := a.Store.Get(s.ID); got.PR != tc.wantStore {
				t.Errorf("session PR = %q, want %q", got.PR, tc.wantStore)
			}
		})
	}
}

// TestPRStatusDiscoversUntaggedSession covers the auto-tagging path: a
// session nobody ran `moomux tag` on picks up the PR open for its branch,
// plus a ticket link in that PR, and records both.
func TestPRStatusDiscoversUntaggedSession(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	gh := &fakeGHRunner{out: ghJSON("https://github.com/example/repo/pull/7", "closes https://linear.app/acme/issue/ENG-412")}
	a.PR = &prstatus.Client{Runner: gh}
	s := session.Session{ID: "demo:a", Name: "a", Project: "demo", WorktreePath: "/wt/a"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}

	info, ok := a.PRStatus(s.ID)
	if !ok || info.State != "OPEN" {
		t.Fatalf("PRStatus() = (%+v, %v), want an OPEN status", info, ok)
	}
	got, _ := a.Store.Get(s.ID)
	if got.PR != "https://github.com/example/repo/pull/7" {
		t.Errorf("session PR = %q, want the discovered URL", got.PR)
	}
	if got.Ticket != "https://linear.app/acme/issue/ENG-412" {
		t.Errorf("session ticket = %q, want the link from the PR body", got.Ticket)
	}
	// The review-thread lookup that follows is URL-scoped, so only the
	// first call — `gh pr view` — has to land in the worktree.
	if len(gh.dirs) == 0 || gh.dirs[0] != s.WorktreePath {
		t.Errorf("gh ran in %v, want the first call in %q", gh.dirs, s.WorktreePath)
	}
}

// TestPRStatusFillsTicketOnTaggedSession: a session whose PR was already
// attached still picks up a ticket it doesn't have — that lookup returns the
// PR's title and body either way, so it costs nothing extra.
func TestPRStatusFillsTicketOnTaggedSession(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	const prURL = "https://github.com/example/repo/pull/7"
	gh := &fakeGHRunner{out: ghJSON(prURL, "ticket: https://app.asana.com/0/123/456")}
	a.PR = &prstatus.Client{Runner: gh}
	s := session.Session{ID: "demo:a", Name: "a", Project: "demo", WorktreePath: "/wt/a", PR: prURL}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}

	if _, ok := a.PRStatus(s.ID); !ok {
		t.Fatal("PRStatus() = not ok, want a status for the tagged PR")
	}
	if got, _ := a.Store.Get(s.ID); got.Ticket != "https://app.asana.com/0/123/456" {
		t.Errorf("session ticket = %q, want the asana link from the PR body", got.Ticket)
	}
	// A tagged session looks its PR up by URL, so the call needs no dir —
	// and must not depend on a worktree that may since have gone away.
	if len(gh.dirs) == 0 || gh.dirs[0] != "" {
		t.Errorf("gh ran in %v, want the lookup to use no working directory", gh.dirs)
	}
}

// TestPRStatusKeepsExistingTicket: a ticket someone attached by hand outranks
// whatever the PR body happens to link.
func TestPRStatusKeepsExistingTicket(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	const prURL = "https://github.com/example/repo/pull/7"
	a.PR = &prstatus.Client{Runner: &fakeGHRunner{out: ghJSON(prURL, "closes https://linear.app/acme/issue/ENG-412")}}
	s := session.Session{ID: "demo:a", Name: "a", Project: "demo", WorktreePath: "/wt/a", PR: prURL, Ticket: "https://app.asana.com/0/1/2"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}

	if _, ok := a.PRStatus(s.ID); !ok {
		t.Fatal("PRStatus() = not ok, want a status for the tagged PR")
	}
	if got, _ := a.Store.Get(s.ID); got.Ticket != s.Ticket {
		t.Errorf("session ticket = %q, want it left at the hand-set %q", got.Ticket, s.Ticket)
	}
}

// TestPRStatusDoesNotClobberTagsSetDuringLookup: a ticket attached while gh
// is still answering must survive; PRStatus used to write back the copy it
// read before the call.
func TestPRStatusDoesNotClobberTagsSetDuringLookup(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	const prURL = "https://github.com/example/repo/pull/7"
	gh := &fakeGHRunner{out: ghJSON(prURL, "closes https://linear.app/acme/issue/ENG-412")}
	a.PR = &prstatus.Client{Runner: gh}
	s := session.Session{ID: "demo:a", Name: "a", Project: "demo", WorktreePath: "/wt/a", PR: prURL}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	gh.during = func() {
		if _, err := a.SetSessionTags(s.ID, "https://app.asana.com/0/1/2", prURL); err != nil {
			t.Error(err)
		}
	}
	if _, ok := a.PRStatus(s.ID); !ok {
		t.Fatal("PRStatus() = not ok")
	}
	if got, _ := a.Store.Get(s.ID); got.Ticket != "https://app.asana.com/0/1/2" {
		t.Errorf("ticket = %q, want the one set during the lookup", got.Ticket)
	}
}

// TestPRStatusNoPRForBranch: gh failing (no PR, not a GitHub repo, gh logged
// out) leaves the session untagged rather than recording anything.
func TestPRStatusNoPRForBranch(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	a.PR = &prstatus.Client{Runner: &fakeGHRunner{err: errors.New("no pull requests found for branch")}}
	s := session.Session{ID: "demo:a", Name: "a", Project: "demo", WorktreePath: "/wt/a"}
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.PRStatus(s.ID); ok {
		t.Fatal("PRStatus() = ok, want not ok when the branch has no PR")
	}
	if got, _ := a.Store.Get(s.ID); got.PR != "" {
		t.Errorf("session PR = %q, want it left empty", got.PR)
	}
}

func TestSetFolderCollapsedRejectsUnknownFolder(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))

	if err := a.SetFolderCollapsed("nope", true); err == nil {
		t.Fatal("expected an error collapsing a folder that does not exist")
	}
	// Writing a zero-value FolderMeta for it would conjure the folder into
	// existence, at an Order no creation path ever assigns.
	if _, exists := a.Cfg.Folders["nope"]; exists {
		t.Fatal("collapsing an unknown folder created it")
	}
}

// The folder mutators mutate a.Cfg, which every front end reads through
// ConfigSnapshot from other goroutines, so they must hold cfgMu for writing
// like every other config mutator (see MoveProject/SetTheme). Run with -race.
func TestFolderMutatorsHoldCfgLock(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	_ = a.Store.Put(session.Session{ID: "demo:a", Project: "demo", Name: "a"})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = a.ConfigSnapshot()
			_ = a.Projects()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			name := fmt.Sprintf("f%d", i)
			if err := a.CreateFolder(name); err != nil {
				t.Errorf("CreateFolder: %v", err)
				return
			}
			if err := a.SetFolderCollapsed(name, true); err != nil {
				t.Errorf("SetFolderCollapsed: %v", err)
				return
			}
			if err := a.RenameFolder(name, name+"x"); err != nil {
				t.Errorf("RenameFolder: %v", err)
				return
			}
			if err := a.DeleteFolder(name + "x"); err != nil {
				t.Errorf("DeleteFolder: %v", err)
				return
			}
			if _, err := a.SetSessionFolder("demo:a", name); err != nil {
				t.Errorf("SetSessionFolder: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestAntigravityAgentSupport(t *testing.T) {
	t.Run("CreateSession Normalizes Agy Alias", func(t *testing.T) {
		a, git, tm := newTestApp(t, gitProject("/repo"))
		tn := TmuxSessionName("demo:feat", "feat")
		tm.out["list-panes -t ="+tn+":^ -F #{pane_id}"] = "%0\n"
		noBranch(git, "feat")

		s, _, err := a.createSession("demo", "feat", "agy", "", "", true, boolPtr(true), "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if s.Agent != "antigravity" {
			t.Fatalf("session.Agent = %q, want antigravity", s.Agent)
		}
		if s.AgentName() != "antigravity" {
			t.Fatalf("session.AgentName() = %q, want antigravity", s.AgentName())
		}
		wantCmd := "env AGY_CLI_OSC7501=on agy --dangerously-skip-permissions"
		found := false
		for _, c := range tm.calls {
			if slices.Contains(c, wantCmd) {
				found = true
			}
		}
		if !found {
			t.Fatalf("no send-keys with %q; calls = %v", wantCmd, tm.calls)
		}
	})

	t.Run("SetSessionAgent Normalizes Agy", func(t *testing.T) {
		a, _, _ := newTestApp(t, gitProject("/repo"))
		s := session.Session{ID: "demo:x", Project: "demo", Name: "x", Agent: "claude"}
		_ = a.Store.Put(s)

		updated, err := a.SetSessionAgent("demo:x", "agy", true)
		if err != nil {
			t.Fatal(err)
		}
		if updated.Agent != "antigravity" {
			t.Fatalf("updated.Agent = %q, want antigravity", updated.Agent)
		}
	})

	t.Run("BuildAgentCmd passes model and effort together", func(t *testing.T) {
		cmd := buildAgentCmd("antigravity", false, "gemini-4-neon", "xhigh", "")
		want := `env AGY_CLI_OSC7501=on agy --model gemini-4-neon --effort xhigh`
		if cmd != want {
			t.Fatalf("buildAgentCmd = %q, want %q", cmd, want)
		}

		cmd = buildAgentCmd("antigravity", true, "default", "high", "")
		want = "env AGY_CLI_OSC7501=on agy --dangerously-skip-permissions --effort high"
		if cmd != want {
			t.Fatalf("buildAgentCmd = %q, want %q", cmd, want)
		}
	})

	t.Run("StuckPromptMarker detects Antigravity workspace trust dialog", func(t *testing.T) {
		if got := stuckPromptMarker("Trust this folder?\nYes, I trust this folder"); got != "trust this folder?" {
			t.Fatalf("stuckPromptMarker = %q, want %q", got, "trust this folder?")
		}
	})
}

// TestModelFlagQuotesForTheShell pins that a user-supplied model name can't
// reach the shell unquoted. buildAgentCmd's output is run by a shell in the
// tmux pane, and model comes from `moomux spawn -model` or a project's
// `model =` — so metacharacters must be neutralized, not just spaces.
func TestModelFlagQuotesForTheShell(t *testing.T) {
	for _, tc := range []struct{ model, want string }{
		// Plain names stay bare, exactly as they always were.
		{"sonnet", "--model sonnet"},
		{"gpt-5.6-sol", "--model gpt-5.6-sol"},
		{"", ""},
		{"default", ""},
		// A space alone was already handled; these are the ones %q got wrong.
		{"Gemini 3.8 Flash (High)", `--model 'Gemini 3.8 Flash (High)'`},
		// Parens with no space: %q left these bare and the pane died on a
		// shell syntax error.
		{"foo(bar)", `--model 'foo(bar)'`},
		// $ and backticks expanded inside %q's double quotes.
		{"a $HOME b", `--model 'a $HOME b'`},
		{"a `id` b", "--model 'a `id` b'"},
		{"a'b", `--model 'a'\''b'`},
	} {
		if got := modelFlag(tc.model); got != tc.want {
			t.Errorf("modelFlag(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
	// The same guard covers the reasoning-effort flags, whose values are
	// free text from `moomux spawn -thinking` and a project's config.
	for _, tc := range []struct{ agent, thinking, want string }{
		{"antigravity", "high", "--effort high"},
		{"antigravity", "high; rm -rf /", `--effort 'high; rm -rf /'`},
		{"claude", "xhigh", "--effort xhigh"},
		{"claude", "max; id", `--effort 'max; id'`},
		// codex keeps TOML quotes around the value for its own -c parser,
		// and the whole token is shell-quoted so `id` and $HOME stay literal
		// — %q alone left both live in the pane's shell.
		{"codex", "high", `-c 'model_reasoning_effort="high"'`},
		{"codex", "a `id` $HOME b", "-c 'model_reasoning_effort=\"a `id` $HOME b\"'"},
		{"codex", "it's", `-c 'model_reasoning_effort="it'\''s"'`},
	} {
		if got := reasoningEffortFlag(tc.agent, tc.thinking); got != tc.want {
			t.Errorf("reasoningEffortFlag(%q, %q) = %q, want %q", tc.agent, tc.thinking, got, tc.want)
		}
	}
}

// TestAgentOptionsWithoutAgentUsage pins that there is no built-in model or
// thinking list: with no agent-usage data, claude, codex and antigravity offer
// only "default" for both.
func TestAgentOptionsWithoutAgentUsage(t *testing.T) {
	a := &App{ModelsPath: filepath.Join(t.TempDir(), "missing.json")}
	for _, o := range a.AgentOptions() {
		if o.Name != "claude" && o.Name != "codex" && o.Name != "antigravity" {
			continue
		}
		if !slices.Equal(o.Models, []string{"default"}) || !slices.Equal(o.Thinking, []string{"default"}) {
			t.Errorf("%s: Models = %v, Thinking = %v, want [default] for both", o.Name, o.Models, o.Thinking)
		}
	}
}

// TestAgentOptionsThinkingPerModel pins that each model gets its own levels,
// and that model "default" offers every level, still lowest first.
func TestAgentOptionsThinkingPerModel(t *testing.T) {
	p := filepath.Join(t.TempDir(), "models.json")
	body := `{"schema":1,"agents":[
	  {"agent":"codex","models":[
	    {"id":"a","thinkingLevels":["low","high"]},
	    {"id":"b","thinkingLevels":["minimal","low","medium","high"]},
	    {"id":"c"}]},
	  {"agent":"antigravity","models":[
	    {"id":"gemini-4-neon","name":"Gemini Neon","thinkingLevels":["low","medium","high","xhigh"]},
	    {"id":"gemini-4-carbon","name":"Gemini Carbon","thinkingLevels":["low","medium","high"]},
	    {"id":"gemini-pro-orchestrator-neon","name":"Orchestrator (Neon)"}]}]}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{ModelsPath: p}
	opts := a.AgentOptions()
	i := slices.IndexFunc(opts, func(o config.AgentOption) bool { return o.Name == "codex" })
	o := opts[i]
	if want := []string{"default", "a", "b", "c"}; !slices.Equal(o.Models, want) {
		t.Errorf("codex Models = %v, want %v", o.Models, want)
	}
	if want := []string{"default", "minimal", "low", "medium", "high"}; !slices.Equal(o.Thinking, want) {
		t.Errorf("codex Thinking = %v, want %v", o.Thinking, want)
	}
	if got := o.ModelThinking["a"]; !slices.Equal(got, []string{"default", "low", "high"}) {
		t.Errorf("codex ModelThinking[a] = %v", got)
	}
	if got := o.ModelThinking["c"]; !slices.Equal(got, []string{"default"}) {
		t.Errorf("codex ModelThinking[c] = %v, want [default]", got)
	}

	j := slices.IndexFunc(opts, func(o config.AgentOption) bool { return o.Name == "antigravity" })
	ag := opts[j]
	if want := []string{"default", "gemini-4-neon", "gemini-4-carbon", "gemini-pro-orchestrator-neon"}; !slices.Equal(ag.Models, want) {
		t.Errorf("antigravity Models = %v, want %v", ag.Models, want)
	}
	if want := []string{"default", "low", "medium", "high", "xhigh"}; !slices.Equal(ag.Thinking, want) {
		t.Errorf("antigravity Thinking = %v, want %v", ag.Thinking, want)
	}
	if got := ag.ModelNames["gemini-4-neon"]; got != "Gemini Neon" {
		t.Errorf("antigravity ModelNames[gemini-4-neon] = %q, want %q", got, "Gemini Neon")
	}
	if got := ag.ModelThinking["gemini-4-carbon"]; !slices.Equal(got, []string{"default", "low", "medium", "high"}) {
		t.Errorf("antigravity ModelThinking[gemini-4-carbon] = %v", got)
	}
	if got := ag.ModelThinking["gemini-pro-orchestrator-neon"]; !slices.Equal(got, []string{"default"}) {
		t.Errorf("antigravity ModelThinking[gemini-pro-orchestrator-neon] = %v, want [default]", got)
	}
}

func TestSetAgentExcludedPersistsAndKeepsOneVisible(t *testing.T) {
	a, _, _ := newTestApp(t, nil)
	last := agentOptionsTable[len(agentOptionsTable)-1].Name
	for _, option := range agentOptionsTable[:len(agentOptionsTable)-1] {
		if err := a.SetAgentExcluded(option.Name, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.SetAgentExcluded(last, true); err == nil {
		t.Fatal("hid the last visible agent")
	}
	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, option := range agentOptionsTable {
		if loaded.AgentExcluded(option.Name) != (option.Name != last) {
			t.Fatalf("unexpected saved exclusions: %v", loaded.ExcludedAgents)
		}
	}
	if live := a.ConfigSnapshot(); live.AgentExcluded(last) {
		t.Fatal("rejected exclusion changed the live config")
	}
	first := agentOptionsTable[0].Name
	if err := a.SetAgentExcluded(first, false); err != nil {
		t.Fatal(err)
	}
	loaded, err = config.Load(a.CfgPath)
	if err != nil || loaded.AgentExcluded(first) {
		t.Fatalf("showing %s was not persisted: %v, %v", first, loaded, err)
	}
}

// TestSetModelExcludedPersists pins that hiding a model is saved to
// config.toml, and that showing it again removes the agent's entry.
func TestSetModelExcludedPersists(t *testing.T) {
	a, _, _ := newTestApp(t, map[string]config.Project{})
	if err := a.SetModelExcluded("claude", "claude-haiku-5-5", true); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(a.CfgPath)
	if err != nil || !loaded.ModelExcluded("claude", "claude-haiku-5-5") {
		t.Fatalf("exclusion not persisted: %v (err %v)", loaded.ExcludedModels, err)
	}
	if err := a.SetModelExcluded("claude", "claude-haiku-5-5", false); err != nil {
		t.Fatal(err)
	}
	if loaded, err := config.Load(a.CfgPath); err != nil || len(loaded.ExcludedModels) != 0 {
		t.Fatalf("ExcludedModels = %v after showing it again (err %v)", loaded.ExcludedModels, err)
	}
}

func TestDisplayedStateOverridesStoredActivity(t *testing.T) {
	for _, agent := range []string{"codex", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			a, _, tm := newTestApp(t, gitProject("/repo"))
			s := session.Session{ID: "demo:a", Project: "demo", Name: "a", Agent: agent, WorktreePath: "/wt/a", TmuxSession: "moomux-a"}
			if err := a.Store.Put(s); err != nil {
				t.Fatal(err)
			}
			for _, state := range []watcher.State{watcher.Working, watcher.NeedsInput, watcher.Done} {
				tm.out["list-panes -a -F #{session_name}\t#{pane_pipe_pid}\t#{?pane_pipe,#{@moomux_codex_state},}\t#{pane_current_command}"] = "moomux-a\t99\t99:" + state.String() + ":codex\tcodex\nmoomux-a\t\t\tzsh\n"
				snap := sessionview.Once(a, "", map[string]watcher.State{s.WorktreePath: watcher.NeedsInput})
				if got := snap.Views[s.ID].State; got != state {
					t.Fatalf("screen reports %v with a pending approval hook: got %v", state, got)
				}
			}
		})
	}
}

func TestUpdateProjectRepoChangeBlockedWithSessions(t *testing.T) {
	// Real repos, so IsRepo passes and only the sessions check can refuse.
	oldRepo, newRepo := t.TempDir(), t.TempDir()
	for _, dir := range []string{oldRepo, newRepo} {
		if err := gitwt.Init(dir, "main"); err != nil {
			t.Fatal(err)
		}
	}
	a, _, _ := newTestApp(t, gitProject(oldRepo))
	_ = a.Store.Put(session.Session{ID: "demo:feat", Project: "demo", Name: "feat", Branch: "b", WorktreePath: "/wt/feat"})

	p := a.Cfg.Projects["demo"]
	p.Repo = newRepo
	err := a.UpdateProject("demo", p)
	if err == nil || !strings.Contains(err.Error(), "has sessions") {
		t.Fatalf("err = %v: changing Repo while the project has sessions must fail (delete would run branch -D in the new repo)", err)
	}
	if got := a.Cfg.Projects["demo"].Repo; got != oldRepo {
		t.Fatalf("Repo = %q after rejected update", got)
	}
}

func TestAddProjectRejectsUnsafeNames(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	for _, name := range []string{".trash", "..", ".hidden", "a b", "a/b", `a\b`, "-x", ""} {
		if err := a.AddPlainProject(name, config.Project{Repo: t.TempDir()}); err == nil {
			t.Errorf("project name %q accepted", name)
		}
	}
	if err := a.AddPlainProject("ok.name_1-x", config.Project{Repo: t.TempDir()}); err != nil {
		t.Fatalf("valid name rejected: %v", err)
	}
}

// A project another moomux process added after this App loaded its config
// must be caught by the duplicate check, not silently overwritten.
func TestAddProjectSeesProjectAddedByAnotherProcess(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	other := &config.Config{Projects: map[string]config.Project{
		"demo": {Kind: "git", Repo: "/repo", BaseBranch: "main"},
		"late": {Kind: "git", Repo: "/theirs", BaseBranch: "main"},
	}}
	if err := config.Save(a.CfgPath, other); err != nil {
		t.Fatal(err)
	}
	if err := a.AddPlainProject("late", config.Project{Repo: t.TempDir()}); err == nil {
		t.Fatal("duplicate of a project added by another process was accepted")
	}
	loaded, err := config.Load(a.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Projects["late"].Repo != "/theirs" {
		t.Fatalf("other process's project overwritten: %+v", loaded.Projects["late"])
	}
}

// Single-field session writes must apply to the freshly reloaded record. a's
// in-memory store is stale here: another process set Protected and tags.
func TestSessionFieldWritesDoNotRevertOtherProcessesChanges(t *testing.T) {
	a, _, _ := newTestApp(t, gitProject("/repo"))
	if err := a.Store.Put(session.Session{ID: "demo:x", Project: "demo", Name: "x"}); err != nil {
		t.Fatal(err)
	}
	other := &session.Store{Path: a.Store.Path}
	if err := other.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Update("demo:x", func(s *session.Session) { s.Protected = true; s.PR = "https://example.test/pr/1" }); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSessionPrompt("demo:x", "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSessionTags("demo:x", "T-1", "https://example.test/pr/1"); err != nil {
		t.Fatal(err)
	}
	if err := other.Reload(); err != nil {
		t.Fatal(err)
	}
	got, _ := other.Get("demo:x")
	if !got.Protected || got.Prompt != "hello" || got.Ticket != "T-1" {
		t.Fatalf("session = %+v, want Protected kept, prompt and ticket set", got)
	}
}

func TestOpenCodeModelsRunsInSelectedRepo(t *testing.T) {
	repo := t.TempDir()
	bin := t.TempDir()
	a, _, _ := newTestApp(t, map[string]config.Project{"plain": {Repo: repo}})
	if err := os.WriteFile(filepath.Join(repo, "catalog"), []byte("provider/z\nprovider/a/nested model\nprovider/z\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 1.8; exit; fi\n[ \"$#\" = 1 ] && [ \"$1\" = models ] && cat catalog\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	got, err := a.OpenCodeOptions("plain")
	if err != nil || !slices.Equal(got.Models, []string{"provider/a/nested model", "provider/z"}) {
		t.Fatalf("models = %v, %v", got, err)
	}
	if _, err := a.OpenCodeOptions("missing"); err == nil {
		t.Fatal("expected missing project error")
	}
}

func TestOpenCodeModelCatalog(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	const shim = `#!/bin/sh
case "$1" in
--version) echo 'opencode v2.4.2';;
service) echo false;;
models) cat model-ids;;
api)
  case "$3" in
    /api/model\?*) cat model-data;;
    *) exit 1;;
  esac;;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	project := func(name, ids, data string) config.Project {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for file, text := range map[string]string{"model-ids": ids, "model-data": data} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return config.Project{Repo: dir, Kind: "plain"}
	}
	alpha := project("alpha", "p/shared\np/z\np/disabled\n",
		`{"data":[{"providerID":"p","id":"shared","enabled":true},{"providerID":"p","id":"z","enabled":true},{"providerID":"p","id":"disabled","enabled":false}]}`)
	beta := project("beta", "p/a\np/shared\n",
		`{"data":[{"providerID":"p","id":"a","enabled":true},{"providerID":"p","id":"shared","enabled":true}]}`)
	empty := project("empty", "", `{"data":[]}`)
	broken := project("broken", "", `{"error":"no model list"}`)
	missing := config.Project{Repo: filepath.Join(root, "missing")}

	for _, tc := range []struct {
		name     string
		projects map[string]config.Project
		status   config.OpenCodeCatalogStatus
		models   []string
	}{
		{"union", map[string]config.Project{"alpha": alpha, "beta": beta}, config.OpenCodeCatalogComplete, []string{"p/a", "p/shared", "p/z"}},
		{"partial", map[string]config.Project{"alpha": alpha, "beta": beta, "broken": broken, "missing": missing}, config.OpenCodeCatalogPartial, []string{"p/a", "p/shared", "p/z"}},
		{"partial empty", map[string]config.Project{"empty": empty, "broken": broken}, config.OpenCodeCatalogPartial, nil},
		{"unavailable", map[string]config.Project{"broken": broken, "missing": missing}, config.OpenCodeCatalogUnavailable, nil},
		{"empty", map[string]config.Project{"empty": empty}, config.OpenCodeCatalogComplete, nil},
		{"no projects", nil, config.OpenCodeCatalogComplete, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newTestApp(t, tc.projects)
			for _, id := range []string{"p/retired", "p/shared"} {
				if err := a.SetModelExcluded("opencode", id, true); err != nil {
					t.Fatal(err)
				}
			}
			if got := a.OpenCodeModelCatalog(); got.Status != tc.status || got.Models == nil || !slices.Equal(got.Models, tc.models) {
				t.Fatalf("catalog = %+v, want %s %v (non-nil models)", got, tc.status, tc.models)
			}
			cfg := a.ConfigSnapshot()
			if !cfg.ModelExcluded("opencode", "p/retired") {
				t.Fatal("undiscovered exclusion is missing from config")
			}
			if err := a.SetModelExcluded("opencode", "p/retired", false); err != nil {
				t.Fatal(err)
			}
			cfg = a.ConfigSnapshot()
			if cfg.ModelExcluded("opencode", "p/retired") || !cfg.ModelExcluded("opencode", "p/shared") {
				t.Fatalf("exclusions after restoring retired model = %v", cfg.ExcludedModels)
			}
		})
	}
}

func (a *App) createSession(project, name, agent, existingBranch, ticket string, openTerminal bool, dangerous *bool, baseBranch, model, thinking string) (session.Session, string, error) {
	return a.createNamedSession(session.CreateRequest{Project: project, Agent: agent, Branch: existingBranch, Ticket: ticket, OpenTerminal: openTerminal, Dangerous: dangerous, BaseBranch: baseBranch, Model: model, Thinking: thinking}, name)
}

// TestKillCommandsParkSelf: a bare `moomux park` names no session and parks
// nothing, so every agent's /kill has to opt in to parking its own session.
func TestKillCommandsParkSelf(t *testing.T) {
	home := t.TempDir()
	for _, entry := range agentInstallers {
		if entry.what != "kill command" {
			continue
		}
		for agent, install := range entry.byAgent {
			if _, err := install(home); err != nil {
				t.Fatalf("%s: %v", agent, err)
			}
		}
	}
	files := 0
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		data, err := os.ReadFile(path)
		if err == nil && !strings.Contains(string(data), "moomux park --self") {
			t.Errorf("%s does not run `moomux park --self`:\n%s", path, data)
		}
		return err
	})
	if err != nil || files == 0 {
		t.Fatalf("walked %d installed files, err %v", files, err)
	}
}
