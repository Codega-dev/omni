package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// fakePDFs is an in-memory pdfStore, and the fileStore that reads back what
// it stored.
type fakePDFs struct {
	fileStore                   // nil: a PDF is never staged
	ids       map[string]string // group + "/" + filename → id
	data      map[string][]byte // id → bytes
	finds     int
	stores    map[string]int // group → stores
	names     []string       // stored filenames, in order
	broken    bool           // no link can be made
}

func (f *fakePDFs) findPDF(_ context.Context, group, filename string) (string, bool, error) {
	f.finds++
	id, ok := f.ids[group+"/"+filename]
	return id, ok, nil
}

func (f *fakePDFs) storePDF(_ context.Context, group, filename string, data []byte) (string, error) {
	f.stores[group]++
	f.names = append(f.names, filename)
	id := "file-" + strconv.Itoa(len(f.names))
	f.ids[group+"/"+filename] = id
	f.data[id] = data
	return id, nil
}

func (f *fakePDFs) meta(_ context.Context, id string) (fileMeta, error) {
	return fileMeta{size: int64(len(f.data[id])), confirmed: true}, nil
}

func (f *fakePDFs) fetch(_ context.Context, id string, _ int64) ([]byte, error) {
	return f.data[id], nil
}

func (f *fakePDFs) link(_ context.Context, id string, ttl time.Duration) (string, error) {
	if f.broken {
		return "", errors.New("wiki: no download url")
	}
	return fmt.Sprintf("http://files.example.test/%s?ttl=%s", id, ttl), nil
}

// checkPDFLink proves r's link is to its file and ends when it says, and takes
// it off, so that replies made at different times compare.
func checkPDFLink(t *testing.T, r *pdfReply) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, r.ExpiresAt)
	if left := time.Until(at); err != nil || left <= pdfLinkTTL-time.Minute || left > pdfLinkTTL {
		t.Errorf("the link ends %q, %v", r.ExpiresAt, err)
	}
	if want := fmt.Sprintf("http://files.example.test/%s?ttl=%s", r.FileID, pdfLinkTTL); r.URL != want {
		t.Errorf("the link is %q, want %q", r.URL, want)
	}
	r.URL, r.ExpiresAt = "", ""
}

// pdfGit gives a fakeSource the commit listing the git backend has.
type pdfGit struct {
	*fakeSource
	noBlobs
}

func (g pdfGit) Capabilities() []backend.Capability {
	return append(g.fakeSource.Capabilities(), backend.CapBlobs)
}

func (g pdfGit) Listing(context.Context) (backend.Listing, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := backend.Listing{Head: "head-1"}
	if g.head != "" {
		out.Head = g.head
	}
	for p, file := range g.files {
		meta := backend.FileMeta{Path: p, Version: backend.BlobVersion([]byte(file.content))}
		if wikitree.IsPage(p) {
			out.Pages = append(out.Pages, meta)
		} else {
			out.Assets = append(out.Assets, meta)
		}
	}
	return out, nil
}

const ferryPage = `---
title: Night ferry
version: 1.10
owner: Harbour office
signed:
  - name: "Sam Skipper"
    title: "Skipper"
    signed_at: "2024-05-04T09:00:00Z"
  - name: "Pat Purser"
    title: "Purser"
    signed_at: "2025-03-02T10:00:00Z"
---
The night ferry leaves from the north quay.

![North quay](quay.png)
`

func harbourFiles(t *testing.T) map[string]fakeFile {
	t.Helper()
	files := map[string]fakeFile{}
	for p, content := range map[string]string{
		"content/en/ferry.md":   ferryPage,
		"content/en/quay.png":   string(png1x1(t)),
		"content/en/harbour.md": "---\ntitle: Harbour\n---\nSee [the night ferry](ferry.md).\n",
		"content/en/guide.md": "---\ntitle: Passenger guide\npartial: true\nfooter: Harbour staff only\n---\n" +
			"# At the harbour\nharbour.md\nferry.md\nlost.md\n",
		"content/en/staff.md": "---\ntitle: Staff guide\n---\n# At the harbour\nharbour.md\nferry.md\n",
	} {
		files[p] = fakeFile{content: content, version: backend.BlobVersion([]byte(content))}
	}
	return files
}

// pdfRig is a server over the harbour repository with a "winter" draft. Its
// renderer answers two page objects and keeps every document it drew.
type pdfRig struct {
	s           *server
	main, draft *fakeSource
	pdfs        *fakePDFs
	drawn       []pdf.Document
}

func newPDFRig(t *testing.T) *pdfRig {
	t.Helper()
	r := &pdfRig{
		main:  &fakeSource{files: harbourFiles(t)},
		draft: &fakeSource{files: harbourFiles(t), head: "winter-1"},
		pdfs:  &fakePDFs{ids: map[string]string{}, data: map[string][]byte{}, stores: map[string]int{}},
	}
	r.draft.files["content/en/ferry.md"] = fakeFile{content: strings.Replace(ferryPage, "north quay", "south quay", 1)}
	r.draft.files["content/en/guide.md"] = fakeFile{content: "---\ntitle: Winter guide\n---\nferry.md\n"}
	r.s = &server{
		src:   pdfGit{fakeSource: r.main},
		pdfs:  r.pdfs,
		files: r.pdfs,
		scope: sign.Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en", "de"}},
		gitAt: func(name string) (backend.Store, error) {
			if name != "winter" {
				return nil, errors.New("no worktree at /srv/harbour")
			}
			return pdfGit{fakeSource: r.draft}, nil
		},
	}
	r.s.drawPDF = func(_ context.Context, doc pdf.Document) ([]byte, error) {
		r.drawn = append(r.drawn, doc)
		return fmt.Appendf(nil, "<< /Type /Pages >> << /Type /Page /Parent 2 0 R >> << /Type /Page /Parent 2 0 R >> %d", len(r.drawn)), nil
	}
	if err := r.s.reload(); err != nil {
		t.Fatal(err)
	}
	return r
}

// asPassenger is a person who is a member of the groups named.
func asPassenger(groups ...string) context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "u-1", GroupIDs: groups})
}

func (r *pdfRig) print(t *testing.T, group string, req map[string]any) pdfReply {
	t.Helper()
	req["group_id"] = group
	var reply pdfReply
	if err := call(asPassenger(group), r.s.pdf, req, &reply); err != nil {
		t.Fatal(err)
	}
	checkPDFLink(t, &reply)
	return reply
}

func TestPDFPage(t *testing.T) {
	r := newPDFRig(t)
	reply := r.print(t, "crew", map[string]any{"path": "content/en/ferry.md"})
	want := pdfReply{FileID: "file-1", Name: "Night ferry.pdf", Pages: 2,
		Bytes: len(r.pdfs.data["file-1"]), LeftOut: []string{}}
	if fmt.Sprint(reply) != fmt.Sprint(want) {
		t.Errorf("reply = %+v, want %+v", reply, want)
	}
	doc := r.drawn[0]
	facts := []pdf.Fact{{Label: "Version", Value: "1.10"}, {Label: "Approved", Value: "2025-03-02"}, {Label: "Owner", Value: "Harbour office"}}
	if !slices.Equal(doc.Facts, facts) || doc.Year != 2025 || doc.Draft || doc.Stamp != "" || doc.Language != "en" {
		t.Errorf("facts %v, year %d, draft %v, stamp %q, language %q", doc.Facts, doc.Year, doc.Draft, doc.Stamp, doc.Language)
	}
	if len(doc.Pages) != 1 || len(doc.Pages[0].Signed) != 2 || len(doc.Images["quay.png"]) == 0 {
		t.Errorf("pages %+v, pictures %d", doc.Pages, len(doc.Images))
	}

	// A folder prints its pages; the count matches what glimmer writes.
	var data []byte
	r.s.drawPDF = func(_ context.Context, d pdf.Document) ([]byte, error) {
		var err error
		data, err = pdf.Build(d)
		return data, err
	}
	reply = r.print(t, "crew", map[string]any{"folder": "content/en"})
	count := regexp.MustCompile(`/Type /Pages /Kids \[[^\]]*\] /Count (\d+)`).FindSubmatch(data)
	if count == nil || strconv.Itoa(reply.Pages) != string(count[1]) || reply.Pages < 2 || reply.Bytes != len(data) {
		t.Errorf("reply = %+v, the file counts %q", reply, count)
	}
}

// The cover's labels are in the document's language.
func TestPDFCoverLanguage(t *testing.T) {
	r := newPDFRig(t)
	text := "---\ntitle: Bord\nversion: 2\nowner: Hafen\npartial: true\n---\n## Taue\n\nEins.\n\n## Lampen\n\nZwei.\n"
	r.main.files["content/de/bord.md"] = fakeFile{content: text, version: backend.BlobVersion([]byte(text))}
	r.print(t, "crew", map[string]any{"path": "content/de/bord.md", "exclude": []string{"#taue"}})
	doc := r.drawn[0]
	if want := []pdf.Fact{{Label: "Version", Value: "2"}, {Label: "Verantwortlich", Value: "Hafen"}}; !slices.Equal(doc.Facts, want) || !strings.HasPrefix(doc.Stamp, "Erstellt ") {
		t.Errorf("facts %v, stamp %q", doc.Facts, doc.Stamp)
	}
}

func TestPDFDraft(t *testing.T) {
	r := newPDFRig(t)
	r.print(t, "crew", map[string]any{"path": "content/en/ferry.md", "draft": "winter"})
	r.print(t, "crew", map[string]any{"guide": "content/en/guide.md", "draft": "winter"})
	page, guide := r.drawn[0], r.drawn[1]
	for _, doc := range r.drawn {
		if !doc.Draft {
			t.Error("the draft line is missing")
		}
		for _, pg := range doc.Pages {
			if len(pg.Signed) != 0 {
				t.Errorf("a draft has a signature table: %+v", pg.Signed)
			}
		}
		if slices.ContainsFunc(doc.Facts, func(f pdf.Fact) bool { return f.Label == "Approved" }) {
			t.Errorf("a draft is approved: %v", doc.Facts)
		}
	}
	if !strings.Contains(page.Pages[0].Markdown, "south quay") {
		t.Errorf("not the draft's page: %q", page.Pages[0].Markdown)
	}
	if guide.Title != "Winter guide" || len(guide.Pages) != 1 {
		t.Errorf("not the draft's guide: %q %+v", guide.Title, guide.Pages)
	}
}

func TestPDFGuidePartial(t *testing.T) {
	r := newPDFRig(t)
	for _, req := range []map[string]any{
		{"guide": "content/en/staff.md"},
		{"path": "content/en/harbour.md"},
		{"folder": "content/en"},
	} {
		req["group_id"], req["exclude"] = "crew", []string{"ferry.md"}
		if err := call(asPassenger("crew"), r.s.pdf, req, nil); !errors.Is(err, errPDFExclude) {
			t.Errorf("%v: err = %v", req, err)
		}
	}

	var outline pdfOutlineReply
	if err := call(asPassenger(), r.s.pdfOutline, map[string]any{"guide": "content/en/guide.md"}, &outline); err != nil {
		t.Fatal(err)
	}
	entries := []pdfOutlineEntry{{1, "At the harbour", "#At the harbour"}, {2, "Harbour", "harbour.md"}, {2, "Night ferry", "ferry.md"}}
	if outline.Title != "Passenger guide" || !outline.PartialAllowed || len(outline.Stranded) != 0 || !slices.Equal(outline.Entries, entries) {
		t.Errorf("outline = %+v", outline)
	}

	req := map[string]any{"guide": "content/en/guide.md", "exclude": []string{"ferry.md"}}
	if err := call(asPassenger(), r.s.pdfOutline, req, &outline); err != nil {
		t.Fatal(err)
	}
	if want := []pdfStranded{{"harbour.md", "Harbour", "the night ferry", "ferry.md", "Night ferry"}}; !slices.Equal(outline.Stranded, want) || !slices.Equal(outline.Entries, entries) {
		t.Errorf("outline without the ferry = %+v", outline)
	}
	first := r.print(t, "crew", req)
	second := r.print(t, "crew", req)
	if !first.Partial || !slices.Equal(first.LeftOut, []string{"ferry.md"}) {
		t.Errorf("reply = %+v", first)
	}
	// Delivered by id, drawn each time, under a name nothing looks up.
	if first.FileID == "" || first.FileID == second.FileID || len(r.drawn) != 2 || r.pdfs.finds != 0 {
		t.Errorf("ids %q %q, draws %d, lookups %d", first.FileID, second.FileID, len(r.drawn), r.pdfs.finds)
	}
	for _, name := range r.pdfs.names {
		if !strings.HasPrefix(name, "partial-") {
			t.Errorf("a partial document is stored as %q", name)
		}
	}
	doc := r.drawn[0]
	if !strings.HasPrefix(doc.Stamp, "Generated ") || doc.Brand.Confidential != "Harbour staff only" {
		t.Errorf("stamp %q, footer %q", doc.Stamp, doc.Brand.Confidential)
	}
}

// A page and a folder let parts be left out by the same key, on the page and on the
// folder's own page.
func TestPDFPartialPageAndFolder(t *testing.T) {
	r := newPDFRig(t)
	for file, text := range map[string]string{
		"content/en/deck/_index.md": "---\ntitle: On deck\npartial: true\n---\nAll of it.\n",
		"content/en/deck/ropes.md":  "---\ntitle: Ropes\npartial: true\n---\n## Coil\n\nNeatly, or [knot](#knot).\n\n## Knot\n\nTight.\n",
	} {
		r.main.files[file] = fakeFile{content: text, version: backend.BlobVersion([]byte(text))}
	}
	if err := r.s.reload(); err != nil {
		t.Fatal(err)
	}
	outline := func(req map[string]any) (out pdfOutlineReply) {
		t.Helper()
		if err := call(asPassenger(), r.s.pdfOutline, req, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	page := outline(map[string]any{"path": "content/en/deck/ropes.md"})
	if want := []pdfOutlineEntry{{2, "Coil", "#coil"}, {2, "Knot", "#knot"}}; !page.PartialAllowed || page.Title != "Ropes" || !slices.Equal(page.Entries, want) {
		t.Errorf("the page's outline = %+v", page)
	}
	folder := outline(map[string]any{"folder": "content/en/deck"})
	if want := []pdfOutlineEntry{{1, "On deck", "content/en/deck/_index.md"}, {2, "Ropes", "content/en/deck/ropes.md"}}; !folder.PartialAllowed || !slices.Equal(folder.Entries, want) {
		t.Errorf("the folder's outline = %+v", folder)
	}
	r.print(t, "crew", map[string]any{"path": "content/en/deck/ropes.md", "exclude": []string{"#knot"}})
	r.print(t, "crew", map[string]any{"folder": "content/en/deck", "exclude": []string{"content/en/deck/_index.md"}})
	if doc := r.drawn[0]; doc.Pages[0].Markdown != "## Coil\n\nNeatly, or knot.\n\n" || doc.Stamp == "" {
		t.Errorf("the page without a section: %q, stamp %q", doc.Pages[0].Markdown, doc.Stamp)
	}
	if doc := r.drawn[1]; len(doc.Pages) != 1 || doc.Pages[0].Title != "Ropes" || doc.Title != "On deck" {
		t.Errorf("the folder without its page: %+v", doc.Pages)
	}
}

func TestPDFNoAccess(t *testing.T) {
	r := newPDFRig(t)
	for name, c := range map[string]struct {
		ctx context.Context
		req map[string]any
	}{
		"not a member":   {asPassenger("visitors"), map[string]any{"group_id": "crew", "path": "content/en/ferry.md"}},
		"no identity":    {context.Background(), map[string]any{"group_id": "crew", "path": "content/en/ferry.md"}},
		"missing page":   {asPassenger("crew"), map[string]any{"group_id": "crew", "path": "content/en/lost.md"}},
		"missing guide":  {asPassenger("crew"), map[string]any{"group_id": "crew", "guide": "content/en/lost.md"}},
		"missing folder": {asPassenger("crew"), map[string]any{"group_id": "crew", "folder": "content/lost"}},
		"missing draft":  {asPassenger("crew"), map[string]any{"group_id": "crew", "path": "content/en/ferry.md", "draft": "summer"}},
	} {
		if err := call(c.ctx, r.s.pdf, c.req, nil); err == nil || err.Error() != "wiki: page not found" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(r.drawn) != 0 || len(r.pdfs.names) != 0 || r.pdfs.finds != 0 {
		t.Errorf("draws %d, stores %d, lookups %d", len(r.drawn), len(r.pdfs.names), r.pdfs.finds)
	}
}

// TestPDFGroupChosen: without a group_id the PDF is kept in a group of the
// caller's, the one their images go to; somebody in none gets no PDF.
func TestPDFGroupChosen(t *testing.T) {
	r := newPDFRig(t)
	req := map[string]any{"path": "content/en/ferry.md"}
	var reply pdfReply
	if err := call(asPassenger("office", "crew"), r.s.pdf, req, &reply); err != nil {
		t.Fatal(err)
	}
	checkPDFLink(t, &reply)
	if r.pdfs.stores["crew"] != 1 || len(r.pdfs.stores) != 1 {
		t.Errorf("stored in %v", r.pdfs.stores)
	}
	billed := plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "u-1", GroupIDs: []string{"crew", "office"}, BillingGroupID: "office"})
	if err := call(billed, r.s.pdf, req, nil); err != nil || r.pdfs.stores["office"] != 1 {
		t.Errorf("stored in %v, %v", r.pdfs.stores, err)
	}
	draws := len(r.drawn)
	for _, ctx := range []context.Context{asPassenger(), context.Background()} {
		if err := call(ctx, r.s.pdf, req, nil); !errors.Is(err, errPDFNoGroup) {
			t.Errorf("err = %v", err)
		}
	}
	if len(r.drawn) != draws {
		t.Error("drew a PDF with nowhere to keep it")
	}
	// No link, no answer: a client could not read the file.
	r.pdfs.broken = true
	if err := call(asPassenger("crew"), r.s.pdf, req, nil); !errors.Is(err, errPDFFailed) {
		t.Errorf("no link: %v", err)
	}
}

func TestPDFRepeatIsStored(t *testing.T) {
	r := newPDFRig(t)
	req := map[string]any{"path": "content/en/ferry.md"}
	first := r.print(t, "crew", req)
	again := r.print(t, "crew", req)
	if fmt.Sprint(first) != fmt.Sprint(again) || len(r.drawn) != 1 || r.pdfs.stores["crew"] != 1 {
		t.Errorf("first %+v, again %+v, draws %d", first, again, len(r.drawn))
	}
	other := r.print(t, "office", req)
	if other.FileID == first.FileID || len(r.drawn) != 2 || r.pdfs.stores["office"] != 1 {
		t.Errorf("another group: %+v, draws %d", other, len(r.drawn))
	}

	// After a restart the sizes come from the stored file.
	r.s.pdfSizes.Clear()
	if again = r.print(t, "crew", req); fmt.Sprint(first) != fmt.Sprint(again) || len(r.drawn) != 2 {
		t.Errorf("after a restart: %+v, draws %d", again, len(r.drawn))
	}

	// A new commit is a new document.
	r.main.head = "head-2"
	if r.print(t, "crew", req); len(r.drawn) != 3 {
		t.Errorf("after a commit: draws %d", len(r.drawn))
	}

	// A source without commits is keyed by content.
	r.s.src = r.main
	r.print(t, "crew", req)
	if r.print(t, "crew", req); len(r.drawn) != 4 {
		t.Errorf("files backend repeat: draws %d", len(r.drawn))
	}
	r.main.files["content/en/ferry.md"] = fakeFile{content: strings.Replace(ferryPage, "north", "east", 1)}
	if r.print(t, "crew", req); len(r.drawn) != 5 {
		t.Errorf("files backend after an edit: draws %d", len(r.drawn))
	}
}
