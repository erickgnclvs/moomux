package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/prompt"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/tmux"
)

func freshFixture(t *testing.T) (*App, *fakeTmuxRunner, session.Session) {
	t.Helper()
	a, _, tm := newTestApp(t, gitProject("/repo"))
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	// The fake tmux runner never executes these. Keep preflight independent
	// of which agents happen to be installed on the test machine.
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		if name == "codex" {
			if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nprintf '%s\\n' --no-daemon\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if name == "agy" {
			// Real `agy --help` writes its usage text to stderr.
			if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nprintf '%s\\n' --no-server >&2\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.Symlink("/usr/bin/true", filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	s := session.Session{
		ID: "demo:feat", Project: "demo", Name: "feat", Branch: "feat",
		// JSON reload normalizes UTC timestamps; keep DeepEqual independent of
		// whether the host's time.Local also happens to represent UTC.
		WorktreePath: t.TempDir(), CreatedAt: time.Now().Add(-time.Hour).UTC(),
		Agent: "claude", Dangerous: true, Prompt: "ORIGINAL TASK MUST NOT BE REPLAYED",
		Ticket: "https://example.test/123", PR: "https://example.test/pr/456",
		Pinned: true, Protected: true, Archived: true, Folder: "keep",
		Order: 7, NewBranch: true, BaseBranch: "main",
		Conversation: &conversation.Reference{Agent: "claude", ID: "old-id"},
	}
	s.TmuxSession = TmuxSessionName(s.ID, s.Name)
	tm.failOn["has-session -t ="+s.TmuxSession] = true
	if err := a.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.WorktreePath, "dirty.txt"), []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	return a, tm, s
}

func TestStartFreshPreservesSessionAndNeverReplaysPrompt(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "opencode", "antigravity"} {
		t.Run(agent, func(t *testing.T) {
			a, tm, old := freshFixture(t)
			if _, err := a.StartFresh(old.ID, agent); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.Load(); err != nil {
				t.Fatal(err)
			}
			got, _ := a.Store.Get(old.ID)
			want := old
			want.Agent, want.Conversation, want.LastOpened = agent, got.Conversation, got.LastOpened
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("metadata changed:\ngot %+v\nwant %+v", got, want)
			}
			if got.Conversation == nil || got.Conversation.Agent != agent || got.Conversation.ID == old.Conversation.ID {
				t.Fatalf("fresh reference = %+v", got.Conversation)
			}
			if got.LastOpened.IsZero() {
				t.Fatal("missing last-opened stamp")
			}
			for _, call := range tm.calls {
				text := strings.Join(call, " ")
				if strings.Contains(text, old.Prompt) || strings.Contains(text, "old-id") ||
					strings.Contains(text, "--continue") || strings.Contains(text, "--last") ||
					strings.Contains(text, "--model") || strings.Contains(text, "--effort") {
					t.Fatalf("old conversation or settings replayed: %s", text)
				}
			}
			if body, err := os.ReadFile(filepath.Join(old.WorktreePath, "dirty.txt")); err != nil || string(body) != "keep me" {
				t.Fatalf("worktree changed: %q, %v", body, err)
			}
			if !tm.called("new-session") {
				t.Fatal("no launch")
			}
		})
	}
}

func TestStartFreshRefusesLiveAndInvalidWithoutMutation(t *testing.T) {
	for _, mode := range []string{"live", "invalid", "empty", "unknown", "missing-agent", "tmux-error", "missing-worktree"} {
		t.Run(mode, func(t *testing.T) {
			a, tm, old := freshFixture(t)
			id, agent := old.ID, "claude"
			switch mode {
			case "live":
				tm.failOn["has-session -t ="+old.TmuxSession] = false
				// A live pane in the wrong cwd must still be refused, not killed.
			case "invalid":
				agent = "unknown"
			case "empty":
				agent = ""
			case "unknown":
				id = "demo:missing"
			case "missing-agent":
				t.Setenv("PATH", t.TempDir())
			case "tmux-error":
				delete(tm.failOn, "has-session -t ="+old.TmuxSession)
				tm.failWithOutput["has-session -t ="+old.TmuxSession] = "server unavailable"
			case "missing-worktree":
				old.WorktreePath = filepath.Join(t.TempDir(), "missing")
				if err := a.Store.Put(old); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := a.StartFresh(id, agent); err == nil {
				t.Fatal("expected refusal")
			}
			got, _ := a.Store.Get(old.ID)
			if !reflect.DeepEqual(got, old) || tm.called("new-session") || tm.called("kill-session") {
				t.Fatalf("refusal changed session: %+v; calls %v", got, tm.calls)
			}
		})
	}
}

func TestStartFreshLaunchFailureLeavesRecoverableFreshReference(t *testing.T) {
	a, tm, old := freshFixture(t)
	key := "split-window -h -t =" + old.TmuxSession + ":^ -c " + old.WorktreePath + " -l 33%"
	tm.failOn[key] = true
	if _, err := a.StartFresh(old.ID, "claude"); err == nil {
		t.Fatal("expected launch error")
	}
	if !tm.called("kill-session -t =" + old.TmuxSession) {
		t.Fatal("partially created tmux session was not cleaned up")
	}
	got, _ := a.Store.Get(old.ID)
	if got.Conversation == nil || got.Conversation.ID == old.Conversation.ID {
		t.Fatal("old conversation remained eligible")
	}
	delete(tm.failOn, key)
	tm.calls = nil
	if _, err := a.EnsureTmux(old.ID); err != nil {
		t.Fatal(err)
	}
	if !tm.called("send-keys") {
		t.Fatal("failed fresh start was not recoverable")
	}
	for _, call := range tm.calls {
		if strings.Contains(strings.Join(call, " "), old.Conversation.ID) {
			t.Fatal("resumed old conversation after failed fresh start")
		}
	}
}

func TestFreshAttachResumesExactConversationAfterReload(t *testing.T) {
	a, tm, old := freshFixture(t)
	old.WorktreePath = filepath.Join(t.TempDir(), "project with spaces #1")
	if err := os.MkdirAll(old.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Put(old); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartFresh(old.ID, "claude"); err != nil {
		t.Fatal(err)
	}
	fresh, _ := a.Store.Get(old.ID)
	root := filepath.Join(os.Getenv("HOME"), ".claude", "projects",
		prompt.EncodeCwd(old.WorktreePath))
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, fresh.Conversation.ID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A newer, unrelated record must not displace our explicit identity.
	if err := os.WriteFile(filepath.Join(root, "unrelated.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Load(); err != nil {
		t.Fatal(err)
	}
	tm.calls = nil
	if _, err := a.EnsureTmux(old.ID); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, call := range tm.calls {
		text := strings.Join(call, " ")
		found = found || strings.Contains(text, "--resume "+fresh.Conversation.ID)
		if strings.Contains(text, old.Prompt) || strings.Contains(text, "unrelated") {
			t.Fatalf("wrong conversation: %s", text)
		}
	}
	if !found {
		t.Fatalf("did not resume fresh ID: %v", tm.calls)
	}
}

// lifecycleRunner emulates tmux liveness and pauses creation so a second
// core instance can try to attach while StartFresh owns the lifecycle lock.
type lifecycleRunner struct {
	mu               sync.Mutex
	fake             *fakeTmuxRunner
	live             bool
	started, release chan struct{}
	creates          int
}

func (r *lifecycleRunner) Run(args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch args[0] {
	case "has-session":
		if r.live {
			return "", nil
		}
		return "", exitErr{}
	case "new-session":
		r.creates++
		if r.live {
			return "", errors.New("duplicate session")
		}
		if r.creates == 1 {
			close(r.started)
			r.mu.Unlock()
			<-r.release
			r.mu.Lock()
		}
		r.live = true
	case "kill-session":
		r.live = false
	}
	return r.fake.Run(args...)
}

func TestStartFreshSerializesWithAttachAcrossCoreInstances(t *testing.T) {
	a, tm, old := freshFixture(t)
	tm.out["list-panes -t ="+old.TmuxSession+":^ -F #{pane_current_path}"] = old.WorktreePath
	r := &lifecycleRunner{fake: tm, started: make(chan struct{}), release: make(chan struct{})}
	a.Tmux = &tmux.Client{Runner: r}
	other := &App{Cfg: a.Cfg, CfgPath: a.CfgPath, Store: &session.Store{Path: a.Store.Path}, Tmux: a.Tmux}
	errs := make(chan error, 2)
	go func() { _, err := a.StartFresh(old.ID, "claude"); errs <- err }()
	<-r.started
	go func() { _, err := other.EnsureTmux(old.ID); errs <- err }()
	early := false
	select {
	case <-errs:
		early = true
	case <-time.After(30 * time.Millisecond):
	}
	close(r.release)
	count := 2
	if early {
		count--
	}
	for range count {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if early || r.creates != 1 {
		t.Fatalf("attach overlapped fresh start: early=%v, creates=%d", early, r.creates)
	}
	if _, err := other.StartFresh(old.ID, "codex"); err == nil {
		t.Fatal("second fresh start replaced live conversation")
	}
}

func TestFreshAttachRefusesUnownedIDAndResumesPinnedID(t *testing.T) {
	for _, agent := range []string{"codex", "antigravity"} {
		t.Run(agent, func(t *testing.T) {
			a, tm, old := freshFixture(t)
			if _, err := exec.LookPath("sqlite3"); err != nil {
				t.Skip("sqlite3 not installed")
			}
			root := filepath.Join(os.Getenv("HOME"), ".codex")
			db := filepath.Join(root, "state_5.sqlite")
			schema := "CREATE TABLE threads (id TEXT, cwd TEXT);"
			insert := "INSERT INTO threads VALUES ('%s', " + sqlLiteral(old.WorktreePath) + ");"
			if agent == "antigravity" {
				root = filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli")
				db = filepath.Join(root, "conversation_summaries.db")
				schema = "CREATE TABLE conversation_summaries (conversation_id TEXT, workspace_uris TEXT);"
				insert = "INSERT INTO conversation_summaries VALUES ('%s', " + sqlLiteral(`["file://`+old.WorktreePath+`"]`) + ");"
			}
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			run := func(query string) {
				t.Helper()
				if out, err := exec.Command("sqlite3", db, query).CombinedOutput(); err != nil {
					t.Fatalf("%s: %v", out, err)
				}
			}
			run(schema + fmt.Sprintf(insert, "old"))
			if _, err := a.StartFresh(old.ID, agent); err != nil {
				t.Fatal(err)
			}
			run(fmt.Sprintf(insert, "fresh"))
			tm.calls = nil
			before, _ := a.Store.Get(old.ID)
			if _, err := a.EnsureTmux(old.ID); err == nil || !strings.Contains(err.Error(), "ownership") {
				t.Fatalf("unowned conversation was not refused: %v", err)
			}
			after, _ := a.Store.Get(old.ID)
			if !reflect.DeepEqual(before.Conversation, after.Conversation) || tm.called("new-session") {
				t.Fatal("refusal changed identity or launched an agent")
			}
			// A native hook from this generation supplies ownership evidence.
			if err := a.Store.BindConversation(old.ID, agent, before.Conversation.Generation, "fresh", []string{old.WorktreePath}); err != nil {
				t.Fatal(err)
			}
			if _, err := a.EnsureTmux(old.ID); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.Load(); err != nil {
				t.Fatal(err)
			}
			got, _ := a.Store.Get(old.ID)
			if got.Conversation.ID != "fresh" {
				t.Fatalf("identity not persisted: %+v", got.Conversation)
			}
			want := "codex --no-daemon resume fresh --yolo"
			if agent == "antigravity" {
				want = "AGY_CLI_OSC7501=on agy --no-server --dangerously-skip-permissions --conversation fresh"
			}
			found := false
			for _, call := range tm.calls {
				found = found || strings.Contains(strings.Join(call, " "), want)
			}
			if !found {
				t.Fatalf("missing explicit resume %q: %v", want, tm.calls)
			}
		})
	}
}

func sqlLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func TestEmptyFreshRetryRejectsPreviousLaunchHook(t *testing.T) {
	a, _, old := freshFixture(t)
	if _, err := a.StartFresh(old.ID, "codex"); err != nil {
		t.Fatal(err)
	}
	first, _ := a.Store.Get(old.ID)
	if _, err := a.EnsureTmux(old.ID); err != nil {
		t.Fatal(err)
	}
	retry, _ := a.Store.Get(old.ID)
	if retry.Conversation.Generation == first.Conversation.Generation || retry.Conversation.Generation == "" {
		t.Fatal("empty retry reused its launch generation")
	}
	if err := a.Store.BindConversation(old.ID, "codex", first.Conversation.Generation, "late", []string{old.WorktreePath}); err == nil {
		t.Fatal("late hook from a prior launch was accepted")
	}
}

func TestStartFreshStoreFailureDoesNotLaunch(t *testing.T) {
	a, tm, old := freshFixture(t)
	// A malformed on-disk store must fail closed, even though the process
	// still has a valid cached session.
	if err := os.WriteFile(a.Store.Path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartFresh(old.ID, "claude"); err == nil {
		t.Fatal("expected store error")
	}
	if tm.called("new-session") {
		t.Fatal("launched without durable fresh identity")
	}
}

func TestAntigravityReviveResumesLatestWorktreeConversation(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	a, tm, old := freshFixture(t)
	old.Agent = "antigravity"
	old.Conversation = nil
	if err := a.Store.Put(old); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli", "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	schema := `CREATE TABLE conversation_summaries (
		conversation_id TEXT,
		last_modified_time TEXT,
		workspace_uris TEXT,
		non_top_level INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO conversation_summaries VALUES
		('c-old', '2026-09-01 10:00:00+00:00', ` + sqlLiteral(`["file://`+old.WorktreePath+`"]`) + `, 0),
		('c-latest', '2026-09-02 10:00:00+00:00', ` + sqlLiteral(`["file://`+old.WorktreePath+`"]`) + `, 0),
		('c-sub', '2026-09-03 10:00:00+00:00', ` + sqlLiteral(`["file://`+old.WorktreePath+`"]`) + `, 1);`
	if out, err := exec.Command("sqlite3", db, schema).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	if _, err := a.EnsureTmux(old.ID); err != nil {
		t.Fatal(err)
	}
	want := "env AGY_CLI_OSC7501=on agy --dangerously-skip-permissions --conversation c-latest"
	found := false
	for _, call := range tm.calls {
		if slices.Contains(call, want) {
			found = true
		}
	}
	if !found {
		t.Fatalf("revive did not resume latest Antigravity conversation %q: %v", want, tm.calls)
	}
}

func TestStartFreshAntigravityOmitsNoServerOnOlderAgy(t *testing.T) {
	a, tm, old := freshFixture(t)
	bin := t.TempDir()
	if err := os.Symlink("/usr/bin/true", filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := a.StartFresh(old.ID, "antigravity"); err != nil {
		t.Fatal(err)
	}
	for _, call := range tm.calls {
		text := strings.Join(call, " ")
		if strings.Contains(text, "--no-server") {
			t.Fatalf("older agy received unsupported --no-server: %s", text)
		}
		if strings.Contains(text, "env MOOMUX_FRESH_EXE=") && strings.Contains(text, " env AGY_CLI_OSC7501=on") {
			t.Fatalf("nested env wrappers in launch command: %s", text)
		}
	}
}
