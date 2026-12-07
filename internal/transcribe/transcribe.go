// Package transcribe turns a voice clip into text on the core's machine, for
// the chat view's mic button: the person edits the text and sends it as an
// ordinary message, so no audio ever reaches the agent.
//
// It shells out to whisper.cpp's whisper-cli, found on PATH the way tmux is.
// whisper-cli reads only wav, flac, mp3 and ogg, and a webview's
// MediaRecorder writes webm/opus or mp4/aac, so ffmpeg converts every clip
// to the 16 kHz mono wav whisper wants first.
package transcribe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrNotSetUp means this machine is missing whisper-cli, ffmpeg or the
// model, as opposed to a clip that failed: a front end shows its setup note
// for this one and an error for the rest.
var ErrNotSetUp = errors.New("voice input isn't set up on the computer running moomux")

// Model is where the core looks for its speech model, beside moomux's log
// and socket. small.en: English only, about 466 MB, ~2.5s for a 30s clip on
// an M4.
func Model() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "moomux", "models", "ggml-small.en.bin")
}

// Audio transcribes one clip in any format ffmpeg reads, with the
// whisper.cpp model at model, and returns its text on one line.
func Audio(ctx context.Context, model string, audio []byte) (string, error) {
	// Everything missing at once, so setting up is one trip, not three.
	var missing []string
	for _, bin := range []string{"whisper-cli", "ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			missing = append(missing, bin+" is not installed")
		}
	}
	if _, err := os.Stat(model); err != nil {
		missing = append(missing, "no model at "+model)
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("%w: %s", ErrNotSetUp, strings.Join(missing, "; "))
	}
	if len(audio) == 0 {
		return "", errors.New("empty recording")
	}

	dir, err := os.MkdirTemp("", "moomux-voice-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	// No extension: ffmpeg sniffs the container, so the client needn't say.
	in, wav := filepath.Join(dir, "clip"), filepath.Join(dir, "clip.wav")
	if err := os.WriteFile(in, audio, 0o600); err != nil {
		return "", err
	}
	if _, err := run(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-i", in, "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav); err != nil {
		return "", fmt.Errorf("could not read the recording: %w", err)
	}
	out, err := run(ctx, "whisper-cli", "-m", model, "-f", wav, "-nt", "-np")
	if err != nil {
		return "", fmt.Errorf("whisper-cli failed: %w", err)
	}
	// ponytail: whisper hears "you" in silence; the person edits before
	// sending, so it isn't filtered here. Try --vad if that grates.
	return strings.Join(strings.Fields(out), " "), nil
}

// run returns cmd's stdout, or an error carrying the first line of its
// stderr: whisper-cli follows its error with the whole usage text.
func run(ctx context.Context, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			return "", errors.New(line)
		}
		return "", err
	}
	return stdout.String(), nil
}
