package ipc

import (
	"errors"
	"slices"
	"testing"

	"github.com/erickgnclvs/moomux/internal/chat"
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

func TestPendingPromptPreviewAndConfirmation(t *testing.T) {
	c, _ := serve(t, &Server{PendingPrompt: func(id, transcript, token string) (chat.PromptPreview, error) {
		if id != "p:a" || transcript != "current" {
			return chat.PromptPreview{}, errors.New("different session")
		}
		switch token {
		case "":
			return chat.PromptPreview{Text: "unsent", Token: "version", StashOnly: true}, nil
		case "version":
			return chat.PromptPreview{}, nil
		default:
			return chat.PromptPreview{}, errors.New("changed")
		}
	}})
	args := Args{ID: "p:a", Transcript: "current"}
	r, err := c.call("PendingPrompt", args)
	if err != nil || r.Text != "unsent" || r.Token != "version" || !r.StashOnly || !r.OK {
		t.Fatalf("preview: %+v, %v", r, err)
	}
	args.Token = "old"
	if _, err := c.call("PendingPrompt", args); err == nil || err.Error() != "changed" {
		t.Fatalf("stale: %v", err)
	}
	args.Token = r.Token
	if r, err := c.call("PendingPrompt", args); err != nil || r.Text != "" || r.Token != "" || !r.OK {
		t.Fatalf("confirm: %+v, %v", r, err)
	}
	c, _ = serve(t, &Server{})
	if _, err := c.call("PendingPrompt", args); err == nil {
		t.Fatal("accepted without handler")
	}
}
