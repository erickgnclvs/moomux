package ipc

import (
	"errors"
	"testing"

	"github.com/erickgnclvs/moomux/internal/transcribe"
)

// A core without whisper-cli answers Transcribe with the voice_setup code, so
// a front end can tell "show the setup note" from "this clip failed" without
// matching on the message.
func TestTranscribeSetupErrorCrossesTheWire(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	c, _ := serve(t, &Server{Backend: &fakeBackend{}})
	_, err := c.call("Transcribe", Args{Data: []byte("audio")})
	if !errors.Is(err, transcribe.ErrNotSetUp) {
		t.Fatalf("err = %v, want transcribe.ErrNotSetUp", err)
	}
	if code := codeFor(transcribe.ErrNotSetUp); code != "voice_setup" {
		t.Fatalf("code = %q, want voice_setup: the chat view branches on that string", code)
	}
}
