package mail

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	born  = time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	alice = Party{ID: "demo:alice", Agent: "claude", Created: born}
	bob   = Party{ID: "demo:bob", Agent: "codex", Created: born}
)

func newStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Dir: filepath.Join(t.TempDir(), "messages")}
}

func send(t *testing.T, s *Store, from, to Party, body string) Message {
	t.Helper()
	m, err := s.Send(from, to, body, "")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func read(s *Store, p Party, ids ...string) (out []Message, err error) {
	err = s.Read(p, func(m []Message) error { out = m; return nil }, ids...)
	return out, err
}

func TestLifecycle(t *testing.T) {
	s := newStore(t)
	m := send(t, s, alice, bob, "secret plan")
	if w := s.Waiting(); len(w) != 1 || !w[0].Same(bob) {
		t.Fatalf("Waiting = %v", w)
	}
	// A failed hand-over leaves the message for the next attempt.
	if _, err := s.Notify(bob, func(string) error { return errors.New("offline") }); err == nil {
		t.Fatal("Notify hid the failure")
	}
	var notice string
	if ok, err := s.Notify(bob, func(n string) error { notice = n; return nil }); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if strings.Contains(notice, "secret plan") || !strings.Contains(notice, "demo:alice (claude)") {
		t.Fatalf("notice must name the sender and never quote the body: %q", notice)
	}
	if ok, _ := s.Notify(bob, func(string) error { t.Fatal("announced twice"); return nil }); ok {
		t.Fatal("nothing was left to announce")
	}
	if got, _ := s.Get(m.ID); got.Notified.IsZero() || !got.Read.IsZero() {
		t.Fatalf("notified is not read: %+v", got)
	}
	if _, err := read(s, alice, m.ID); err == nil {
		t.Fatal("the sender marked the recipient's message read")
	}
	if got, err := read(s, bob); err != nil || len(got) != 1 || got[0].Body != "secret plan" {
		t.Fatal(got, err)
	}
	if got, _ := s.Get(m.ID); got.Read.IsZero() {
		t.Fatal("not recorded as read")
	}
	if got, _ := read(s, bob); len(got) != 0 {
		t.Fatalf("already read: %v", got)
	}
}

func TestUnreadMessageIsAnnouncedOnceMore(t *testing.T) {
	s := newStore(t)
	m := send(t, s, alice, bob, "hi")
	told := 0
	tell := func() {
		if _, err := s.Notify(bob, func(string) error { told++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	tell()
	tell()
	if told != 1 {
		t.Fatalf("told %d times at once", told)
	}
	m, _ = s.Get(m.ID)
	first := time.Now().Add(-2 * remindAfter).UTC()
	m.Notified = first
	if err := s.write(m); err != nil {
		t.Fatal(err)
	}
	tell()
	tell()
	if m, _ = s.Get(m.ID); told != 2 || !m.Notified.Equal(first) {
		t.Fatalf("told %d times, delivered at %v; want one reminder that keeps the first time", told, m.Notified)
	}
}

func TestReadCommitsOnlyWhatWasShown(t *testing.T) {
	s := newStore(t)
	send(t, s, alice, bob, "hi")
	if err := s.Read(bob, func([]Message) error { return errors.New("broken pipe") }); err == nil {
		t.Fatal("hid the failure")
	}
	if got, _ := read(s, bob); len(got) != 1 {
		t.Fatalf("a message nobody saw left the unread list: %v", got)
	}
}

func TestUnconfirmedNoticeStaysQueuedAndIsRetried(t *testing.T) {
	s := newStore(t)
	id := send(t, s, alice, bob, "hi").ID
	outcome, tries := ErrUnconfirmed, 0
	tell := func() { _, _ = s.Notify(bob, func(string) error { tries++; return outcome }) }
	later := func() {
		m, _ := s.Get(id)
		m.Tried = time.Now().Add(-2 * remindAfter)
		if !m.Notified.IsZero() {
			m.Notified = m.Tried
		}
		if err := s.write(m); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, wantTries, wantNotices int) {
		t.Helper()
		m, _ := s.Get(id)
		if tries != wantTries || m.Notices != wantNotices || (wantNotices == 0) != m.Notified.IsZero() {
			t.Fatalf("%s: %d tries, %+v", when, tries, m)
		}
	}
	tell()
	tell() // too soon to risk a second turn
	check("unconfirmed", 1, 0)
	later()
	outcome = nil
	tell()
	check("confirmed", 2, 1)
	later()
	outcome = ErrUnconfirmed
	tell()
	check("an unconfirmed reminder isn't used up", 3, 1)
	later()
	outcome = nil
	tell()
	check("reminder", 4, 2)
}

func TestQuotaCoversEverySenderAndBrokenFiles(t *testing.T) {
	s := newStore(t)
	for i := range maxWaiting - 1 {
		from := Party{ID: "demo:sender" + string(rune('a'+i%10)), Created: born.Add(time.Duration(i%10) * time.Hour)}
		if err := s.write(Message{ID: fmt.Sprintf("m%09d", i), From: from, To: bob, Body: "x", Sent: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	broken := s.path("broken0000")
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(alice, bob, "one too many", ""); err == nil {
		t.Fatal("the recipient's limit did not hold")
	}
	old := time.Now().Add(-keep - time.Hour)
	if err := os.Chtimes(broken, old, old); err != nil {
		t.Fatal(err)
	}
	s.Prune()
	if _, err := os.Stat(broken); !os.IsNotExist(err) {
		t.Fatal("an old unreadable file was kept")
	}
	send(t, s, alice, bob, "room again")
}

func TestReusedSessionIDGetsNoOldMail(t *testing.T) {
	s := newStore(t)
	send(t, s, alice, bob, "for the first bob")
	later := bob
	later.Created = born.Add(time.Hour)
	if got := s.Unread(later); len(got) != 0 {
		t.Fatalf("a new session inherited %v", got)
	}
}

func TestSendRefuses(t *testing.T) {
	s := newStore(t)
	for name, body := range map[string]string{
		"empty": " \n", "control only": "\x1b\x07", "too long": strings.Repeat("x", MaxBody+1), "not text": "\xff\xfe",
	} {
		if _, err := s.Send(alice, bob, body, ""); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := s.Send(alice, alice, "hi", ""); err == nil {
		t.Error("sent to itself")
	}
	for range maxUnread {
		send(t, s, alice, bob, "again")
	}
	if _, err := s.Send(alice, bob, "one too many", ""); err == nil {
		t.Error("the unread limit did not hold")
	}
	if _, err := read(s, bob); err != nil {
		t.Fatal(err)
	}
	send(t, s, alice, bob, "room again")
}

func TestSendStripsTerminalControls(t *testing.T) {
	m := send(t, newStore(t), alice, bob, "a\x1b[2Jb\r\nc\td\u202e")
	if m.Body != "a[2Jb\nc\td" {
		t.Fatalf("body = %q", m.Body)
	}
}

func TestPrivateAndPruned(t *testing.T) {
	s := newStore(t)
	m := send(t, s, alice, bob, "old")
	for path, want := range map[string]os.FileMode{s.Dir: 0o700, s.path(m.ID): 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s: %v %v, want %v", path, info.Mode().Perm(), err, want)
		}
	}
	m.Sent = time.Now().Add(-keep - time.Hour)
	if err := s.write(m); err != nil {
		t.Fatal(err)
	}
	send(t, s, alice, bob, "new")
	if _, err := s.Get(m.ID); err == nil {
		t.Fatal("an expired message was kept")
	}
	if _, err := s.Get("../../etc"); err == nil {
		t.Fatal("an ID escaped the store")
	}
}

func TestConcurrentNotifyAnnouncesOnce(t *testing.T) {
	s := newStore(t)
	send(t, s, alice, bob, "hi")
	var mu sync.Mutex
	var wg sync.WaitGroup
	calls := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.Notify(bob, func(string) error { mu.Lock(); calls++; mu.Unlock(); return nil })
		}()
	}
	wg.Wait()
	if calls != 1 {
		t.Fatalf("announced %d times", calls)
	}
}

func TestUntilSeesALaterMessage(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	looked := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- s.Until(ctx, func() (bool, error) {
			select {
			case looked <- struct{}{}:
			default:
			}
			return len(s.Unread(bob)) > 0, nil
		})
	}()
	<-looked
	send(t, s, alice, bob, "hi")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSingleHasOneHolder(t *testing.T) {
	s := newStore(t)
	release, ok, err := s.Single("w")
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, ok, _ := s.Single("w"); ok {
		t.Fatal("two holders")
	}
	release()
	if _, ok, _ := s.Single("w"); !ok {
		t.Fatal("not released")
	}
}
