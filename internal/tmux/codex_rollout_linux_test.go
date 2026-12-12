package tmux

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
)

// Exercise the host's iproute2 formatting against real kernel socket inodes.
// Unlike a listener, a connected stream has a peer in both directions.
func TestCodexLinuxConnectedStream(t *testing.T) {
	if _, err := exec.LookPath("ss"); err != nil {
		t.Skip("ss unavailable")
	}
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(pair[0])
	defer syscall.Close(pair[1])
	endpoint := func(fd int) []string {
		name, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
		if err != nil {
			t.Fatal(err)
		}
		return codexFiles("codex", []string{name}).sockets
	}
	a, b := endpoint(pair[0]), endpoint(pair[1])
	out, err := exec.Command("ss", "-xHn").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !hasCommonSocket(linuxPeers(string(out), a), b) || !hasCommonSocket(linuxPeers(string(out), b), a) {
		t.Fatal("connected UNIX socket inodes were not paired")
	}
}
