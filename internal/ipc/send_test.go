package ipc

import (
	"errors"
	"slices"
	"testing"
)

// The chat's composer, menu and Stop buttons reach the session's pane
// through these methods; the core's answer, ok or the reason it refused,
// crosses the wire as is.
func TestSendPromptAndKeys(t *testing.T) {
	var got []string
	srv := &Server{
		SendPrompt: func(id, prompt string) error { got = append(got, id+" "+prompt); return nil },
		SendText:   func(id, key, text string) error { got = append(got, id+" "+key+" "+text); return nil },
		Interrupt: func(id string) error {
			if id == "p:idle" {
				return errors.New("nothing to stop: Claude isn't working")
			}
			got = append(got, id+" stop")
			return nil
		},
		SendKeys: func(id string, keys []string) error {
			if slices.Contains(keys, "x") {
				return errors.New("key \"x\" isn't one a menu takes")
			}
			got = append(got, id+" "+keys[0]+keys[1])
			return nil
		},
	}
	c, _ := serve(t, srv)
	if r, err := c.call("SendPrompt", Args{ID: "p:a", Prompt: "hi"}); err != nil || !r.OK {
		t.Fatalf("SendPrompt = %+v, %v", r, err)
	}
	if r, err := c.call("SendKeys", Args{ID: "p:a", Keys: []string{"2", "Tab"}}); err != nil || !r.OK {
		t.Fatalf("SendKeys = %+v, %v", r, err)
	}
	if _, err := c.call("SendKeys", Args{ID: "p:a", Keys: []string{"x"}}); err == nil || err.Error() != "key \"x\" isn't one a menu takes" {
		t.Fatalf("refusal = %v", err)
	}
	if r, err := c.call("SendText", Args{ID: "p:a", Key: "3", Text: "2 days"}); err != nil || !r.OK {
		t.Fatalf("SendText = %+v, %v", r, err)
	}
	if r, err := c.call("Interrupt", Args{ID: "p:a"}); err != nil || !r.OK {
		t.Fatalf("Interrupt = %+v, %v", r, err)
	}
	if _, err := c.call("Interrupt", Args{ID: "p:idle"}); err == nil || err.Error() != "nothing to stop: Claude isn't working" {
		t.Fatalf("Interrupt refusal = %v", err)
	}
	if !slices.Equal(got, []string{"p:a hi", "p:a 2Tab", "p:a 3 2 days", "p:a stop"}) {
		t.Fatalf("calls = %q", got)
	}
	c, _ = serve(t, &Server{})
	if _, err := c.call("SendPrompt", Args{ID: "p:a", Prompt: "hi"}); err == nil {
		t.Fatal("a server without the hook sent")
	}
	if _, err := c.call("SendText", Args{ID: "p:a", Key: "3", Text: "hi"}); err == nil {
		t.Fatal("a server without the hook typed")
	}
	if _, err := c.call("Interrupt", Args{ID: "p:a"}); err == nil {
		t.Fatal("a server without the hook interrupted")
	}
}
