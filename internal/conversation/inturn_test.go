package conversation

import (
	"os"
	"os/exec"
	"testing"
)

func TestClaudeRecordInTurn(t *testing.T) {
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		status string
		pid    int
		want   bool
	}{
		{"busy", os.Getpid(), true},
		{"waiting", os.Getpid(), true},
		{"", os.Getpid(), true}, // a Claude that records no status
		{"idle", os.Getpid(), false},
		{"shell", os.Getpid(), false},
		{"busy", gone.Process.Pid, false}, // killed: its record still says busy
		{"busy", 0, false},
	} {
		if got := (ClaudeRecord{Status: c.status, PID: c.pid}).InTurn(); got != c.want {
			t.Errorf("status %q pid %d: InTurn = %v", c.status, c.pid, got)
		}
	}
}
