package transcribe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The stand-ins use shell builtins only: PATH holds nothing but them.

// fakeFfmpeg stands in for ffmpeg: it refuses anything without AUDIO in it,
// the way the real one refuses bytes it can't decode, and otherwise writes
// its input to its last argument behind a "wav:" marker.
const fakeFfmpeg = `#!/bin/sh
while [ $# -gt 1 ]; do [ "$1" = -i ] && in=$2; shift; done
IFS= read -r data < "$in"
case $data in *AUDIO*) ;; *) echo "Invalid data found when processing input" >&2; exit 1;; esac
printf 'wav:%s' "$data" > "$1"
`

// fakeWhisper stands in for whisper-cli: it prints the file it was given,
// spread over lines with the leading spaces whisper-cli puts on segments,
// and fails unless -m names a file.
const fakeWhisper = `#!/bin/sh
while [ $# -gt 0 ]; do [ "$1" = -m ] && m=$2; [ "$1" = -f ] && f=$2; shift; done
[ -f "$m" ] || { echo "error: no model" >&2; exit 2; }
IFS= read -r data < "$f"
printf '\n %s\n second segment\n' "$data"
`

// tools puts the given stand-ins on a PATH of their own, so the tests run
// the real exec path whether or not ffmpeg and whisper-cli are installed.
func tools(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func model(t *testing.T) string {
	t.Helper()
	m := filepath.Join(t.TempDir(), "ggml-small.en.bin")
	if err := os.WriteFile(m, []byte("model"), 0o644); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAudioRunsTheClipThroughFfmpegThenWhisper(t *testing.T) {
	tools(t, map[string]string{"ffmpeg": fakeFfmpeg, "whisper-cli": fakeWhisper})
	got, err := Audio(context.Background(), model(t), []byte("AUDIO clip"))
	if err != nil {
		t.Fatalf("Audio: %v", err)
	}
	// One line for a message box: whisper-cli's segments joined by a space.
	if want := "wav:AUDIO clip second segment"; got != want {
		t.Fatalf("Audio = %q, want %q", got, want)
	}
}

func TestAudioNamesEverythingThatIsNotSetUp(t *testing.T) {
	tools(t, nil)
	missing := filepath.Join(t.TempDir(), "ggml-small.en.bin")
	_, err := Audio(context.Background(), missing, []byte("AUDIO"))
	if !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("err = %v, want ErrNotSetUp", err)
	}
	for _, want := range []string{"whisper-cli is not installed", "ffmpeg is not installed", missing} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, missing %q", err, want)
		}
	}
}

func TestAudioWithOnlyTheModelMissingSaysJustThat(t *testing.T) {
	tools(t, map[string]string{"ffmpeg": fakeFfmpeg, "whisper-cli": fakeWhisper})
	missing := filepath.Join(t.TempDir(), "ggml-small.en.bin")
	_, err := Audio(context.Background(), missing, []byte("AUDIO"))
	if !errors.Is(err, ErrNotSetUp) || !strings.Contains(err.Error(), missing) ||
		strings.Contains(err.Error(), "not installed") {
		t.Fatalf("err = %v", err)
	}
}

func TestAudioFailuresAreNotSetupErrors(t *testing.T) {
	failing := `#!/bin/sh
echo "whisper_init: failed to load model" >&2
echo "usage: whisper-cli [options]" >&2
exit 3
`
	for _, tc := range []struct {
		name, whisper, audio, want string
	}{
		{"audio ffmpeg can't read", fakeWhisper, "not sound", "Invalid data found when processing input"},
		{"whisper-cli exits non-zero", failing, "AUDIO", "failed to load model"},
		{"no audio at all", fakeWhisper, "", "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools(t, map[string]string{"ffmpeg": fakeFfmpeg, "whisper-cli": tc.whisper})
			_, err := Audio(context.Background(), model(t), []byte(tc.audio))
			if err == nil || errors.Is(err, ErrNotSetUp) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a failure mentioning %q", err, tc.want)
			}
			// whisper-cli follows its error with its whole usage text; only
			// the line that says what went wrong is worth showing.
			if strings.Contains(err.Error(), "usage") {
				t.Fatalf("err = %q carries whisper-cli's usage text", err)
			}
		})
	}
}
