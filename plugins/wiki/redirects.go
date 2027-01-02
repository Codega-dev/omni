package main

import (
	"context"
	"log"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
)

// loadRedirects reads the wiki's redirects (validate.RedirectsFile) from files, those of
// a listing that are no pages. nil when there are none.
//
// **On a file that cannot be read, or lines that are no redirects:** it is logged, and
// the wiki does without them: its pages are there all the same.
func loadRedirects(ctx context.Context, src backend.Reader, files []backend.FileMeta) *validate.Redirects {
	for _, f := range files {
		if f.Path != validate.RedirectsFile {
			continue
		}
		raw, err := src.Read(ctx, f.Path)
		if err != nil {
			log.Printf("wiki: read %s: %v", f.Path, err)
			return nil
		}
		r, problems := validate.ParseRedirects(raw)
		for i, p := range problems {
			if i == 5 {
				log.Printf("wiki: %s: %d more lines are no redirects", f.Path, len(problems)-i)
				break
			}
			log.Printf("wiki: %s", p)
		}
		return r
	}
	return nil
}
