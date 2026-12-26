package main

import (
	"context"
	"log"
	"sync"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// pageReads is how many files loadPages reads from the store at once.
const pageReads = 8

// loadPages parses the pages files lists. A file whose version one of have
// carries is not read: that page is taken over, under the listed path, so a
// listing next to a known one costs a read per file that differs. read, when
// set, is told each file that was read, from one goroutine at a time.
//
// **Ensures:** the answer holds the listed paths and no others, whatever have
// holds; a page taken over has the listed version's text. At most pageReads
// reads run at once.
// **On a file that cannot be read or parsed:** it is logged and left out.
// **On a cancelled ctx:** its error and no pages, never a part of them.
// **invariant:** every whole page set, the published one and a draft's, is
// built here.
func loadPages(ctx context.Context, src backend.Reader, files []backend.FileMeta, have map[string]*wikitree.Page, read func(f backend.FileMeta, raw []byte)) (map[string]*wikitree.Page, error) {
	known := make(map[string]*wikitree.Page, len(have))
	for _, p := range have {
		if p.Version != "" {
			known[p.Version] = p
		}
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, pageReads)
		pages = make(map[string]*wikitree.Page, len(files))
	)
	for _, f := range files {
		if p := known[f.Version]; f.Version != "" && p != nil {
			p = p.At(f.Path)
			mu.Lock()
			pages[p.Slug] = p
			mu.Unlock()
			continue
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			raw, err := src.Read(ctx, f.Path)
			if err != nil {
				log.Printf("wiki: read %s: %v", f.Path, err)
				return
			}
			p, err := wikitree.ParsePage(f.Path, raw)
			if err != nil {
				log.Printf("wiki: parse %s: %v", f.Path, err)
				return
			}
			p.Version = f.Version
			mu.Lock()
			defer mu.Unlock()
			pages[p.Slug] = p
			if read != nil {
				read(f, raw)
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pages, nil
}
