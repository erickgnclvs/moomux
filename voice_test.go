package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownloadSavesTheModelOnlyWhenComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model":
			io.WriteString(w, "ggml model bytes")
		case "/short":
			// Promises more than it sends, like a dropped connection.
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "ggml")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	model := filepath.Join(dir, "models", "ggml-small.en.bin")
	var progress strings.Builder
	if err := download(srv.URL+"/model", model, &progress); err != nil {
		t.Fatalf("download: %v", err)
	}
	if b, _ := os.ReadFile(model); string(b) != "ggml model bytes" {
		t.Fatalf("model = %q", b)
	}
	if !strings.Contains(progress.String(), "100%") {
		t.Errorf("progress = %q, want it to reach 100%%", progress.String())
	}

	for _, path := range []string{"/missing", "/short"} {
		failed := filepath.Join(dir, strings.TrimPrefix(path, "/")+".bin")
		if err := download(srv.URL+path, failed, io.Discard); err == nil {
			t.Errorf("download %s: no error", path)
		}
		// Neither the model nor a leftover .part: Check must still say
		// the model is missing.
		if _, err := os.Stat(failed); err == nil {
			t.Errorf("download %s left a model behind", path)
		}
		if _, err := os.Stat(failed + ".part"); err == nil {
			t.Errorf("download %s left a .part behind", path)
		}
	}
}
