package chat

import (
	"slices"
	"strings"
)

// Recap carries excerpts from the whole transcript, even when its beginning
// is outside the opening page. Only recorded, successful patches count as edits.
type Recap struct {
	Request string   `json:"request,omitempty"`
	Latest  string   `json:"latest,omitempty"`
	Files   []string `json:"files,omitempty"`
}

func excerpt(text string) string {
	const limit = 280
	text = strings.TrimSpace(text)
	n := 0
	for i := range text {
		if n == limit {
			return text[:i] + "…"
		}
		n++
	}
	return text
}

func (r *Recap) observe(item Item) {
	if item.Kind == "text" {
		if item.Role == "user" && r.Request == "" {
			r.Request = excerpt(item.Text)
		}
		if item.Role == "assistant" {
			r.Latest = excerpt(item.Text)
		}
	}
	if item.Error {
		return
	}
	for _, patch := range item.Patch {
		if patch.File == "" {
			continue
		}
		if i := slices.Index(r.Files, patch.File); i >= 0 {
			r.Files = slices.Delete(r.Files, i, i+1)
		}
		r.Files = append([]string{patch.File}, r.Files...)
		r.Files = r.Files[:min(len(r.Files), 3)]
	}
}

func (r Recap) snapshot() *Recap {
	r.Files = slices.Clone(r.Files)
	return &r
}
