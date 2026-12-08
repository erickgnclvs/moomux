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
	// Then how to fix it on this OS: steps has the per-OS wording.
	for _, want := range []string{"whisper-cli is not installed", "ffmpeg is not installed", missing, "\n\nTo set it up, run this", "install whisper.cpp ffmpeg\nmoomux voice setup"} {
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

func TestAudioDropsWhatIsNotSpeech(t *testing.T) {
	// Real whisper-cli 1.9.6 output with ggml-small.en.bin, for a mic held
	// in silence (room noise), music, beeping and loud noise, then the
	// spellings of the same notes seen in other whisper output.
	for _, tc := range []struct{ said, want string }{
		{"\n [BLANK_AUDIO]\n", ""},
		{"\n (crickets chirping) [BLANK_AUDIO]\n", ""},
		{"\n [MUSIC PLAYING]\n", ""},
		{"\n (electronic beeping)\n", ""},
		{"\n (waves crashing)\n", ""},
		{"\n Can you take a look at the session list? [BLANK_AUDIO]\n", "Can you take a look at the session list?"},
		{" [ Silence ]", ""},
		{" (silence)", ""},
		{" [Music]\n ♪ ♪", ""},
		{" [inaudible] .", ""},
		{" [blank_audio]\n Ship it.\n", "Ship it."},
		// Digital silence: kept, since a person can say it.
		{"\n you\n", "you"},
	} {
		tools(t, map[string]string{"ffmpeg": fakeFfmpeg, "whisper-cli": `#!/bin/sh
printf '%s' "$WHISPER_SAYS"
`})
		t.Setenv("WHISPER_SAYS", tc.said)
		got, err := Audio(context.Background(), model(t), []byte("AUDIO"))
		if err != nil || got != tc.want {
			t.Errorf("whisper said %q: Audio = %q, %v; want %q", tc.said, got, err, tc.want)
		}
	}
}

func TestStepsSayHowToSetUpOnEachOS(t *testing.T) {
	const m = "/home/moo/.local/share/moomux/models/ggml-small.en.bin"
	all := []string{"whisper.cpp", "ffmpeg"}
	for _, tc := range []struct {
		platform string
		pkgs     []string
		noModel  bool
		want     []string
		not      []string
	}{
		{"darwin", all, true, []string{"on the Mac running moomux", "\nbrew install whisper.cpp ffmpeg\nmoomux voice setup\n", m, ModelURL}, []string{"apt", "WSL"}},
		{"linux", all, true, []string{"\nsudo apt install whisper.cpp ffmpeg\nmoomux voice setup\n", "Ubuntu 26.04", ModelURL}, []string{"brew", "WSL"}},
		{"wsl", all, false, []string{"Ubuntu (WSL) terminal", "\nsudo apt install whisper.cpp ffmpeg\n", "inside WSL", "Ubuntu 26.04"}, []string{"moomux voice setup", ModelURL}},
		// ffmpeg is in every Ubuntu: no build note for it alone.
		{"linux", []string{"ffmpeg"}, false, []string{"\nsudo apt install ffmpeg"}, []string{"26.04", "whisper.cpp"}},
		// Only the model: no install line at all.
		{"darwin", nil, true, []string{"running moomux:\nmoomux voice setup\n"}, []string{"brew"}},
	} {
		got := steps(tc.platform, tc.pkgs, tc.noModel, m)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("steps(%s, %v, %v) = %q, missing %q", tc.platform, tc.pkgs, tc.noModel, got, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(got, n) {
				t.Errorf("steps(%s, %v, %v) = %q, should not say %q", tc.platform, tc.pkgs, tc.noModel, got, n)
			}
		}
	}
}
