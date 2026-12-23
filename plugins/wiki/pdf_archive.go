package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// The archive of published pages.
//
// A controlled page is one with a `version:` or with signers. The PDF of each
// version of it that is published is a record: it is kept in the repository
// beside the pages, at pdf/<page>/<date>_v<version>_<blob>.pdf, and never
// changes. The git plugin commits to drafts only, so the PDFs travel with the
// publish: the gate draws them from the pages as they will be published, commits
// them to the draft in a commit of their own, and publishes pinned to that.
//
// **invariant:** a publish never changes or deletes a file the published branch
// has under pdfDir, and no save writes or removes anything there.
// **invariant:** a publish adds no PDF for a page and blob that has one already,
// whatever day it was made on.

// pdfDir is the repository folder the archive is kept in.
const pdfDir = "pdf"

// blobDigits is how much of a page's git blob id is in the name of its PDF.
const blobDigits = 12

// How a PDF of the archive came to be, told by its name.
const (
	sourcePublished = "published"
	sourceRegen     = "regen"
	sourceImported  = "imported"
)

// errArchiveName answers a name that is none of the archive's forms.
var errArchiveName = errors.New("wiki: not a name of the page archive")

// isArchived reports whether the repository path p is the archive or in it.
func isArchived(p string) bool { return p == pdfDir || strings.HasPrefix(p, pdfDir+"/") }

// errArchiveSave refuses a save that touches the archive.
func errArchiveSave(file string) error {
	return plugin.Refusef(plugin.CodeNotAllowed,
		"wiki: save: %s is in the page archive: it is a record of what was published, and only a publish adds to it", file)
}

// archivedPDF is one PDF of a page in the archive.
type archivedPDF struct {
	// Name is the file's name in the page's folder.
	Name string `json:"name"`
	// Date and Version are as the name has them, "" when it has none.
	Date    string `json:"date"`
	Version string `json:"version"`
	// Source is sourcePublished, sourceRegen or sourceImported.
	Source string `json:"source"`
	// blob is the start of the page's blob id, "" when the name has none.
	blob string
}

// The archive's three forms of a name: the publish's own, and any file name
// ending in _regen.pdf or _imported.pdf, whose parts are read when it has them.
var (
	publishedName = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?:_v([A-Za-z0-9.-]+))?_([0-9a-f]{12})\.pdf$`)
	otherName     = regexp.MustCompile(`^[^./\\\x00][^/\\\x00]*_(regen|imported)\.pdf$`)
	otherParts    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?:_v([A-Za-z0-9.-]+))?(?:_([0-9a-f]{12}))?_(?:regen|imported)\.pdf$`)
)

// parseArchiveName reads a file name of the archive. It reports false for
// anything else, a path included.
func parseArchiveName(name string) (archivedPDF, bool) {
	a := archivedPDF{Name: name}
	isDay := func(s string) bool { _, err := time.Parse(time.DateOnly, s); return err == nil }
	if m := publishedName.FindStringSubmatch(name); m != nil {
		a.Date, a.Version, a.blob, a.Source = m[1], m[2], m[3], sourcePublished
		return a, isDay(a.Date)
	}
	m := otherName.FindStringSubmatch(name)
	if m == nil {
		return a, false
	}
	a.Source = m[1]
	if p := otherParts.FindStringSubmatch(name); p != nil && isDay(p[1]) {
		a.Date, a.Version, a.blob = p[1], p[2], p[3]
	}
	return a, true
}

// archiveVersion is a front-matter version as it goes into a name: one that is
// all digits loses its leading zeros, and every character outside [A-Za-z0-9.]
// becomes "-".
func archiveVersion(v string) string {
	if v != "" && strings.Trim(v, "0123456789") == "" {
		return cmp.Or(strings.TrimLeft(v, "0"), "0")
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' {
			return r
		}
		return '-'
	}, v)
}

// pageVersion is the front matter's version without quotes, "" for none.
func pageVersion(file string, raw []byte) string {
	p, err := wikitree.ParsePage(file, raw)
	if err != nil {
		return ""
	}
	return p.Meta.Version
}

// controlled reports whether a page has a version or signers.
func controlled(file string, raw []byte) bool {
	return pageVersion(file, raw) != "" || sign.ParseRequirement(raw).Status == sign.Required
}

// archiveFolder is the folder of the archive for the page at file: pdfDir, then
// the page's path below the content folder without .md, in lower case.
func (s *server) archiveFolder(file string) string {
	if dir := strings.Trim(s.scope.ContentDir, "/"); dir != "" && dir != "." {
		file = strings.TrimPrefix(file, dir+"/")
	}
	return path.Join(pdfDir, strings.ToLower(strings.TrimSuffix(file, ".md")))
}

// archivePath is where a publish on date keeps the PDF of the page at file
// whose markdown, as published, is raw.
//
// **Requires:** date is YYYY-MM-DD.
func (s *server) archivePath(file string, raw []byte, date string) string {
	name := date
	if v := archiveVersion(pageVersion(file, raw)); v != "" {
		name += "_v" + v
	}
	return path.Join(s.archiveFolder(file), name+"_"+backend.BlobVersion(raw)[:blobDigits]+".pdf")
}

// archivedIn are the archive's PDFs in folder among files (path to version),
// by date and then name. It is never nil.
func archivedIn(files map[string]string, folder string) []archivedPDF {
	out := []archivedPDF{}
	for p := range files {
		name, ok := strings.CutPrefix(p, folder+"/")
		if !ok || strings.Contains(name, "/") {
			continue
		}
		if a, ok := parseArchiveName(name); ok {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b archivedPDF) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// hasBlob reports whether folder has a PDF of the page blob starting with blob.
func hasBlob(files map[string]string, folder, blob string) bool {
	return slices.ContainsFunc(archivedIn(files, folder), func(a archivedPDF) bool { return a.blob == blob })
}

// archiveOfPage is the archived PDF of the page at file as files has it: the one
// the publish drew, else one written beside it.
func (s *server) archiveOfPage(files map[string]string, file string) (string, bool) {
	version := files[file]
	if len(version) < blobDigits {
		return "", false
	}
	folder, found := s.archiveFolder(file), ""
	for _, a := range archivedIn(files, folder) {
		if a.blob != version[:blobDigits] {
			continue
		}
		found = path.Join(folder, a.Name)
		if a.Source == sourcePublished {
			break
		}
	}
	return found, found != ""
}

// pdfArchived serves wiki.pdf { path, archived }: that file of the page's
// archive, unchanged. The archive is the published branch's, and a page that has
// gone keeps it.
//
// **On a name that is none of the forms:** errArchiveName, before anything is
// read. **On a page or file that is not there:** errPDFNotFound.
func (s *server) pdfArchived(ctx context.Context, group string, t pdfTarget, exclude []string, name string) ([]byte, error) {
	if _, ok := parseArchiveName(name); !ok {
		return nil, errArchiveName
	}
	page := strings.TrimSpace(t.Path)
	if page == "" || strings.TrimSpace(t.Folder+t.Guide) != "" {
		return nil, errors.New("wiki: an archived PDF is a page's: give its path")
	}
	if len(exclude) > 0 {
		return nil, errPDFExclude
	}
	if _, err := resolvePagePath("", page); err != nil {
		return nil, errPDFNotFound
	}
	snap, err := s.pdfSnapshotOf(ctx, "")
	if err != nil {
		return nil, err
	}
	file := path.Join(s.archiveFolder(page), name)
	if _, ok := snap.versions[file]; !ok {
		return nil, errPDFNotFound
	}
	return s.archiveReply(ctx, group, snap, file)
}

// archiveReply puts the archived PDF at file, unchanged, into group's storage
// and answers it. The stored name is of the file and its bytes, so two pages'
// PDFs of one name never stand for each other.
func (s *server) archiveReply(ctx context.Context, group string, snap *pdfSnapshot, file string) ([]byte, error) {
	if s.pdfs == nil {
		return nil, pdfFailed("store", errors.New("no file storage"))
	}
	data, err := snap.read(ctx, file)
	if err != nil {
		return nil, pdfFailed("read "+file, err)
	}
	filename := fmt.Sprintf("archive-%x.pdf", sha256.Sum256([]byte(file+"\x00"+snap.versions[file])))
	id, found, err := s.pdfs.findPDF(ctx, group, filename)
	if err != nil {
		return nil, pdfFailed("lookup", err)
	}
	if !found {
		if id, err = s.pdfs.storePDF(ctx, group, filename, data); err != nil {
			return nil, pdfFailed("store", err)
		}
	}
	return json.Marshal(pdfReply{FileID: id, Name: path.Base(file), Pages: countPDFPages(data), Bytes: len(data), LeftOut: []string{}})
}

// blobReader reads a pdfSnapshot's files by blob id through the validation
// engine, which lists nothing.
type blobReader func(ctx context.Context, version string) ([]byte, error)

func (r blobReader) ReadVersion(ctx context.Context, version string) ([]byte, error) {
	return r(ctx, version)
}

func (blobReader) Listing(context.Context) (backend.Listing, error) {
	return backend.Listing{}, backend.ErrNotSupported
}

// drawArchive draws the page at file as a publish on date leaves it, with its
// signature table. files is the published branch as it will then be.
func (s *server) drawArchive(ctx context.Context, files map[string]string, file, date string) ([]byte, error) {
	snap := &pdfSnapshot{store: s.src, versions: files, pinned: blobReader(s.val.Read), raw: map[string][]byte{}}
	p, err := snap.page(ctx, file)
	if err != nil {
		return nil, err
	}
	_, lang := s.languageFolder(file)
	sel := &pdfSelection{head: file, title: pdfTitle(p), lang: cmp.Or(lang, s.scope.DefaultLanguage, "en")}
	doc, err := s.pdfDocument(ctx, snap, sel, []pdf.Page{{Level: 1, Title: sel.title, Place: file, Markdown: string(p.Body)}})
	if err != nil {
		return nil, err
	}
	if doc.Year == 0 {
		doc.Year, _ = strconv.Atoi(date[:4])
	}
	if err := s.pdfFill(ctx, snap, sel, &doc, time.Now()); err != nil {
		return nil, err
	}
	return s.drawPDF(ctx, doc)
}

// archiveTouched are the files of the published archive the draft changes or
// deletes, which no publish may do.
func archiveTouched(t draftTrees) []string {
	trunk := t.trunk.Files()
	var out []string
	for _, f := range t.changes.Files {
		if f.Status != "A" && isArchived(f.Path) && trunk[f.Path] != "" && trunk[f.Path] != f.Version {
			out = append(out, f.Path)
		}
	}
	return out
}

// archivePages are the markdown files the draft adds or changes under pdf/.
// The archive holds PDFs and no page, but reload would serve such a file, and
// checkTrees skips the archive, so a publish refuses them instead.
func archivePages(t draftTrees) []string {
	var out []string
	for _, f := range t.changes.Files {
		if f.Status != "D" && isArchived(f.Path) && strings.HasSuffix(strings.ToLower(f.Path), ".md") {
			out = append(out, f.Path)
		}
	}
	return out
}

// archiveGate is the gate's look at the archive in one pass, after the
// signatures: the pages are then as they will be published. Like
// signaturesGate it answers a refusal, or again after one commit to the draft,
// or neither when the archive has everything.
//
// **Requires:** nothing else is left to write to the draft.
// **On a PDF that cannot be drawn:** a refusal with status invalid, and no PDF
// is written.
// A server without a renderer (drawPDF nil) keeps no archive.
func (s *server) archiveGate(ctx context.Context, run *publishRun, t draftTrees, date string) (refused *publishOutcome, again bool, err error) {
	if s.drawPDF == nil {
		return nil, false, nil
	}
	trunk, tree := t.trunk.Files(), t.tree.Files()
	published := map[string]string{}
	maps.Copy(published, trunk)
	for _, f := range t.changes.Files {
		if f.Status == "D" {
			delete(published, f.Path)
		} else {
			published[f.Path] = f.Version
		}
	}

	var ops []backend.CommitOp
	var names []string
	for _, f := range visibleChanges(t.changes) {
		if f.Status == "D" || !strings.HasSuffix(f.Path, ".md") || isArchived(f.Path) ||
			f.Version == trunk[f.Path] || !s.signs.scope.Covers(f.Path) {
			continue
		}
		page, err := s.pageCopy(ctx, f.Version)
		if err != nil {
			return nil, false, fmt.Errorf("wiki: read %s of draft %s: %w", f.Path, run.draft, err)
		}
		if !controlled(f.Path, page.Bytes) {
			continue
		}
		name := s.archivePath(f.Path, page.Bytes, date)
		folder, blob := path.Dir(name), backend.BlobVersion(page.Bytes)[:blobDigits]
		if hasBlob(trunk, folder, blob) || hasBlob(tree, folder, blob) {
			continue
		}
		data, err := s.drawArchive(ctx, published, f.Path, date)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			log.Printf("wiki: publish draft %s: draw the PDF of %s: %v", run.draft, f.Path, err)
			return &publishOutcome{Status: statusInvalid, Draft: run.draft, Head: t.changes.Head, Trunk: t.changes.Trunk,
				Message: "The PDF of " + f.Path + " can't be drawn, so nothing was published."}, false, nil
		}
		mustNotExist := ""
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: name, Content: data, Base: &mustNotExist})
		names = append(names, name)
	}
	for _, op := range s.leftovers(t, published) {
		ops = append(ops, op)
		names = append(names, op.Path)
	}
	if len(ops) == 0 {
		return nil, false, nil
	}
	refused, err = s.gateCommit(ctx, run, t.changes.Head, backend.CommitRequest{
		Message: "Keep the published pages in " + strings.Join(names, ", "), Ops: ops,
	})
	return refused, refused == nil && err == nil, err
}

// leftovers removes the PDFs an earlier publish that stopped left in the draft
// for text that is not what will be published now: the page was edited or signed
// again since, or the published branch has gained that PDF. Only files in the
// publish's own form that the published branch does not have are removed, so no
// record is touched.
func (s *server) leftovers(t draftTrees, published map[string]string) []backend.CommitOp {
	live := map[string]bool{}
	for p, v := range published {
		if strings.HasSuffix(p, ".md") && len(v) >= blobDigits {
			live[s.archiveFolder(p)+"/"+v[:blobDigits]] = true
		}
	}
	trunk := t.trunk.Files()
	var ops []backend.CommitOp
	for _, f := range t.changes.Files {
		if f.Status != "A" || !isArchived(f.Path) || trunk[f.Path] != "" {
			continue
		}
		a, ok := parseArchiveName(path.Base(f.Path))
		if !ok || a.Source != sourcePublished {
			continue
		}
		folder := path.Dir(f.Path)
		if live[folder+"/"+a.blob] && !hasBlob(trunk, folder, a.blob) {
			continue
		}
		version := f.Version
		ops = append(ops, backend.CommitOp{Op: backend.OpRemove, Path: f.Path, Base: &version})
	}
	return ops
}
