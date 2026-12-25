package claudehook

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// display runs the hook as Claude Code does: through sh, payload on stdin.
func display(t *testing.T, home, session, payload string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", displayCommand)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "CLAUDE_CODE_SESSION_ID=" + session}
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) > 0 {
		t.Fatalf("hook: %v, printed %q; it must succeed silently", err, out)
	}
}

func shortLinger(t *testing.T, d time.Duration) {
	t.Helper()
	old := spoolLinger
	spoolLinger = d
	t.Cleanup(func() { spoolLinger = old })
}

func TestDisplayCommandWritesOnlyWhileWatched(t *testing.T) {
	shortLinger(t, 20*time.Millisecond)
	home := filepath.Join(t.TempDir(), "a home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	display(t, home, "s1", "unwatched\n")
	display(t, home, "", "no session\n")
	if _, err := os.Stat(spoolDir(home)); !os.IsNotExist(err) {
		t.Fatalf("an unwatched hook left something behind: %v", err)
	}
	path, release, err := OpenSpool(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := OpenSpool(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	// Another core, alive, with the same conversation open.
	other := filepath.Join(spoolDir(home), "s1."+strconv.Itoa(os.Getppid()))
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	display(t, home, "s1", "one\n")
	display(t, home, "s2", "elsewhere\n")
	release()
	release() // twice is once: the second app still reads
	time.Sleep(3 * spoolLinger)
	display(t, home, "s1", "two\n")
	for _, p := range []string{path, other} {
		if got, err := os.ReadFile(p); err != nil || string(got) != "one\ntwo\n" {
			t.Fatalf("%s = %q, %v", filepath.Base(p), got, err)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("spool mode %v, want 0600", fi.Mode().Perm())
	}
	second()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the spool outlived its last reader")
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("removed another core's spool: %v", err)
	}
}

func TestSpoolSurvivesAReconnect(t *testing.T) {
	shortLinger(t, time.Hour)
	home := t.TempDir()
	path, release, err := OpenSpool(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	display(t, home, "s1", "one\n")
	release()
	display(t, home, "s1", "two\n")
	_, release, err = OpenSpool(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, _ := os.ReadFile(path); string(got) != "one\ntwo\n" {
		t.Fatalf("spool = %q after a reconnect", got)
	}
}

func TestOpenSpoolSweepsDeadCoresAndCapsSize(t *testing.T) {
	shortLinger(t, time.Hour)
	home := t.TempDir()
	done := exec.Command("true")
	if err := done.Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(spoolDir(home), 0o700); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(spoolDir(home), "s9."+strconv.Itoa(done.Process.Pid))
	if err := os.WriteFile(dead, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, release, err := OpenSpool(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatal("a dead core's spool was kept")
	}
	if err := os.Truncate(path, maxSpool+1); err != nil {
		t.Fatal(err)
	}
	_, again, err := OpenSpool(home, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer again()
	if fi, err := os.Stat(path); err != nil || fi.Size() != 0 {
		t.Fatalf("an oversized spool was kept: %v", err)
	}
	if _, _, err := OpenSpool(home, "../escape"); err == nil {
		t.Fatal("a session id with a path in it was accepted")
	}
}

func TestEnsureDisplayHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	before := `{"model":"opus","big":12345678901234567890,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"a && b > c"}]}],"MessageDisplay":[{"hooks":[{"type":"command","command":"mine"}]}]}}`
	if err := os.WriteFile(path, []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDisplayHook(path); err != nil {
		t.Fatal(err)
	}
	once, _ := os.ReadFile(path)
	for _, keep := range []string{`"model": "opus"`, "12345678901234567890", `"a && b > c"`, `"mine"`} {
		if !strings.Contains(string(once), keep) {
			t.Fatalf("lost %s in\n%s", keep, once)
		}
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(once, &s); err != nil {
		t.Fatal(err)
	}
	if g := s.Hooks["MessageDisplay"]; len(g) != 2 || g[1].Hooks[0].Command != displayCommand {
		t.Fatalf("MessageDisplay = %+v", g)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode became %v", fi.Mode().Perm())
	}
	if err := EnsureDisplayHook(path); err != nil {
		t.Fatal(err)
	}
	if twice, _ := os.ReadFile(path); string(twice) != string(once) {
		t.Fatal("a second call changed the file")
	}
	for _, bad := range []string{`{"hooks":`, `null`, `{"hooks":[]}`, `{"hooks":{"MessageDisplay":{}}}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := EnsureDisplayHook(path); err == nil {
			t.Errorf("%s: no error", bad)
		}
		if got, _ := os.ReadFile(path); string(got) != bad {
			t.Errorf("%s was rewritten to %s", bad, got)
		}
	}
}

func TestSupportsDisplay(t *testing.T) {
	for v, want := range map[string]bool{"2.1.152": true, "2.1.151": false, "2.2.0": true, "3.0.0": true, "1.9.999": false, "": false, "2.1": false, "2.1.x": false} {
		if SupportsDisplay(v) != want {
			t.Errorf("SupportsDisplay(%q) = %v", v, !want)
		}
	}
}
