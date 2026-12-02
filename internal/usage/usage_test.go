package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 9, 30, 19, 30, 0, 0, time.UTC)

const sample = `{
  "schema": 3,
  "generatedAt": "2026-09-30T19:25:03Z",
  "agents": [
  { "agent": "codex", "quota": { "status": "ok", "windows": [{ "kind": "session", "percentUsed": 99 }] } },
  { "agent": "claude", "quota": {
    "status": "ok",
    "updatedAt": "2026-09-30T19:24:44Z",
    "windows": [
      { "kind": "session", "percentUsed": 40, "resetsAt": "2026-09-30T21:49:59Z" },
      { "kind": "weekly_all", "percentUsed": 80, "resetsAt": "2026-10-02T13:59:59Z" },
      { "kind": "weekly_scoped", "model": "Fable", "percentUsed": 95 },
      { "kind": "weekly_scoped", "percentUsed": 79.9 },
      { "kind": "weekly_scoped", "percentUsed": 79.4 },
      { "kind": "monthly_extra", "percentUsed": 0 }
    ],
    "spend": { "x": 1 }
  },
  "tokens": {} }
  ]
}`

func read(t *testing.T, body string) *Usage {
	t.Helper()
	u, _ := readWhy(t, body)
	return u
}

func readWhy(t *testing.T, body string) (*Usage, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "usage.json")
	if body != "" {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return (&Reader{Path: p}).Read(now)
}

func TestOmitted(t *testing.T) {
	for name, c := range map[string]struct{ body, why string }{
		"no file":   {"", NotInstalled},
		"bad json":  {"{not json", Unreadable},
		"schema 2":  {strings.Replace(sample, `"schema": 3`, `"schema": 2`, 1), Unsupported},
		"no agents": {`{"schema": 3, "generatedAt": "2026-09-30T19:25:03Z", "agents": []}`, NoClaude},
		"no claude": {strings.Replace(sample, `"agent": "claude"`, `"agent": "gemini"`, 1), NoClaude},
		"no quota":  {`{"schema": 3, "generatedAt": "2026-09-30T19:25:03Z", "agents": [{"agent": "claude"}]}`, NoClaude},
		"idle": {strings.Replace(sample, `"status": "ok",
    "updatedAt"`, `"status": "idle",
    "updatedAt"`, 1), NoClaude},
		"unknown status": {strings.Replace(sample, `"status": "ok",
    "updatedAt"`, `"status": "rateLimited",
    "updatedAt"`, 1), NoClaude},
	} {
		if u, why := readWhy(t, c.body); u != nil || why != c.why {
			t.Errorf("%s: got %+v, %q; want omitted, %q", name, u, why, c.why)
		}
	}
	// A path that exists but can't be read as a file.
	if u, why := (&Reader{Path: t.TempDir()}).Read(now); u != nil || why != Unreadable {
		t.Errorf("directory: got %+v, %q; want omitted, %q", u, why, Unreadable)
	}
	if _, why := readWhy(t, sample); why != "" {
		t.Errorf("served usage has reason %q, want none", why)
	}
}

func TestWire(t *testing.T) {
	u := read(t, sample)
	if u == nil || u.Status != "ok" || u.UpdatedAt != "2026-09-30T19:24:44Z" {
		t.Fatalf("got %+v", u)
	}
	want := []Window{
		{Kind: "session", Name: "5h", Percent: 40, ResetsAt: "2026-09-30T21:49:59Z", Level: "ok", Headline: true},
		{Kind: "weekly_all", Name: "Week", Percent: 80, ResetsAt: "2026-10-02T13:59:59Z", Level: "warn", Headline: true},
		{Kind: "weekly_scoped", Name: "Fable", Percent: 95, Level: "critical"},
		{Kind: "weekly_scoped", Name: "Scoped", Percent: 80, Level: "warn"},
		{Kind: "weekly_scoped", Name: "Scoped", Percent: 79, Level: "ok"},
		{Kind: "monthly_extra", Name: "Monthly extra", Percent: 0, Level: "ok"},
	}
	if len(u.Windows) != len(want) {
		t.Fatalf("windows = %+v", u.Windows)
	}
	for i := range want {
		if u.Windows[i] != want[i] {
			t.Errorf("window %d = %+v, want %+v", i, u.Windows[i], want[i])
		}
	}
	b, _ := json.Marshal(u.Windows[2])
	if strings.Contains(string(b), "resets_at") {
		t.Errorf("absent resetsAt should be omitted: %s", b)
	}
}

func TestStale(t *testing.T) {
	old := strings.Replace(sample, "2026-09-30T19:25:03Z", "2026-09-30T19:14:59Z", 1)
	u := read(t, old)
	if u == nil || u.Status != "stale" || len(u.Windows) != 6 {
		t.Fatalf("got %+v, want stale with windows", u)
	}
	// 15m exactly is still fresh.
	if u := read(t, strings.Replace(sample, "2026-09-30T19:25:03Z", "2026-09-30T19:15:00Z", 1)); u.Status != "ok" {
		t.Errorf("at 15m: %q, want ok", u.Status)
	}
	// Stale is re-evaluated on an unchanged file.
	p := filepath.Join(t.TempDir(), "usage.json")
	os.WriteFile(p, []byte(sample), 0o644)
	r := &Reader{Path: p}
	if s := first(r.Read(now)).Status; s != "ok" {
		t.Fatalf("first read %q", s)
	}
	if s := first(r.Read(now.Add(time.Hour))).Status; s != "stale" {
		t.Errorf("an hour later on the same file: %q, want stale", s)
	}
}

func TestSignedOut(t *testing.T) {
	u := read(t, `{"schema":3,"generatedAt":"2026-09-30T19:25:03Z","agents":[{"agent":"claude","quota":{"status":"signedOut","windows":[]}}]}`)
	if u == nil || u.Status != "signed_out" || u.Windows == nil || len(u.Windows) != 0 {
		t.Fatalf("got %+v", u)
	}
	b, _ := json.Marshal(u)
	if string(b) != `{"status":"signed_out","windows":[]}` {
		t.Errorf("wire = %s", b)
	}
}

func TestRereadsOnMtime(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.json")
	os.WriteFile(p, []byte(sample), 0o644)
	r := &Reader{Path: p}
	if first(r.Read(now)) == nil {
		t.Fatal("first read nil")
	}
	os.WriteFile(p, []byte(strings.Replace(sample, `"status": "ok",
    "updatedAt"`, `"status": "failed",
    "updatedAt"`, 1)), 0o644)
	os.Chtimes(p, now, now.Add(time.Minute))
	if s := first(r.Read(now)).Status; s != "failed" {
		t.Errorf("after rewrite: %q, want failed", s)
	}
	os.Remove(p)
	if u, why := r.Read(now); u != nil || why != NotInstalled {
		t.Errorf("after delete: %+v, %q; want omitted, %q", u, why, NotInstalled)
	}
}

func first(u *Usage, _ string) *Usage { return u }

func TestCodexAndLocalTokens(t *testing.T) {
	body := `{"schema":3,"generatedAt":"2026-09-30T19:25:03Z","agents":[{"agent":"claude","quota":{"status":"idle"}},{"agent":"codex","quota":{"status":"ok","windows":[{"kind":"weekly_all","percentUsed":62},{"kind":"codex_scoped","model":"Spark weekly","percentUsed":90}]},"tokens":{"updatedAt":"2026-09-30T19:25:03Z","windowDays":30,"days":[{"usage":{"input":100,"output":20,"cacheRead":50,"cacheWrite":5}}]}}]}`
	p := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	r := &Reader{Path: p}
	if u, _ := r.Read(now); u != nil {
		t.Fatalf("idle Claude = %+v", u)
	}
	u, why := r.ReadAgent(now, "codex")
	if why != "" || u == nil || len(u.Windows) != 2 || !u.Windows[0].Headline || u.Windows[1].Name != "Spark weekly" || u.Tokens == nil || u.Tokens.Input != 100 || u.Tokens.CacheRead != 50 {
		t.Fatalf("Codex = %+v, %q", u, why)
	}
	if u, _ = r.ReadAgent(now.Add(time.Hour), "codex"); u.Status != "stale" {
		t.Fatalf("stale = %+v", u)
	}
}

func TestLimitResetsWire(t *testing.T) {
	body := `{"schema":3,"generatedAt":"2026-09-30T19:25:03Z","agents":[
		{"agent":"claude","quota":{"status":"ok","limitResets":{"availableCount":2,"redeemableCount":0,
			"cooldownUntil":"2026-09-30T20:00:00Z","grants":[{"name":"Full reset","count":2,
			"expiresAt":"2026-10-03T14:00:00Z","windows":["five_hour","seven_day"],"isRedeemable":false}]}}},
		{"agent":"codex","quota":{"status":"failed","limitResets":{"availableCount":1}}},
		{"agent":"empty","quota":{"status":"ok","limitResets":{"availableCount":0,"grants":[]}}},
		{"agent":"legacy","quota":{"status":"ok"}},
		{"agent":"signed-out","quota":{"status":"signedOut","limitResets":{"availableCount":2}}}
	]}`
	p := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Reader{Path: p}
	for _, tc := range []struct {
		agent, status, want string
		age                 time.Duration
	}{
		{"claude", "ok", `{"available_count":2,"redeemable_count":0,"grants":[{"name":"Full reset","count":2,"expires_at":"2026-10-03T14:00:00Z","windows":["five_hour","seven_day"],"is_redeemable":false}],"cooldown_until":"2026-09-30T20:00:00Z"}`, 0},
		{"codex", "failed", `{"available_count":1}`, 0},
		{"codex", "stale", `{"available_count":1}`, time.Hour},
		{"empty", "ok", `{"available_count":0,"grants":[]}`, 0},
		{"legacy", "ok", "", 0},
		{"signed-out", "signed_out", "", 0},
		{"signed-out", "stale", "", time.Hour},
	} {
		u, why := r.ReadAgent(now.Add(tc.age), tc.agent)
		if u == nil || u.Status != tc.status || why != "" {
			t.Fatalf("%s: usage = %+v, reason = %q, want status %q", tc.agent, u, why, tc.status)
		}
		b, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if got := string(wire["limit_resets"]); got != tc.want {
			t.Errorf("%s (%s): limit_resets = %s, want %s", tc.agent, tc.status, got, tc.want)
		}
	}
}

func TestDefaultPathFollowsAgentUsage(t *testing.T) {
	t.Setenv("MOOMUX_USAGE_FILE", "")
	t.Setenv("XDG_DATA_HOME", "/xdg")
	want := "/xdg/agent-usage/usage.json"
	if runtime.GOOS == "darwin" {
		want = "/home/Library/Application Support/AgentUsage/usage.json"
	}
	if got := DefaultPath("/home"); got != want {
		t.Errorf("DefaultPath = %q, want %q", got, want)
	}
	t.Setenv("XDG_DATA_HOME", "")
	if got := DefaultPath("/home"); runtime.GOOS != "darwin" && got != "/home/.local/share/agent-usage/usage.json" {
		t.Errorf("DefaultPath without XDG_DATA_HOME = %q", got)
	}
}
