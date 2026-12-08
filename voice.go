package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/erickgnclvs/moomux/internal/transcribe"
)

// runVoice implements `moomux voice setup`: download the speech model the
// chat view's mic button needs, then say what else is missing and how to
// install it on this OS, in the same words a front end shows. It installs
// no packages itself: that takes brew or sudo, which are the person's call.
func runVoice(args []string) error {
	if len(args) != 1 || args[0] != "setup" {
		return errors.New("usage: moomux voice setup")
	}
	model := transcribe.Model()
	if _, err := os.Stat(model); err != nil {
		fmt.Printf("Downloading the speech model (466 MB) to %s\n", model)
		if err := download(transcribe.ModelURL, model, os.Stdout); err != nil {
			return fmt.Errorf("could not download the speech model: %w", err)
		}
	}
	if err := transcribe.Check(model); err != nil {
		return err
	}
	fmt.Println("Voice input is ready.")
	return nil
}

// download saves url at path through a ".part" file beside it, so an
// interrupted download never passes for the model. net/http, not curl:
// the same on every OS.
func download(url, path string, progress io.Writer) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	part := path + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	// A body shorter than its Content-Length is an error here, not a
	// truncated model.
	_, err = io.Copy(f, io.TeeReader(resp.Body, &percent{w: progress, total: resp.ContentLength}))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	fmt.Fprintln(progress)
	return os.Rename(part, path)
}

// percent prints how far a download has got, on one line.
type percent struct {
	w                  io.Writer
	total, done, shown int64
}

func (p *percent) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if pc := p.done * 100 / max(p.total, 1); p.total > 0 && pc != p.shown {
		p.shown = pc
		fmt.Fprintf(p.w, "\r%d%%", pc)
	}
	return len(b), nil
}
