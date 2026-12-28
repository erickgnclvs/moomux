package sessionview

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/prstatus"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/usage"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

type fakeCore struct {
	folders     map[string]config.FolderMeta
	projects    []string
	recentFirst bool

	mu       sync.Mutex
	sessions []session.Session
	alive    map[string]bool
	git      map[string][3]bool // dirty, unpushed, ok
	pr       map[string]prstatus.Info

	gitCalls   []string
	prCalls    []string
	aliveCalls int
	titles     map[string]watcher.State

	gitDelay time.Duration
	// tmuxBlock, when set, holds TmuxStates until it is closed, like a hung
	// tmux server.
	tmuxBlock chan struct{}
}

// ConfigSnapshot rebuilds the fake's folder table and project order into
// the config the real core serves, since that is the single thing the
// Watcher reads both from now.
func (f *fakeCore) ConfigSnapshot() config.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := config.Config{
		Projects: make(map[string]config.Project, len(f.projects)),
		// Cloned, like the real App.ConfigSnapshot: the whole Snapshot.Cfg
		// design rests on the Watcher being able to hold this while the
		// core mutates, so the fake must not hand out a live map.
		Folders:         maps.Clone(f.folders),
		Order:           append([]string(nil), f.projects...),
		SortRecentFirst: f.recentFirst,
	}
	for _, name := range f.projects {
		cfg.Projects[name] = config.Project{}
	}
	return cfg
}

func (f *fakeCore) Sessions() []session.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]session.Session(nil), f.sessions...)
}

func (f *fakeCore) TmuxStates() map[string]watcher.State {
	f.mu.Lock()
	block := f.tmuxBlock
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aliveCalls++
	out := map[string]watcher.State{}
	for k, v := range f.alive {
		if v {
			out[k] = watcher.Unknown
		}
	}
	return out
}

func (f *fakeCore) WorktreeStatus(id string) (bool, bool, bool) {
	if f.gitDelay > 0 {
		time.Sleep(f.gitDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gitCalls = append(f.gitCalls, id)
	v := f.git[id]
	return v[0], v[1], v[2]
}

func (f *fakeCore) PRStatus(id string) (prstatus.Info, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prCalls = append(f.prCalls, id)
	info, ok := f.pr[id]
	return info, ok
}

func (f *fakeCore) SetSessionStatusTitle(id string, st watcher.State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.titles == nil {
		f.titles = map[string]watcher.State{}
	}
	f.titles[id] = st
	return nil
}

func (f *fakeCore) calls(which *[]string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), (*which)...)
}

func sess(id, path string) session.Session {
	return session.Session{ID: id, Project: "demo", Name: id, WorktreePath: path}
}

// newWatcher builds a Watcher with its run-loop state initialized, for tests
// that drive build/schedule directly instead of running the loop.
func newWatcher(core Core) *Watcher {
	w := &Watcher{Core: core}
	w.states = map[string]watcher.State{}
	w.live = map[string]watcher.State{}
	w.git = map[string]gitEntry{}
	w.pr = map[string]prEntry{}
	w.prompts = map[string]promptEntry{}
	w.titles = map[string]watcher.State{}
	w.pending = map[fetchKey]bool{}
	return w
}

// TestParkedWhenTmuxIsGone is the join this package exists for, and the bug
// that made it necessary: the state lived in two places (the watcher's
// path-keyed map and a separate id-keyed tmux-liveness map) and every client
// had to combine them itself. With tmux gone the agent's own log is stale,
// so the session is parked no matter how recently it claimed to be working.
func TestParkedWhenTmuxIsGone(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a"), sess("demo:b", "/wt/b")},
		alive:    map[string]bool{"demo:a": true},
	}
	snap := Once(core, "", map[string]watcher.State{"/wt/a": watcher.Working, "/wt/b": watcher.Working})

	if got := snap.Views["demo:a"].State; got != watcher.Working {
		t.Errorf("live session state = %v, want working", got)
	}
	if got := snap.Views["demo:b"].State; got != watcher.Parked {
		t.Errorf("session with no tmux = %v, want parked despite its log saying working", got)
	}
}

// TestLabelAndQuipMatchEffectiveState is the drift that shipped before this
// package existed: the served quip was picked from the raw state while the
// TUI picked its own from the effective one, so a parked session's cow told
// the Mac app it was busy. Both now come off the same View.
func TestLabelAndQuipMatchEffectiveState(t *testing.T) {
	core := &fakeCore{sessions: []session.Session{sess("demo:a", "/wt/a")}} // no tmux
	snap := Once(core, "", map[string]watcher.State{"/wt/a": watcher.Working})

	v := snap.Views["demo:a"]
	if v.Label != Label(watcher.Parked) {
		t.Errorf("Label = %q, want %q", v.Label, Label(watcher.Parked))
	}
	if v.Quip != Quip("demo:a", watcher.Parked) {
		t.Errorf("Quip = %q, want the parked pool's", v.Quip)
	}
}

// TestPromptFallsBackToStored covers the recovery order: the prompt captured
// at creation wins, and one found in the agent's own log is the fallback. The
// agent prunes old logs, so a recovered prompt can belong to a later
// conversation. A client reads View.Prompt and never has to know there are two.
func TestPromptFallsBackToStored(t *testing.T) {
	s := sess("demo:a", "/wt/a")
	s.Prompt = "stored prompt"
	core := &fakeCore{sessions: []session.Session{s}, alive: map[string]bool{"demo:a": true}}

	// home "" disables log recovery, so the stored one must show through.
	if got := Once(core, "", nil).Views["demo:a"].Prompt; got != "stored prompt" {
		t.Errorf("Prompt = %q, want the stored one", got)
	}

	w := newWatcher(core)
	w.prompts["demo:a"] = promptEntry{text: "later conversation", agent: "claude", checkedAt: time.Now()}
	snap, _ := w.build()
	if got := snap.Views["demo:a"].Prompt; got != "stored prompt" {
		t.Errorf("Prompt = %q, want the stored one to win over the log", got)
	}

	core.sessions[0].Prompt = ""
	w = newWatcher(core)
	w.prompts["demo:a"] = promptEntry{text: "recovered from the log", agent: "claude", checkedAt: time.Now()}
	snap, _ = w.build()
	if got := snap.Views["demo:a"].Prompt; got != "recovered from the log" {
		t.Errorf("Prompt = %q, want the recovered one when nothing is stored", got)
	}
}

// TestGitAndPRStatusRideTheSnapshot: status a client used to fetch per
// session, over its own round trips, on its own schedule, now arrives with
// the state it belongs to.
func TestGitAndPRStatusRideTheSnapshot(t *testing.T) {
	s := sess("demo:a", "/wt/a")
	s.PR = "https://github.com/x/y/pull/1"
	core := &fakeCore{
		sessions: []session.Session{s, sess("demo:b", "/wt/b")},
		alive:    map[string]bool{"demo:a": true, "demo:b": true},
		git:      map[string][3]bool{"demo:a": {true, true, true}},
		pr:       map[string]prstatus.Info{"demo:a": {State: "OPEN", CI: "PASSING"}},
	}
	snap := Once(core, "", nil)

	a := snap.Views["demo:a"]
	if !a.GitOK || !a.Dirty || !a.Unpushed {
		t.Errorf("git fields = %+v, want dirty and unpushed", a)
	}
	if a.PR == nil || a.PR.CI != "PASSING" {
		t.Errorf("PR = %+v, want the resolved status", a.PR)
	}
	if b := snap.Views["demo:b"]; b.PR != nil {
		t.Errorf("session with no PR attached got PR = %+v, want nil", b.PR)
	}
	if n := len(core.calls(&core.prCalls)); n != 1 {
		t.Errorf("PRStatus called %d times, want 1 — only the session with a PR", n)
	}
}

// TestParkedGitStatusSkipsRoutineRefetch: a parked worktree has no agent
// running in it, so dirty/unpushed can't change on their own. It's checked
// once after parking and then left alone, and comes due again the moment tmux
// comes back — checkedAt didn't advance while it was parked.
func TestParkedGitStatusSkipsRoutineRefetch(t *testing.T) {
	core := &fakeCore{sessions: []session.Session{sess("demo:a", "/wt/a")}}
	w := newWatcher(core)

	s := core.sessions[0]
	if !w.gitDue(s) {
		t.Fatal("a session with nothing cached must be checked once, parked or not")
	}
	w.git["demo:a"] = gitEntry{ok: true, checkedAt: time.Now().Add(-2 * gitStaleAfter), parked: true}
	if w.gitDue(s) {
		t.Error("a parked session with a cached status must not be re-checked, however stale")
	}

	w.live["demo:a"] = watcher.Unknown
	if !w.gitDue(s) {
		t.Error("must come due again as soon as the session stops being parked")
	}
}

// TestGitStatusRecheckedOnceAfterParking: an agent commits, pushes and parks
// within seconds, so the last check taken while it was live predates the
// push. Without one more check after parking, the session showed dirty and
// unpushed for as long as the core ran.
func TestGitStatusRecheckedOnceAfterParking(t *testing.T) {
	core := &fakeCore{sessions: []session.Session{sess("demo:a", "/wt/a")}}
	w := newWatcher(core)
	s := core.sessions[0]

	w.git["demo:a"] = gitEntry{dirty: true, unpushed: true, ok: true, checkedAt: time.Now()}
	if !w.gitDue(s) {
		t.Fatal("a status checked before parking must be re-checked once parked, however fresh")
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	results := make(chan result, 2)
	w.build()
	w.schedule(ctx, results)
	for w.pending[fetchKey{fetchGit, "demo:a"}] {
		w.apply(<-results)
	}
	if g := w.git["demo:a"]; g.dirty || g.unpushed {
		t.Errorf("post-park check must replace the stale status, got %+v", g)
	}
	if w.gitDue(s) {
		t.Error("once checked while parked, it must be left alone")
	}
}

// TestUntaggedSessionPRDiscovery: a session with no PR attached is still
// polled, on the slower discovery cadence — that fetch is what finds a PR
// opened for its branch and attaches it (App.PRStatus).
func TestUntaggedSessionPRDiscovery(t *testing.T) {
	core := &fakeCore{sessions: []session.Session{sess("demo:a", "/wt/a")}}
	w := newWatcher(core)

	s := core.sessions[0]
	if s.PR != "" {
		t.Fatal("fixture must have no PR attached")
	}
	if !w.prDue(s) {
		t.Fatal("an untagged session must be checked once for a PR")
	}
	w.pr["demo:a"] = prEntry{checkedAt: time.Now().Add(-2 * prStaleAfter)}
	if w.prDue(s) {
		t.Error("discovery must back off past prStaleAfter, not re-run on the PR cadence")
	}
	w.pr["demo:a"] = prEntry{checkedAt: time.Now().Add(-2 * prDiscoverAfter)}
	if !w.prDue(s) {
		t.Error("discovery must come due again once prDiscoverAfter has passed")
	}
}

// TestParkedPRStatusKeepsRefetching is the counterpart to the git rule
// above: a parked session is the one whose PR status matters most, since it
// merges on GitHub with nothing local to notice.
func TestParkedPRStatusKeepsRefetching(t *testing.T) {
	core := &fakeCore{sessions: []session.Session{sess("demo:a", "/wt/a")}}
	core.sessions[0].PR = "https://github.com/o/r/pull/1"
	w := newWatcher(core)

	s := core.sessions[0]
	if w.stateOf(s) != watcher.Parked {
		t.Fatalf("fixture must be parked, got %v", w.stateOf(s))
	}
	if !w.prDue(s) {
		t.Fatal("a PR with nothing cached must be fetched")
	}
	w.pr["demo:a"] = prEntry{ok: true, checkedAt: time.Now()}
	if w.prDue(s) {
		t.Error("a freshly checked PR must not be re-fetched")
	}
	w.pr["demo:a"] = prEntry{ok: true, checkedAt: time.Now().Add(-2 * prStaleAfter)}
	if !w.prDue(s) {
		t.Error("a parked session's stale PR status must still come due")
	}
}

// TestGitStatusTrackedRegardlessOfState is the other half: "never checked"
// is maximally stale whatever the agent is doing.
func TestGitStatusTrackedRegardlessOfState(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	w := newWatcher(core)
	w.states["/wt/a"] = watcher.Working
	w.refreshAlive()

	if !w.gitDue(core.sessions[0]) {
		t.Error("a working session with no cached status must be fetched")
	}
	w.git["demo:a"] = gitEntry{ok: true, checkedAt: time.Now()}
	if w.gitDue(core.sessions[0]) {
		t.Error("a freshly checked session must not be re-fetched")
	}
}

// TestPendingSkipsDuplicateFetch: a `git status` that runs long must not be
// re-issued on every tick until it finally returns.
func TestPendingSkipsDuplicateFetch(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	w := newWatcher(core)
	w.refreshAlive()
	w.sessions = core.Sessions()

	results := make(chan result, 4)
	w.schedule(context.Background(), results)
	w.schedule(context.Background(), results)

	// One tick now schedules two fetches per session — git status and the
	// PR/branch lookup — so drain both before counting.
	<-results
	<-results
	if n := len(core.calls(&core.gitCalls)); n != 1 {
		t.Errorf("WorktreeStatus called %d times across two ticks, want 1", n)
	}
}

// TestApplyKeepsFresherResult: two fetches for the same session (the delete
// dialog's on-demand check racing a routine refresh) can resolve out of
// order — an older answer must never clobber a newer one.
func TestApplyKeepsFresherResult(t *testing.T) {
	w := newWatcher(&fakeCore{})
	newer, older := time.Now(), time.Now().Add(-time.Minute)

	w.apply(result{key: fetchKey{fetchGit, "demo:a"}, git: gitEntry{dirty: true, ok: true, checkedAt: newer}})
	w.apply(result{key: fetchKey{fetchGit, "demo:a"}, git: gitEntry{dirty: false, ok: true, checkedAt: older}})

	if got := w.git["demo:a"]; !got.dirty || !got.checkedAt.Equal(newer) {
		t.Errorf("git[demo:a] = %+v, want the newer result to survive", got)
	}
}

// TestStaleThresholdIsJittered: without jitter every session first fetched
// in the same moment (notably all of them, at startup) keeps coming due in
// the same tick forever after — a thundering herd every minute, on the
// minute.
func TestStaleThresholdIsJittered(t *testing.T) {
	seen := map[time.Duration]bool{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		d := staleAfter(id, gitStaleAfter)
		if d < time.Duration(float64(gitStaleAfter)*(1-staleJitter)) || d > time.Duration(float64(gitStaleAfter)*(1+staleJitter)) {
			t.Fatalf("staleAfter(%q) = %v, outside the jitter band", id, d)
		}
		if got := staleAfter(id, gitStaleAfter); got != d {
			t.Fatalf("staleAfter(%q) is not stable: %v then %v", id, d, got)
		}
		seen[d] = true
	}
	if len(seen) < 4 {
		t.Errorf("8 ids produced only %d distinct thresholds; that's not spread out", len(seen))
	}
}

// TestPromptScanBacksOff: a scan that comes back empty leaves the cache
// entry empty, which is the very condition that selects a session for
// scanning — so without a back-off it re-ran on every tick forever, each run
// a line-by-line pass over every .jsonl under ~/.claude/projects/<cwd>/ or a
// sqlite3 subprocess per database.
func TestPromptScanBacksOff(t *testing.T) {
	core := &fakeCore{sessions: []session.Session{sess("demo:a", "/wt/a")}}
	w := newWatcher(core)
	w.Home = "/home/nobody"
	s := core.sessions[0]

	if !w.promptDue(s) {
		t.Fatal("a never-scanned session must be scanned")
	}
	w.prompts["demo:a"] = promptEntry{text: "", agent: "claude", checkedAt: time.Now()}
	if w.promptDue(s) {
		t.Error("an empty result must not be re-scanned within promptRetryAfter")
	}
	w.prompts["demo:a"] = promptEntry{text: "", agent: "claude", checkedAt: time.Now().Add(-promptRetryAfter - time.Second)}
	if !w.promptDue(s) {
		t.Error("past the back-off it must try again; prompts do appear late")
	}
	w.prompts["demo:a"] = promptEntry{text: "found it", agent: "claude", checkedAt: time.Now().Add(-time.Hour)}
	if w.promptDue(s) {
		t.Error("a session whose prompt was found must never be re-scanned")
	}
}

// TestTitlesPushedOnStateChange: keeping each tmux window's name in step
// with its agent state is core upkeep, not a rendering concern. It used to
// be driven by whichever front end happened to be attached — so titles froze
// with the TUI closed, and two clients both issued the renames.
func TestTitlesPushedOnStateChange(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	w := newWatcher(core)
	w.refreshAlive()
	w.states["/wt/a"] = watcher.Working

	_, changed := w.build()
	if changed["demo:a"] != watcher.Working {
		t.Fatalf("first build reported titles %v, want demo:a working", changed)
	}
	if _, again := w.build(); len(again) != 0 {
		t.Errorf("unchanged state reported %v, want no rename", again)
	}

	w.states["/wt/a"] = watcher.NeedsInput
	if _, changed := w.build(); changed["demo:a"] != watcher.NeedsInput {
		t.Errorf("state change reported %v, want a rename", changed)
	}
}

// TestPruneDropsDeletedSessions is the memory fix: per-session bookkeeping
// used to grow for the life of the process, holding entries — whole prompt
// strings included — for every session ever deleted.
func TestPruneDropsDeletedSessions(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a"), sess("demo:gone", "/wt/gone")},
		alive:    map[string]bool{"demo:a": true, "demo:gone": true},
	}
	w := newWatcher(core)
	w.refreshAlive()
	for _, id := range []string{"demo:a", "demo:gone"} {
		w.git[id] = gitEntry{ok: true, checkedAt: time.Now()}
		w.pr[id] = prEntry{ok: true, checkedAt: time.Now()}
		w.prompts[id] = promptEntry{text: "a prompt"}
		w.pending[fetchKey{fetchGit, id}] = true
	}
	w.states["/wt/a"] = watcher.Working
	w.states["/wt/gone"] = watcher.Working
	w.build()

	core.sessions = core.sessions[:1]
	w.build()

	if _, ok := w.states["/wt/gone"]; ok {
		t.Error("states kept a deleted session's path")
	}
	for name, present := range map[string]bool{
		"git":     mapHas(w.git, "demo:gone"),
		"pr":      mapHas(w.pr, "demo:gone"),
		"prompts": mapHas(w.prompts, "demo:gone"),
		"titles":  mapHas(w.titles, "demo:gone"),
		"pending": w.pending[fetchKey{fetchGit, "demo:gone"}],
	} {
		if present {
			t.Errorf("%s kept a deleted session's entry", name)
		}
	}
	if !mapHas(w.prompts, "demo:a") || !mapHas(w.titles, "demo:a") {
		t.Error("pruning dropped a live session's entry")
	}
}

func mapHas[V any](m map[string]V, k string) bool {
	_, ok := m[k]
	return ok
}

// TestFetchesRunConcurrently guards against checking each session one at a
// time: `git status` and `gh pr view` are subprocess- and network-bound, so
// a sequential sweep makes latency scale with session count instead of with
// the slowest single call.
func TestFetchesRunConcurrently(t *testing.T) {
	var sessions []session.Session
	alive := map[string]bool{}
	for _, id := range []string{"a", "b", "c", "d"} {
		sessions = append(sessions, sess(id, "/wt/"+id))
		alive[id] = true
	}
	core := &fakeCore{sessions: sessions, alive: alive, gitDelay: 50 * time.Millisecond}
	w := newWatcher(core)
	w.refreshAlive()
	w.sessions = sessions

	results := make(chan result, 8)
	start := time.Now()
	w.schedule(context.Background(), results)
	for i := 0; i < len(sessions); i++ {
		<-results
	}
	// Sequential would be ~4*50ms=200ms; concurrent lands near one delay.
	// 150ms leaves headroom for a loaded CI box while still failing hard on
	// a sequential implementation.
	if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
		t.Fatalf("scheduling 4 fetches at 50ms each took %v — looks sequential", elapsed)
	}
}

// TestRawSnapshotsDoNotRepollTmux is the CPU fix carried over from the TUI:
// the agent watchers are event-driven on darwin, so re-listing tmux sessions
// on every raw snapshot would be a subprocess per file write. Liveness gets
// the ticker (and an explicit nudge) instead.
func TestRawSnapshotsDoNotRepollTmux(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	raw := make(chan watcher.Snapshot, 8)
	w := &Watcher{Core: core, Raw: chanWatcher{raw}, Interval: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 32)
	go w.Run(ctx, out)

	<-out // the startup emit, which does poll liveness once
	core.mu.Lock()
	core.aliveCalls = 0
	core.mu.Unlock()

	for i := 0; i < 5; i++ {
		// Each snapshot must differ from the last, or it is (rightly) skipped.
		raw <- watcher.Snapshot{States: map[string]watcher.State{"/wt/a": watcher.Working, "/wt/x": watcher.State(i)}}
		<-out
	}
	core.mu.Lock()
	n := core.aliveCalls
	core.mu.Unlock()
	if n != 0 {
		t.Errorf("5 raw snapshots spawned %d tmux-alive polls, want 0", n)
	}
}

// TestVanishedRawPathDropsState: a path the raw watcher stops reporting (the
// agent exited mid-turn) must stop showing its old state. An Incomplete
// snapshot lacks paths it normally has, so that one still merges.
func TestVanishedRawPathDropsState(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	raw := make(chan watcher.Snapshot, 8)
	w := &Watcher{Core: core, Raw: chanWatcher{raw}, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 64)
	go w.Run(ctx, out)
	<-out

	next := func(want watcher.State) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case s := <-out:
				if s.Views["demo:a"].State == want {
					return
				}
			case <-deadline:
				t.Fatalf("never saw state %v", want)
			}
		}
	}
	raw <- watcher.Snapshot{States: map[string]watcher.State{"/wt/a": watcher.Working}}
	next(watcher.Working)
	raw <- watcher.Snapshot{States: map[string]watcher.State{}}
	next(watcher.Unknown)
	raw <- watcher.Snapshot{States: map[string]watcher.State{"/wt/a": watcher.Working}}
	next(watcher.Working)
	raw <- watcher.Snapshot{States: map[string]watcher.State{}, Err: errors.New("scan failed"), Incomplete: true}
	// Errored: keeps Working. Prove the snapshot was processed via Err.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-out:
			if s.Err != "" {
				if got := s.Views["demo:a"].State; got != watcher.Working {
					t.Fatalf("errored snapshot dropped state: %v", got)
				}
				return
			}
		case <-deadline:
			t.Fatal("no errored snapshot")
		}
	}
}

// TestIdenticalRawSnapshotIsNotReemitted: the fsevents watcher repeats itself,
// and every emit costs a store reload and a JSON snapshot per client.
func TestIdenticalRawSnapshotIsNotReemitted(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	raw := make(chan watcher.Snapshot, 8)
	w := &Watcher{Core: core, Raw: chanWatcher{raw}, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 64)
	go w.Run(ctx, out)
	same := watcher.Snapshot{States: map[string]watcher.State{"/wt/a": watcher.Working}}
	raw <- same
	// Settle: let the startup sweep's fetch results and the first raw emit pass.
	for quiet := false; !quiet; {
		select {
		case <-out:
		case <-time.After(300 * time.Millisecond):
			quiet = true
		}
	}
	raw <- same
	select {
	case <-out:
		t.Fatal("identical raw snapshot produced another emit")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestSymlinkedWorktreeMatchesPhysicalAgentPath: agents record the physical
// cwd, so a worktree reached through a symlink must still find its state.
func TestSymlinkedWorktreeMatchesPhysicalAgentPath(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	physical, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", link)},
		alive:    map[string]bool{"demo:a": true},
	}
	snap := Once(core, "", map[string]watcher.State{physical: watcher.Working})
	if got := snap.Views["demo:a"].State; got != watcher.Working {
		t.Fatalf("state = %v, want working via the resolved path", got)
	}
}

// TestPRFailureKeepsLastGoodAndMergedStopsPolling covers both halves of W4.
func TestPRFailureKeepsLastGoodAndMergedStopsPolling(t *testing.T) {
	s := sess("demo:a", "/wt/a")
	s.PR = "https://example.test/pr/1"
	w := newWatcher(&fakeCore{sessions: []session.Session{s}})
	k := fetchKey{fetchPR, s.ID}
	t0 := time.Now()
	w.apply(result{key: k, pr: prEntry{info: prstatus.Info{State: "OPEN"}, ok: true, checkedAt: t0, url: s.PR}})
	w.apply(result{key: k, pr: prEntry{ok: false, checkedAt: t0.Add(time.Second), url: s.PR}})
	if e := w.pr[s.ID]; !e.ok || e.info.State != "OPEN" {
		t.Fatalf("a failed fetch blanked the cached PR: %+v", e)
	}
	if w.prDue(s) {
		t.Fatal("PR re-polled right after a failed fetch refreshed checkedAt")
	}

	w.apply(result{key: k, pr: prEntry{info: prstatus.Info{State: "MERGED"}, ok: true, checkedAt: t0.Add(time.Hour), url: s.PR}})
	w.pr[s.ID] = prEntry{info: prstatus.Info{State: "MERGED"}, ok: true, checkedAt: t0.Add(-24 * time.Hour), url: s.PR}
	if w.prDue(s) {
		t.Fatal("merged PR is still polled")
	}
	s.PR = "https://example.test/pr/2"
	if !w.prDue(s) {
		t.Fatal("a session re-pointed at a new PR must be polled again")
	}
}

func TestMergedPRWithRunningCheckKeepsPolling(t *testing.T) {
	s := sess("demo:a", "/wt/a")
	s.PR = "https://example.test/pr/1"
	w := newWatcher(&fakeCore{sessions: []session.Session{s}})
	started := time.Now().Add(-time.Hour)
	check := prstatus.CheckTiming{Name: "browser tests", StartedAt: started}
	info := prstatus.Info{State: "MERGED", Checks: []prstatus.CheckTiming{check}}
	w.pr[s.ID] = prEntry{info: info, ok: true, checkedAt: started, url: s.PR}
	if !w.prDue(s) {
		t.Fatal("merged PR with a running check stopped polling")
	}

	completed := started.Add(time.Minute)
	check.CompletedAt = &completed
	info.Checks = []prstatus.CheckTiming{check}
	w.pr[s.ID] = prEntry{info: info, ok: true, checkedAt: completed, url: s.PR}
	if w.prDue(s) {
		t.Fatal("merged PR still polled after its timed check finished")
	}
}

// TestHungTmuxDoesNotStallRawSnapshots: liveness polls run off the loop.
func TestHungTmuxDoesNotStallRawSnapshots(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	raw := make(chan watcher.Snapshot, 8)
	w := &Watcher{Core: core, Raw: chanWatcher{raw}, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 64)
	go w.Run(ctx, out)
	<-out

	block := make(chan struct{})
	core.mu.Lock()
	core.tmuxBlock = block
	core.mu.Unlock()
	defer close(block)
	w.Nudge()
	raw <- watcher.Snapshot{States: map[string]watcher.State{"/wt/a": watcher.NeedsInput}}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case s := <-out:
			if s.Views["demo:a"].State == watcher.NeedsInput {
				return
			}
		case <-deadline:
			t.Fatal("run loop stalled behind a hung tmux poll")
		}
	}
}

// TestNudgeEmitsNow covers the escape hatch: after parking a session, or
// creating one, waiting out a whole tick is visible in the UI.
func TestNudgeEmitsNow(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
	}
	w := &Watcher{Core: core, Interval: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 4)
	go w.Run(ctx, out)
	<-out // startup emit

	core.mu.Lock()
	core.alive = map[string]bool{} // tmux just died
	core.mu.Unlock()
	w.Nudge()

	// Snapshots the startup status sweep already queued can still be in
	// flight, so look for the one the nudge caused rather than assuming the
	// very next one is it. The interval is an hour: without the nudge, none
	// of these would ever report parked.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case snap := <-out:
			if snap.Views["demo:a"].State == watcher.Parked {
				return
			}
		case <-deadline:
			t.Fatal("nudge produced no fresh snapshot; the UI would wait out the whole interval")
		}
	}
}

type chanWatcher struct{ ch chan watcher.Snapshot }

func (c chanWatcher) Run(ctx context.Context, out chan<- watcher.Snapshot) {
	for {
		select {
		case snap := <-c.ch:
			select {
			case out <- snap:
			case <-ctx.Done():
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// TestStartupSweepBeginsImmediately: every session is "never checked" when
// Run starts, so waiting out a whole interval before the first sweep leaves
// a front end rendering its opening frames with no git or PR status.
func TestStartupSweepBeginsImmediately(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		alive:    map[string]bool{"demo:a": true},
		git:      map[string][3]bool{"demo:a": {true, false, true}},
	}
	// An interval far longer than the test: if the sweep waited for a tick,
	// nothing would ever be fetched.
	w := &Watcher{Core: core, Interval: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 8)
	go w.Run(ctx, out)

	deadline := time.After(5 * time.Second)
	for {
		select {
		case snap := <-out:
			if snap.Views["demo:a"].GitOK {
				return
			}
		case <-deadline:
			t.Fatal("no git status within 5s; the first sweep waited for a tick")
		}
	}
}

// TestParkedSessionsKeepStoredOrder: liveness does not reorder the served
// list. A parked session used to sink below every live one whatever its
// stored order said, so a front end that dragged it among live sessions
// persisted the move and then drew it straight back at the bottom.
func TestParkedSessionsKeepStoredOrder(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("a", "/wt/a"), sess("b", "/wt/b"), sess("c", "/wt/c"), sess("d", "/wt/d")},
		alive:    map[string]bool{"a": true, "c": true},
	}
	var got []string
	for _, s := range Once(core, "", nil).Sessions {
		got = append(got, s.ID)
	}
	if want := []string{"a", "b", "c", "d"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v (stored order, parked b between live a and c)", got, want)
	}
}

// TestRecentFirstListsLiveBeforeParked: sorting by recency has no manual
// order to protect (dragging is off in that mode), so live sessions rank
// above parked ones there. Without it, a parked session opened a minute ago
// sat above a live one opened an hour ago.
func TestRecentFirstListsLiveBeforeParked(t *testing.T) {
	core := &fakeCore{
		sessions:    []session.Session{sess("a", "/wt/a"), sess("b", "/wt/b"), sess("c", "/wt/c"), sess("d", "/wt/d")},
		alive:       map[string]bool{"a": true, "c": true},
		recentFirst: true,
	}
	var got []string
	for _, s := range Once(core, "", nil).Sessions {
		got = append(got, s.ID)
	}
	if want := []string{"a", "c", "b", "d"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v (live first, each group in recent order)", got, want)
	}
}

// TestPromptRescannedWhenAgentChanges: a first prompt is recovered from that
// agent's own logs, so switching a session's agent invalidates it. Without
// this, promptDue's "found it, never scan again" rule left a session moved
// from claude to codex showing the claude-log prompt for the life of the
// process.
func TestPromptRescannedWhenAgentChanges(t *testing.T) {
	s := sess("demo:a", "/wt/a")
	s.Agent = "claude"
	core := &fakeCore{sessions: []session.Session{s}, alive: map[string]bool{"demo:a": true}}
	w := newWatcher(core)
	w.Home = "/home/nobody"
	w.prompts["demo:a"] = promptEntry{text: "from the claude log", agent: "claude", checkedAt: time.Now()}

	if w.promptDue(core.sessions[0]) {
		t.Fatal("a prompt already recovered for this agent must not be re-scanned")
	}

	core.sessions[0].Agent = "codex"
	if !w.promptDue(core.sessions[0]) {
		t.Error("changing the agent must invalidate the recovered prompt")
	}
	// And it must not be shown in the meantime.
	w.refreshAlive()
	snap, _ := w.build()
	if got := snap.Views["demo:a"].Prompt; got == "from the claude log" {
		t.Errorf("Prompt = %q, want the other agent's log not to be shown", got)
	}
}

// TestSnapshotCarriesConfig: config is served, not just used. A front end
// that only ever saw the config changes it made itself went stale the moment
// a second front end added a project or renamed a folder, and stayed stale
// until it restarted — so the config rides the stream like everything else
// a client renders.
func TestSnapshotCarriesConfig(t *testing.T) {
	core := &fakeCore{
		sessions: []session.Session{sess("demo:a", "/wt/a")},
		projects: []string{"demo", "other"},
		folders:  map[string]config.FolderMeta{"shipping": {Collapsed: true}},
	}
	snap := Once(core, "", nil)

	if snap.Cfg == nil {
		t.Fatal("snapshot served no config")
	}
	if got := snap.Cfg.OrderedProjectNames(); len(got) != 2 || got[0] != "demo" || got[1] != "other" {
		t.Errorf("served projects = %v, want [demo other]", got)
	}
	if !snap.Cfg.Folders["shipping"].Collapsed {
		t.Errorf("served folders = %+v, want shipping collapsed", snap.Cfg.Folders)
	}
}

// TestUpdateAvailableRidesTheSnapshot: the core runs the release check and
// serves the result, absent unless the latest tag is newer than Version.
func TestUpdateAvailableRidesTheSnapshot(t *testing.T) {
	for _, c := range []struct {
		name, version, latest string
		want                  *UpdateInfo
	}{
		{"newer", "0.5.3", "v0.5.4", &UpdateInfo{Current: "0.5.3", Latest: "0.5.4"}},
		{"current", "0.5.4", "v0.5.4", nil},
		{"dev build", "dev", "v0.5.4", nil},
		{"not answered yet", "0.5.3", "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWatcher(&fakeCore{})
			w.Version, w.latest = c.version, c.latest
			snap, _ := w.build()
			if !reflect.DeepEqual(snap.UpdateAvailable, c.want) {
				t.Fatalf("UpdateAvailable = %+v, want %+v", snap.UpdateAvailable, c.want)
			}
		})
	}
}

// TestRunPollsLatestRelease: Run fetches the tag itself and emits a snapshot
// carrying it, with no client involved.
func TestRunPollsLatestRelease(t *testing.T) {
	w := &Watcher{
		Core: &fakeCore{}, Interval: time.Hour, Version: "0.5.3",
		Latest: func(context.Context) (string, error) { return "v0.5.4", nil },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Snapshot, 8)
	go w.Run(ctx, out)

	deadline := time.After(5 * time.Second)
	for {
		select {
		case snap := <-out:
			if snap.UpdateAvailable != nil && snap.UpdateAvailable.Latest == "0.5.4" {
				return
			}
		case <-deadline:
			t.Fatal("no snapshot carried update_available")
		}
	}
}

// TestPinnedSessionsServedFirst: pinning lists a session ahead of every
// unpinned one, live or not, and each group keeps its stored order.
func TestPinnedSessionsServedFirst(t *testing.T) {
	pinned := func(id string) session.Session {
		s := sess(id, "/wt/"+id)
		s.Pinned = true
		return s
	}
	core := &fakeCore{
		sessions: []session.Session{sess("a", "/wt/a"), pinned("b"), sess("c", "/wt/c"), pinned("d")},
		alive:    map[string]bool{"a": true, "d": true},
	}
	var got []string
	for _, s := range Once(core, "", nil).Sessions {
		got = append(got, s.ID)
	}
	if want := []string{"b", "d", "a", "c"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// TestAgentsRideTheSnapshot: claude's and codex's models come from a file
// agent-usage rewrites under a running core, so every snapshot asks again
// rather than a client keeping what it fetched at connect.
func TestAgentsRideTheSnapshot(t *testing.T) {
	models := []string{"default"}
	w := newWatcher(&fakeCore{})
	w.Agents = func() []config.AgentOption { return []config.AgentOption{{Name: "claude", Models: models}} }
	snap, _ := w.build()
	if got := snap.Agents[0].Models; !slices.Equal(got, []string{"default"}) {
		t.Fatalf("Agents[0].Models = %v", got)
	}
	models = []string{"default", "claude-opus-5-5"}
	snap, _ = w.build()
	if got := snap.Agents[0].Models; !slices.Equal(got, models) {
		t.Fatalf("after models.json changed: Agents[0].Models = %v, want %v", got, models)
	}
}

func TestAntigravityUsageRidesTheSnapshot(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.json")
	now := time.Now().UTC().Format(time.RFC3339)
	body := `{"schema":3,"generatedAt":"` + now + `","agents":[
	  {"agent":"claude","quota":{"status":"ok","windows":[{"kind":"weekly_all","percentUsed":20}]}},
	  {"agent":"codex","quota":{"status":"ok","windows":[{"kind":"weekly_all","percentUsed":62}]}},
	  {"agent":"antigravity","quota":{"status":"ok","windows":[{"kind":"session","percentUsed":45},{"kind":"weekly_all","percentUsed":11}]}}]}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	w := newWatcher(&fakeCore{})
	w.Usage = &usage.Reader{Path: p}
	snap, _ := w.build()
	if snap.Usage == nil || snap.CodexUsage == nil || snap.AntigravityUsage == nil {
		t.Fatalf("usage = %v, codex = %v, antigravity = %v", snap.Usage, snap.CodexUsage, snap.AntigravityUsage)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"usage", "codex_usage", "antigravity_usage"} {
		if _, ok := wire[key]; !ok {
			t.Errorf("snapshot JSON missing key %q", key)
		}
	}
	if got := snap.AntigravityUsage.Windows; len(got) != 2 || got[0].Percent != 45 || got[1].Percent != 11 {
		t.Fatalf("AntigravityUsage.Windows = %+v", got)
	}
}

func TestChatAccessOnlyOnSupportedLiveSessions(t *testing.T) {
	// Read the literal keys an older client sees. Decoding a View with
	// the same Go tags that encoded it would miss a wire rename.
	for _, tc := range []struct {
		agent          string
		live, archived bool
		chat, check    string // JSON values, or empty for an omitted field
	}{
		{"claude", true, false, `"interactive"`, ""},
		{"codex", true, false, `"read-only"`, "true"},
		{"opencode", true, false, "", ""},
		{"claude", false, false, "", ""},
		{"codex", false, false, "", ""},
		{"codex", true, true, "", ""},
	} {
		s := sess("demo:a", "/wt/a")
		s.Agent, s.Archived = tc.agent, tc.archived
		core := &fakeCore{sessions: []session.Session{s}, alive: map[string]bool{s.ID: tc.live}}
		check := func(wantCheck string) {
			t.Helper()
			data, err := json.Marshal(Once(core, "", nil))
			if err != nil {
				t.Fatal(err)
			}
			var snapshot struct {
				Views map[string]map[string]json.RawMessage `json:"views"`
			}
			if err := json.Unmarshal(data, &snapshot); err != nil {
				t.Fatal(err)
			}
			view := snapshot.Views[s.ID]
			if view == nil || string(view["chat"]) != tc.chat || string(view["check_chat_reply"]) != wantCheck ||
				view["reply_token"] != nil || view["reply_busy"] != nil || view["actions"] != nil {
				t.Errorf("Watch %+v: want chat=%q check_chat_reply=%q without thread access, got %s", tc, tc.chat, wantCheck, data)
			}
		}
		check(tc.check)
		core.sessions[0].Conversation = &conversation.Reference{Agent: tc.agent, ID: "saved"}
		check("")
	}
}
