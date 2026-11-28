package ipc

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
)

func TestStartFreshWire(t *testing.T) {
	c, socket := serve(t, &Server{Backend: &fakeBackend{}})
	hint, err := c.StartFresh("demo:parked", "claude")
	if err != nil || hint != "fresh demo:parked claude" {
		t.Fatalf("StartFresh: %q, %v", hint, err)
	}
	if _, err := c.StartFresh("demo:parked", "live"); err == nil || !strings.Contains(err.Error(), "park it") {
		t.Fatalf("missing ordinary error: %v", err)
	}
	// Swift sends a complete JSON value, not necessarily a newline or EOF.
	conn, err := net.Dial("unix", socket.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(`{"method":"StartFresh","args":{"id":"demo:parked","agent":"opencode"}}`)); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			Hint string `json:"hint"`
		} `json:"result"`
		Err string `json:"err"`
	}
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	if reply.Err != "" || reply.Result.Hint != "fresh demo:parked opencode" {
		t.Fatalf("wire reply: %+v", reply)
	}
}
