package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// The archive of published pages.
//
// A controlled page is one with a `version:` in its front matter or with
// signers. The PDF of each version it was published as is a record: it is kept
// in the repository beside the pages, and it never changes. The git plugin
// commits to drafts only, so the PDFs travel with the publish: the gate draws
// them from the pages as they will be published and commits them to the draft
// in one commit of their own, then publishes pinned to that new head.
//
// **invariant:** a publish never changes or deletes anything under pdfDir, and
// no save of anyone ever touches it: the only writes there are the ones a
// publish adds, and each is a file that did not exist before.
// **invariant:** a blob has at most one PDF in the archive, whatever day the
// publish that added it fell on: a page published again with the same bytes
// has the name it already has and adds nothing.

// pdfDir is the repository folder the archives are kept in, and the prefix of
// every path a save is refused for.
const pdfDir = "pdf"

// archiveDate is the day a publish's PDFs are named after, and the archive's
// file name pattern's date part.
const archiveDate = "2006-01-02"

// blobID is how much of a git blob id names a PDF.
const blobID = 12

// archiveKind is a way of writing an archive name that is not the publish's
// own form.
type archiveKind string

const (
	// archiveRegen: the page's PDF was drawn again, so it is not the file the
	// publish drew.
	archiveRegen archiveKind = "regen"
	// archiveImported: the page's PDF was brought in from outside the wiki.
	archiveImported archiveKind = "imported"
)

// archiveName is one PDF the archive holds: the name's parts, and the file's
// path from the repository's root.
type archiveName struct {
	// Page is the page's path below the content folder, without .md, in lower
	// case: the folder the PDF is in.
	Page string `json:"page"`
	// Path is the file's path from the repository's root.
	Path string `json:"path"`
	// Date is the day the publish fell on, as written.
	Date string `json:"date"`
	// Version is the page's front-matter version, cleaned (archiveVersion), ""
	// for a page with no version, and so no `_v` part.
	Version string `json:"version"`
	// Blob is the first 12 hex characters of the page's git blob id as
	// published.
	Blob string `json:"blob"`
	// Kind is "" for the PDF the publish drew, and one of the two forms
	// written by hand beside it.
	Kind archiveKind `json:"kind,omitempty"`
}

// String is the file's name in its folder.
func (a archiveName) String() string {
	name := a.Date
	if a.Version != "" {
		name += "_v" + a.Version
	}
	name += "_" + a.Blob
	if a.Kind != "" {
		name += "_" + string(a.Kind)
	}
	return name + ".pdf"
}

// archivePattern is a name of the archive folder, with its page's path and each
// part captured. It answers all the forms the archive holds: the publish's own,
// and the two written by hand beside it.
var archivePattern = regexp.MustCompile(`^(?P<page>.+)/(\d{4}-\d{2}-\d{2})(?:_v(?P<version>[A-Za-z0-9.]+))?_(?P<blob>[0-9a-f]{12})(?:_(?P<kind>regen|imported))?\.pdf$`)

// parseArchiveName reads a name of the archive folder, from the page's path
// below the content folder down.
//
// **Ensures:** Page is a clean path with no empty segment, Date is a day,
// Version is cleaned as the rule says, and Blob is 12 hex characters.
// **On anything else:** an error naming the name.
func parseArchiveName(name string) (archiveName, error) {
	a := archiveName{Path: name}
	m := archivePattern.FindStringSubmatch(name)
	if m == nil {
		return a, fmt.Errorf("wiki: %q is not a name of the page archive", name)
	}
	a.Page, a.Date = m[1], m[2]
	if _, err := time.Parse(archiveDate, a.Date); err != nil {
		return a, fmt.Errorf("wiki: %q is not a name of the page archive: %s is not a day", name, a.Date)
	}
	a.Version, a.Blob, a.Kind = archiveVersion(m[3]), m[4], archiveKind(m[5])
	if strings.Contains(a.Page, "//") || path.Clean(a.Page) != a.Page {
		return a, fmt.Errorf("wiki: %q is not a name of the page archive", name)
	}
	return a, nil
}

// archiveVersion is a page's front-matter version as it goes into a name:
// every character outside [A-Za-z0-9.] becomes "-", and each dot-separated part
// that is all digits loses its leading zeros. With nothing left there is no
// version, and so no `_v` part either.
func archiveVersion(version string) string {
	parts := strings.Split(strings.TrimSpace(version), ".")
	for i, part := range parts {
		if trimmed := strings.TrimLeft(part, "0"); trimmed != "" {
			parts[i] = trimmed
		} else {
			parts[i] = "0"
		}
	}
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.':
			return r
		default:
			return '-'
		}
	}, strings.Join(parts, "."))
	return strings.Trim(clean, ".")
}

// archiveOf names the PDF of the page at file, whose markdown is raw as it will
// be published, and whose git blob id is blob ("" when it is not known).
//
// **Requires:** date is the publish's day, as YYYY-MM-DD.
func archiveOf(file string, raw []byte, blob, date string) (archiveName, error) {
	a := archiveName{Date: date, Blob: truncate(blob, blobID)}
	rest := strings.TrimSuffix(strings.TrimPrefix(file, "./"), ".md")
	if dir := strings.Trim(s.signs.scope.ContentDir, "/"); dir != "" && dir != "." {
		if head, tail, ok := strings.Cut(rest, dir+"/"); ok {
			rest = head + tail
		}
	}
	if rest == "" {
		return archiveName{}, fmt.Errorf("wiki: %s is not a page of the repository", file)
	}
	a.Page = strings.ToLower(path.Clean(rest))
	a.Version = archiveVersion(pageVersion(raw))
	a.Path = path.Join(pdfDir, a.Page, a.String())
	return a, nil
}

// truncate is s up to n bytes; a blob id is hex, so it is also n characters.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// pageVersion is the front-matter `version:` as written, "" for none.
func pageVersion(raw []byte) string {
	parts, ok := frontmatter.Split(raw)
	if !ok {
		return ""
	}
	var keys struct {
		Version any `yaml:"version"`
	}
	if err := yaml.Unmarshal([]byte(parts.Block), &keys); err != nil {
		return ""
	}
	switch v := keys.Version.(type) {
	case string:
		return v
	case int, int64, float64:
		return fmt.Sprint(v)
	}
	return ""
}

// archiveRequest is the part of wiki.pdf's request that asks for the PDF the
// archive holds of a page.
type archiveRequest struct {
	Path string `json:"path"`
	// Archived is the name of one of them, checked against the rule of the
	// archive before anything is read; "" asks for the newest.
	Archived string `json:"archived"`
}

// archivePDFs are every PDF the archive holds, by the page's path below the
// content folder in lower case. A name that is not one of the forms is logged
// and left out, never read.
func (s *server) archivePDFs(ctx context.Context) (map[string][]archiveName, error) {
	out := map[string][]archiveName{}
	add := func(list []backend.FileMeta) {
		for _, f := range list {
			rest, ok := strings.CutPrefix(f.Path, pdfDir+"/")
			if !ok || strings.Contains(rest, "/../") {
				continue
			}
			name, err := parseArchiveName(rest)
			if err != nil {
				log.Printf("wiki: the page archive holds %s, which is not a name of it: %v", f.Path, err)
				continue
			}
			name.Path = f.Path
			out[name.Page] = append(out[name.Page], name)
		}
	}
	if lister, ok := s.src.(pdfLister); ok {
		listing, err := lister.Listing(ctx)
		if err != nil {
			return nil, err
		}
		add(listing.Assets)
		return out, nil
	}
	files, err := s.src.List(ctx)
	if err != nil {
		return nil, err
	}
	add(files)
	return out, nil
}

// archivedOf is the archive's PDFs of the page at file, oldest first.
func (s *server) archivedOf(ctx context.Context, file string) ([]archiveName, error) {
	all, err := s.archivePDFs(ctx)
	if err != nil {
		return nil, err
	}
	page := strings.ToLower(strings.TrimSuffix(file, ".md"))
	out := slices.Clone(all[page])
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

// archivedPDFOf is the PDF of the page at file that wiki.pdf answers with, nil
// when the archive holds none of it. The name asked for is checked against the
// rule of the archive before anything is read.
func (s *server) archivedPDFOf(ctx context.Context, snap *pdfSnapshot, file, asked string) ([]byte, *archiveName, error) {
	held, err := s.archivedOf(ctx, file)
	if err != nil {
		return nil, nil, err
	}
	if len(held) == 0 {
		return nil, nil, nil
	}
	// The page's own PDF is never answered as one the archive holds: a request
	// for the page alone draws it.
	for i := range held {
		if path.Base(held[i].Path) == file {
			held = append(held[:i], held[i+1:]...)
			break
		}
	}
	name := &held[len(held)-1] // the newest publish
	if want := strings.TrimSpace(asked); want != "" {
		a, err := parseArchiveName(want)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %s", errArchiveName, want)
		}
		file := path.Join(pdfDir, a.Page, a.String())
		for i := range held {
			if held[i].Path == file {
				name = &held[i]
				break
			}
		}
		if name.Path != file {
			return nil, nil, fmt.Errorf("wiki: %s is not in the page archive of %s", want, file)
		}
	}
	data, err := snap.read(ctx, name.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("wiki: read the archived PDF of %s: %w", file, err)
	}
	return data, name, nil
}

// archivePDF draws the PDF of a page as it will be published.
//
// **Requires:** raw is the page's markdown as it will reach trunk, with the
// `signed:` key the gate wrote; blob is its git blob id, for reading the
// pictures it shows.
// **Ensures:** the document carries the page's signature table.
// **On a page that cannot be read or drawn:** an error, and nothing written.
func (s *server) archivePDF(ctx context.Context, file string, raw []byte, blob string) ([]byte, error) {
	page, err := wikitree.ParsePage(file, raw)
	if err != nil {
		return nil, fmt.Errorf("wiki: read %s: %w", file, err)
	}
	p := &wikitree.Page{Slug: page.Slug, Path: file, Meta: page.Meta, Body: page.Body, Version: blob}
	snap := &pdfSnapshot{
		store: s.src, versions: map[string]string{file: blob}, raw: map[string][]byte{file: raw},
		loaded: map[string]*wikitree.Page{file: p},
	}
	if blob != "" {
		snap.pinned = s.src
	}
	sel := &pdfSelection{source: "page:" + file, head: file, title: pdfTitle(p)}
	if _, lang := s.languageFolder(file + "/"); lang != "" {
		sel.lang = lang
	}
	if sel.lang == "" {
		sel.lang = s.signs.scope.DefaultLanguage
	}
	doc, err := s.pdfDocument(ctx, snap, sel, []pdf.Page{{Level: 1, Title: sel.title, Place: file, Markdown: string(p.Body)}})
	if err != nil {
		return nil, err
	}
	if err := s.pdfFill(ctx, snap, sel, &doc, time.Now()); err != nil {
		return nil, err
	}
	draw := s.drawPDF
	if draw == nil {
		draw = pdf.Render
	}
	data, err := draw(ctx, doc)
	if err != nil {
		return nil, fmt.Errorf("wiki: draw the PDF of %s: %w", file, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("wiki: draw the PDF of %s: nothing came back", file)
	}
	return data, nil
}

// archivePlan is what a publish adds to the archive: one commit to the draft,
// pinned to head, of writes the draft does not hold.
type archivePlan struct {
	// head is the draft commit the commit must be made on.
	head string
	// ops are the PDFs to add, each a file the draft does not hold then.
	ops []backend.CommitOp
}

// archivePages are the PDFs a publish of t adds to the archive: one for each
// controlled page of the default language whose markdown changes. A page whose
// blob already has a PDF adds nothing, and a page that goes has no PDF of its
// own.
//
// **Requires:** t is a draft and the published pages read at the same two
// commits, and every `signed:` key the pages need is already written in it.
// **Ensures:** every op writes a file the draft does not hold; nothing is
// drawn for a page the archive already has.
// **On a PDF that cannot be drawn:** an error; the caller writes nothing.
func (s *server) archivePages(ctx context.Context, t draftTrees, head string) (archivePlan, error) {
	plan := archivePlan{head: head}
	have, err := s.archivePDFs(ctx)
	if err != nil {
		return plan, fmt.Errorf("wiki: read the page archive: %w", err)
	}
	// Every blob with a PDF in the archive, from any page: the same bytes under
	// another path are the same record.
	held := map[string]bool{}
	for _, list := range have {
		for _, n := range list {
			held[n.Blob] = true
		}
	}
	date := time.Now().UTC().Format(archiveDate)
	for _, f := range t.changes.Files {
		if (f.Status != "A" && f.Status != "M") || !strings.HasSuffix(f.Path, ".md") {
			continue
		}
		if !s.signs.scope.Covers(f.Path) || held[f.Version] {
			continue
		}
		page, err := s.pageCopy(ctx, f.Version)
		if err != nil {
			return plan, fmt.Errorf("wiki: read %s of draft %s: %w", f.Path, t.draft, err)
		}
		if !page.Exists {
			return plan, fmt.Errorf("wiki: read %s of draft %s: the page is not there", f.Path, t.draft)
		}
		if !controlled(page.Bytes) {
			continue // nobody has to sign it and it has no version
		}
		name, err := archiveOf(f.Path, page.Bytes, f.Version, date)
		if err != nil {
			return plan, err
		}
		if _, ok := t.tree.Files()[name.Path]; ok {
			held[f.Version] = true // the draft holds it already
			continue
		}
		data, err := s.archivePDF(ctx, f.Path, page.Bytes, f.Version)
		if err != nil {
			return archivePlan{}, err
		}
		plan.ops = append(plan.ops, backend.CommitOp{Op: backend.OpWrite, Path: name.Path, Content: data})
		held[f.Version] = true
	}
	return plan, nil
}

// controlled reports whether a page's markdown is a controlled page: it names
// signers, or it has a `version:`.
func controlled(raw []byte) bool {
	parts, ok := frontmatter.Split(raw)
	if !ok {
		return false
	}
	var keys struct {
		Version    any   `yaml:"version"`
		Signatures []any `yaml:"signatures"`
		Signed     any   `yaml:"signed"`
	}
	if err := yaml.Unmarshal([]byte(parts.Block), &keys); err != nil {
		return false
	}
	if s, ok := keys.Version.(string); ok && strings.TrimSpace(s) != "" {
		return true
	}
	return len(keys.Signatures) > 0 || keys.Signed != nil
}

// archiveCommit makes the plan's one commit to the draft, pinned to the head
// it read, and re-reads the draft after it: a plan whose files are all in the
// draft already adds nothing, so a publish that stopped before the commit was
// made finds nothing left to do, and never a second PDF for a blob.
//
// **Ensures:** nil means every op of the plan is in the draft.
// **On a save that landed first:** the moved answer.
func (s *server) archiveCommit(ctx context.Context, run *publishRun, plan archivePlan) (*publishOutcome, error) {
	if len(plan.ops) == 0 {
		return nil, nil
	}
	ch, err := s.gate.Changes(ctx, run.draft)
	if err != nil {
		return nil, fmt.Errorf("wiki: publish draft %s: the page archive: %w", run.draft, err)
	}
	if ch.Head != plan.head {
		// The draft moved under the plan, so it is drawn again from what it
		// holds now.
		return &publishOutcome{Status: statusMoved, Draft: run.draft, Head: ch.Head}, nil
	}
	var ops []backend.CommitOp
	names := make([]string, 0, len(plan.ops))
	for _, op := range plan.ops {
		ops = append(ops, op)
		names = append(names, op.Path)
	}
	if len(ops) == 0 {
		return nil, nil
	}
	return s.gateCommit(ctx, run, plan.head, backend.CommitRequest{
		Message: "Keep the published pages of " + strings.Join(names, ", "), Ops: ops,
	})
}

// archiveErrs are the errors of the archive.
var (
	// errArchiveName is what a name that is not one of the forms answers.
	errArchiveName = errors.New("wiki: not a name of the page archive")
)

// isArchived reports whether a path is in the archive folder: the folder
// itself, or anything below it. A publish never changes or deletes one, and no
// save of anyone ever touches one.
//
// **Ensures:** the answer is true only for a clean repo-relative path under
// pdfDir: "pdfx.md" and "content/pdf.md" are not in the archive.
func isArchived(p string) bool {
	rest, ok := strings.CutPrefix(p, pdfDir)
	if !ok {
		return false
	}
	if rest == "" || rest == "/" {
		return true
	}
	tail, ok := strings.CutPrefix(rest, "/")
	if !ok || tail == "" {
		return false
	}
	for _, seg := range strings.Split(tail, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// errArchiveSave refuses a save that touches the archive.
func errArchiveSave(file string) error {
	return plugin.Refusef(plugin.CodeNotAllowed,
		"wiki: save: %s is in the page archive: it is a record of what was published, and a publish alone writes it", file)
}
