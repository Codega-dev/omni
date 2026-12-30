package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// The versions a page has had.

// historyDefault is how many versions wiki.history answers when it is not told,
// and historyMax how many it can be asked for.
const (
	historyDefault = 25
	historyMax     = 100
)

// historyRow is one version of a page in wiki.history's answer.
type historyRow struct {
	backend.HistoryEntry
	// DocVersion is the version the page's front matter gave then, "" for none.
	DocVersion string `json:"doc_version"`
	// PDF names the archived PDF of this version, "" when there is none.
	PDF string `json:"pdf"`
}

// history answers the versions a page has had, newest first, with their diffs,
// and the PDFs the archive holds of it. The page is named by slug or path. Draft
// scopes the read to a draft, whose own saves then come before what was
// published. On the published branch each publish is one version.
//
// Version of a row opens it (wiki.page) and puts it back (wiki.history.restore).
// DocVersion and PDF are looked up only for a page that has a version now or a
// PDF in the archive, since they cost a read of every version.
//
// With rows true it answers for the page page_history.glimmer.go instead: see pastRows.
func (s *server) history(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug  string `json:"slug"`
		Path  string `json:"path"`
		Draft string `json:"draft"`
		Limit int    `json:"limit"`
		Rows  bool   `json:"rows"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var window plugin.Window
	if req.Rows {
		if err := json.Unmarshal(body, &window); err != nil {
			return nil, err
		}
		req.Limit = historyMax
	}
	if strings.TrimSpace(req.Slug) == "" && strings.TrimSpace(req.Path) == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	file, err := resolveFilePath(req.Slug, req.Path)
	if err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	store, err := s.historySource(ctx, file, draft)
	if err != nil {
		return nil, err
	}
	versions, err := capable[backend.Versions](store, backend.CapVersions)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = historyDefault
	}
	entries, err := versions.History(ctx, draft, file, min(limit, historyMax))
	if err != nil {
		return nil, fmt.Errorf("wiki: history %s: %w", file, err)
	}
	snap, err := s.pdfSnapshotOf(ctx, "") // the archive is the published branch's
	if err != nil {
		return nil, fmt.Errorf("wiki: the page archive: %w", err)
	}
	archived := archivedIn(snap.versions, s.archiveFolder(file))
	rows := make([]historyRow, len(entries))
	for i, e := range entries {
		rows[i].HistoryEntry = e
	}
	s.versionRows(ctx, file, rows, archived)
	more := len(rows) > 0 && rows[len(rows)-1].Before != ""
	if req.Rows {
		return json.Marshal(pastRows(rows, archived, more, s.draftNamed(ctx, draft), s.offered(ctx).Edit, window))
	}
	return json.Marshal(struct {
		History []historyRow `json:"history"`
		// More says that the page has older versions than these.
		More bool `json:"more"`
		// Archived are the PDFs the page archive holds of the page, oldest
		// first: what was published, and never changed since.
		Archived []archivedPDF `json:"archived"`
	}{rows, more, archived})
}

// versionRows fills in DocVersion and PDF of the rows of the page at file.
func (s *server) versionRows(ctx context.Context, file string, rows []historyRow, archived []archivedPDF) {
	s.mu.RLock()
	now := s.pages[strings.TrimSuffix(file, ".md")]
	s.mu.RUnlock()
	if s.val == nil || len(archived) == 0 && (now == nil || now.Meta.Version == "") {
		return
	}
	for i := range rows {
		if rows[i].Version == "" {
			continue
		}
		raw, err := s.val.Read(ctx, rows[i].Version)
		if err != nil {
			log.Printf("wiki: history %s: read version %s: %v", file, rows[i].Version, err)
			continue
		}
		rows[i].DocVersion = pageVersion(file, raw)
		rows[i].PDF = archivedVersion(archived, rows[i].Version, rows[i].DocVersion)
	}
}

// archivedVersion names the PDF of a version of a page: one made from that very
// text, and else one of the same front-matter version, as an imported PDF names
// no text. The publish's own comes before one drawn again, and that before an
// imported one; of two alike the newest.
func archivedVersion(archived []archivedPDF, blob, version string) string {
	version = archiveVersion(version)
	rank := func(a archivedPDF) int {
		r := slices.Index([]string{sourceImported, sourceRegen, sourcePublished}, a.Source) + 1
		switch {
		case a.blob != "" && strings.HasPrefix(blob, a.blob):
			return r + 3
		case version != "" && a.Version == version:
			return r
		}
		return 0
	}
	name, best := "", 0
	for _, a := range archived { // oldest first
		if r := rank(a); r > 0 && r >= best {
			name, best = a.Name, r
		}
	}
	return name
}
