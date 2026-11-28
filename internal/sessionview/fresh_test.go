package sessionview

import (
	"testing"

	"github.com/erickgnclvs/moomux/internal/conversation"
	"github.com/erickgnclvs/moomux/internal/session"
	"github.com/erickgnclvs/moomux/internal/watcher"
)

func TestFreshStateDoesNotFallBackToOldPathLogs(t *testing.T) {
	s := session.Session{ID: "demo:fresh", WorktreePath: "/work",
		Conversation: &conversation.Reference{Agent: "claude", ID: "fresh"}}
	w := &Watcher{
		live:   map[string]watcher.State{s.ID: watcher.Unknown},
		states: map[string]watcher.State{s.WorktreePath: watcher.NeedsInput},
	}
	if got := w.stateOf(s); got != watcher.Unknown {
		t.Fatalf("old conversation state leaked: %s", got)
	}
	w.live[s.ID] = watcher.Working
	if got := w.stateOf(s); got != watcher.Working {
		t.Fatalf("fresh pane state lost: %s", got)
	}
	delete(w.live, s.ID)
	if got := w.stateOf(s); got != watcher.Parked {
		t.Fatalf("parked state lost: %s", got)
	}
}
