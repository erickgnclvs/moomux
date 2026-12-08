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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/erickgnclvs/moomux/internal/wsl"
)

// ErrNotSetUp means this machine is missing whisper-cli, ffmpeg or the
// model, as opposed to a clip that failed: a front end shows its setup note
// for this one and an error for the rest.
var ErrNotSetUp = errors.New("voice input isn't set up on the computer running moomux")

// ModelURL is where Model comes from: whisper.cpp's own copy on Hugging Face.
const ModelURL = "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.en.bin"

// Model is where the core looks for its speech model, beside moomux's log
// and socket. small.en: English only, about 466 MB, ~2.5s for a 30s clip on
// an M4.
func Model() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "moomux", "models", "ggml-small.en.bin")
}

// Check returns nil when this machine has whisper-cli, ffmpeg and the model
// at model. Otherwise it returns ErrNotSetUp naming everything missing at
// once, then the steps that fix it on this OS, so setting up is one trip.
// Front ends show the text as-is.
func Check(model string) error {
	var missing, pkgs []string
	// The package is called the same in Homebrew and Ubuntu's apt.
	for _, t := range [][2]string{{"whisper-cli", "whisper.cpp"}, {"ffmpeg", "ffmpeg"}} {
		if _, err := exec.LookPath(t[0]); err != nil {
			missing = append(missing, t[0]+" is not installed")
			pkgs = append(pkgs, t[1])
		}
	}
	_, err := os.Stat(model)
	noModel := err != nil
	if noModel {
		missing = append(missing, "no model at "+model)
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s\n\n%s", ErrNotSetUp, strings.Join(missing, "; "), steps(platform(), pkgs, noModel, model))
}

// platform is runtime.GOOS, except "wsl" for Linux under WSL: moomux runs on
// Windows only inside WSL2, so that's where whisper-cli has to be.
func platform() string {
	if wsl.Active() {
		return "wsl"
	}
	return runtime.GOOS
}

// steps says how to install pkgs, and the model if noModel, on platform:
// short plain lines a person can follow from a phone.
func steps(platform string, pkgs []string, noModel bool, model string) string {
	where, install := "in a terminal on the computer running moomux", "sudo apt install "
	switch platform {
	case "darwin":
		where, install = "in a terminal on the Mac running moomux", "brew install "
	case "wsl":
		where = "in the Ubuntu (WSL) terminal on the PC running moomux"
	}
	lines := []string{"To set it up, run this " + where + ":"}
	if len(pkgs) > 0 {
		lines = append(lines, install+strings.Join(pkgs, " "))
	}
	if noModel {
		lines = append(lines, "moomux voice setup")
	}
	if platform == "wsl" && len(pkgs) > 0 {
		lines = append(lines, "", "Install them inside WSL, where moomux runs: it can't use programs installed in Windows.")
	}
	if platform != "darwin" && slices.Contains(pkgs, "whisper.cpp") {
		lines = append(lines, "", "The whisper.cpp apt package needs Ubuntu 26.04 or later. On older Ubuntu, build it instead: https://github.com/erickgnclvs/moomux#voice-input")
	}
	if noModel {
		lines = append(lines, "", "moomux voice setup downloads the speech model (466 MB) to "+model+". Or download it yourself from "+ModelURL+" and save it there.")
	}
	return strings.Join(lines, "\n")
}

// Audio transcribes one clip in any format ffmpeg reads, with the
// whisper.cpp model at model, and returns its text on one line: "" when
// nothing was said.
func Audio(ctx context.Context, model string, audio []byte) (string, error) {
	if err := Check(model); err != nil {
		return "", err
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
	return speech(out), nil
}

// nonSpeech matches whisper's notes on what isn't speech, in any case and
// spacing: [BLANK_AUDIO], [ Silence ], [MUSIC PLAYING], (crickets chirping),
// ♪. ponytail: a spoken aside whisper puts in parentheses goes too; it rarely
// does, and the person edits the text before sending.
var nonSpeech = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)|[♪♫]`)

// speech is whisper-cli's output on one line without its non-speech notes,
// or "" when nothing said is left. A mic held in silence comes back as
// [BLANK_AUDIO]; whisper hears "you" only in digital silence, which a real
// mic never records, and that one is kept because a person can say it.
func speech(out string) string {
	text := strings.Join(strings.Fields(nonSpeech.ReplaceAllString(out, " ")), " ")
	if !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	return text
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
