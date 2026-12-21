package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// The archive of published pages: what a publish keeps beside the pages (see
// pdf_archive.go), and the two handlers that read it back.
//
// Every page here is invented: a harbour's night ferry service.

// archiveRE is the shape a publish's own name has.
var archiveRE = regexp.MustCompile(`^pdf/ferry/\d{4}-\d{2}-\d{2}_v1\.10_[0-9a-f]{12}\.pdf$`)

// harbourPages is the published wiki the archive tests work on. The ferry page
// is controlled: it has a version and two signers. The harbour page is not, so
// publishing it adds no PDF.
var harbourPages = map[string]string{
	"content/en/ferry.md":   ferryPage,
	"content/en/harbour.md": "---\ntitle: Harbour\n---\nSee [the night ferry](ferry.md).\n",
}

// archiveServer is a wiki over a fake repository with signing on, with every
// PDF it draws remembered in drawn.
type archiveServer struct {
	*server
	repo    *wtRepo
	drawn   map[string]pdf.Document
	fails   int         // the next n documents fail to draw
	after   int         // the next n are drawn before the failure
	commit  func() bool // runs before a commit that adds a PDF
	publish func() bool // the same, before a publish
}

func newArchiveServer(t *testing.T) *archiveServer {
	t.Helper()
	s, r := wtServer(t, harbourPages)
	s.signs.store, s.signs.people = newFakeSigns(), testPeople()
	a := &archiveServer{server: s, repo: r, drawn: map[string]pdf.Document{}}
	s.drawPDF = func(_ context.Context, doc pdf.Document) ([]byte, error) {
		a.drawn[doc.Pages[0].Place] = doc
		if a.fails > 0 {
			a.fails--
			if a.after == 0 {
				return nil, errors.New("the renderer said no")
			}
			a.after--
		}
		return []byte("%PDF-1.7\n" + doc.Title + "\n"), nil
	}
	return a
}

// request has Ana and Ben sign every page of the draft "sop".
func request(t *testing.T, a *archiveServer, paths ...string) {
	t.Helper()
	var out requestOut
	if err := call(as(ana), a.s.signaturesRequest, map[string]any{"draft": "sop", "title": "Winter timetable"}, &out); err != nil {
		t.Fatal(err)
	}
	a.sign(t, ana, paths...)
	a.sign(t, ben, paths...)
}

func (a *archiveServer) sign(t *testing.T, id personIdentity, paths ...string) {
	t.Helper()
	var out signAnswer
	if err := call(fresh(id), a.s.signPages, a.signReq(t, paths...), &out); err != nil {
		t.Fatal(err)
	}
}

// signReq is the request for paths, with the fingerprints the state answers now.
func (a *archiveServer) signReq(t *testing.T, paths ...string) map[string]any {
	t.Helper()
	var st signState
	if err := call(as(ana), a.s.signaturesState, map[string]any{"draft": "sop"}, &st); err != nil {
		t.Fatal(err)
	}
	var pages []signPageRequest
	for _, p := range paths {
		pages = append(pages, signPageRequest{Path: p, Fingerprint: st.page(t, p).Fingerprint})
	}
	return map[string]any{"draft": "sop", "title": "Winter timetable", "pages": pages}
}

// publish publishes "sop" as Cam, with statuses.
func (a *archiveServer) publish(t *testing.T) publishOutcome {
	t.Helper()
	var out publishOutcome
	if err := call(as(cam), a.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// archived are the names of the PDFs on trunk, sorted.
func (a *archiveServer) archived(t *testing.T) []string {
	t.Helper()
	a.repo.mu.Lock()
	defer a.repo.mu.Unlock()
	var out []string
	for p := range a.repo.trunk {
		if isArchived(p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// blob12 is the first 12 characters of the git blob id of content.
func blob12(content string) string { return backend.BlobVersion([]byte(content))[:blobID] }

// TestArchiveName is every rule of the archive's name: the folder, the date,
// the version cleaned, the blob, and the two forms written by hand.
func TestArchiveName(t *testing.T) {
	s := &server{signs: signing{scope: sign.Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en", "de"}}}}
	for _, tc := range []struct {
		file, version, blob, date, want string
		page                            string
	}{
		{file: "content/en/ferry.md", version: "1.10", blob: "0123456789abcdef0000", date: "2026-12-21",
			page: "ferry", want: "pdf/ferry/2026-12-21_v1.10_0123456789ab.pdf"},
		{file: "content/en/guides/timetable.md", version: "007", blob: "aaaaaaaaaaaa1111", date: "2026-01-05",
			page: "guides/timetable", want: "pdf/guides/timetable/2026-01-05_v7_aaaaaaaaaaaa.pdf"},
		{file: "content/en/lost.md", version: "  ", blob: "bcdef", date: "2026-06-30",
			page: "lost", want: "pdf/lost/2026-06-30_bcdef.pdf"},
		{file: "content/en/night ferry.md", version: "3.2 (final)", blob: "0123456789ab", date: "2026-02-02",
			page: "night ferry", want: "pdf/night ferry/2026-02-02_v3.2--final-_0123456789ab.pdf"},
		{file: "content/de/faere.md", version: "1", blob: "9999999999999999", date: "2026-03-03",
			page: "faere", want: "pdf/faere/2026-03-03_v1_999999999999.pdf"},
	} {
		raw := []byte("---\ntitle: T\nversion: " + tc.version + "\n---\nbody\n")
		got, err := archiveOf(tc.file, raw, tc.blob, tc.date)
		if err != nil {
			t.Errorf("%s: %v", tc.file, err)
			continue
		}
		if got.Page != tc.page || got.Path != tc.want {
			t.Errorf("%s: page %q path %q, want %q %q", tc.file, got.Page, got.Path, tc.page, tc.want)
		}
		if _, err := parseArchiveName(strings.TrimPrefix(got.Path, pdfDir+"/")); err != nil {
			t.Errorf("%s: its own name does not read back: %v", got.Path, err)
		}
	}

	// No front matter, no version, and a version of nothing but zeros.
	for _, tc := range []struct{ version, want string }{
		{"", "2026-12-21_0123456789ab.pdf"},
		{"0", "2026-12-21_v0_0123456789ab.pdf"},
		{"00", "2026-12-21_v0_0123456789ab.pdf"},
		{"..", "2026-12-21_0123456789ab.pdf"},
		{"1.02", "2026-12-21_v1.2_0123456789ab.pdf"},
	} {
		raw := []byte("---\ntitle: T\n")
		if tc.version != "" {
			raw = []byte("---\ntitle: T\nversion: " + tc.version + "\n---\nbody\n")
		}
		got, err := archiveOf("content/en/ferry.md", raw, "0123456789abcdef", "2026-12-21")
		if err != nil {
			t.Fatal(err)
		}
		if got.String() != tc.want {
			t.Errorf("version %q: name %q, want %q", tc.version, got.String(), tc.want)
		}
	}

	// The two forms written by hand are read back too.
	for name, want := range map[string]archiveName{
		"ferry/2026-12-21_v1.10_0123456789ab.pdf":         {Page: "ferry", Date: "2026-12-21", Version: "1.10", Blob: "0123456789ab"},
		"ferry/2026-12-21_0123456789ab.pdf":               {Page: "ferry", Date: "2026-12-21", Blob: "0123456789ab"},
		"ferry/2026-12-21_v1.10_0123456789ab_regen.pdf":   {Page: "ferry", Date: "2026-12-21", Version: "1.10", Blob: "0123456789ab", Kind: archiveRegen},
		"guides/timetable/2026-01-05_v7_aaaaaaaaaaaa.pdf": {Page: "guides/timetable", Date: "2026-01-05", Version: "7", Blob: "aaaaaaaaaaaa", Kind: archiveImported},
	} {
		got, err := parseArchiveName(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got.Path = ""
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}

	// A name that is not one of the forms is refused, whatever it says.
	for _, name := range []string{
		"", "../x.pdf", "ferry/x.pdf", "ferry/2026-12-21.pdf", "ferry/2026-13-01_0123456789ab.pdf",
		"ferry/2026-12-21_0123456789.pdf", "ferry/2026-12-21_v1_0123456789abX.pdf", "ferry/2026-12-21_v1_0123456789ab_other.pdf",
		"ferry/2026-12-21_v_1_0123456789ab.pdf", "ferry//2026-12-21_0123456789ab.pdf",
	} {
		if _, err := parseArchiveName(name); err == nil {
			t.Errorf("%q is taken for a name of the archive", name)
		}
	}
}

// TestPublishArchives is a signed publish of a controlled page: one PDF in the
// archive under the page, carrying the page's signatures, and the signatures
// still counting on trunk.
func TestPublishArchives(t *testing.T) {
	a := newArchiveServer(t)
	a.repo.newDraft("sop", "cam@example.com", map[string]*string{"content/en/ferry.md": str(strings.Replace(ferryPage, "north quay", "south quay", 1))})
	request(t, a, "content/en/ferry.md")

	out := a.publish(t)
	if out.Status != statusPublished || !out.OK {
		t.Fatalf("%+v", out)
	}
	names := a.archived(t)
	if len(names) != 1 {
		t.Fatalf("the archive holds %v", names)
	}
	if !archiveRE.MatchString(names[0]) || !strings.HasSuffix(names[0], "_"+blob12(strings.Replace(ferryPage, "north quay", "south quay", 1))+".pdf") {
		t.Errorf("the archive holds %q, which is not the name of the page as published", names[0])
	}
	doc, ok := a.drawn["content/en/ferry.md"]
	if !ok || doc.Draft {
		t.Fatalf("the document drawn is %+v", doc)
	}
	if len(doc.Pages) != 1 || len(doc.Pages[0].Signed) != 2 {
		t.Errorf("the document has %+v", doc.Pages)
	}
	if !strings.HasPrefix(a.repo.trunk[names[0]], "%PDF") {
		t.Errorf("the archived PDF is %q", a.repo.trunk[names[0]])
	}
	a.wantSigned(t, "content/en/ferry.md")
}

// TestPublishArchiveRepeat is a publish that stops at every point, published
// again: the archive ends with one PDF for the blob, and the page is signed.
func TestPublishArchiveRepeat(t *testing.T) {
	for _, point := range []struct {
		name string
		fail func(a *archiveServer)
	}{
		{"before the archive commit", func(a *archiveServer) { a.repo.beforeCommit = func() bool { return true } }},
		{"after the archive commit", func(a *archiveServer) {
			a.commit = func() bool { a.repo.beforePublish = func() bool { return true }; return true }
		}},
		{"after the merge", func(a *archiveServer) { a.repo.losePublishReply = true }},
		{"before the record", func(a *archiveServer) { a.repo.beforeMetaWrite = func() bool { return true } }},
	} {
		t.Run(point.name, func(t *testing.T) {
			a := newArchiveServer(t)
			a.repo.newDraft("sop", "cam@example.com", map[string]*string{"content/en/ferry.md": str(strings.Replace(ferryPage, "north quay", "south quay", 1))})
			request(t, a, "content/en/ferry.md")
			point.fail(a)

			if err := call(as(cam), a.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, nil); err == nil {
				t.Fatal("the publish that stopped answered as a publish")
			}
			stopped := a.archived(t)
			if out := a.publish(t); out.Status != statusPublished || !out.OK {
				t.Fatalf("%+v", out)
			}
			if len(stopped) != 0 {
				t.Errorf("the publish that stopped left %v on trunk", stopped)
			}
			names := a.archived(t)
			if len(names) != 1 || len(a.drawn) > 1 {
				t.Errorf("the archive holds %v and %d documents were drawn", names, len(a.drawn))
			}
			a.wantSigned(t, "content/en/ferry.md")
			if len(a.repo.drafts) != 0 {
				t.Error("the draft was kept")
			}
		})
	}
}

// TestPublishArchiveRefused is a PDF that cannot be drawn: the publish refuses
// with nothing written anywhere.
func TestPublishArchiveRefused(t *testing.T) {
	a := newArchiveServer(t)
	a.repo.newDraft("sop", "cam@example.com", map[string]*string{"content/en/ferry.md": str(strings.Replace(ferryPage, "north quay", "south quay", 1))})
	request(t, a, "content/en/ferry.md")
	trunk := a.repo.heads[""]
	a.fails = 1

	out := a.publish(t)
	if out.Status != statusInvalid || out.OK || !strings.Contains(out.Message, "PDF") {
		t.Fatalf("%+v", out)
	}
	if names := a.archived(t); len(names) != 0 {
		t.Errorf("the archive holds %v", names)
	}
	if a.repo.heads[""] != trunk || a.repo.trunk["content/en/ferry.md"] != harbourPages["content/en/ferry.md"] {
		t.Error("trunk changed")
	}
	if len(a.repo.drafts) != 1 {
		t.Error("the draft was not kept")
	}
	// Publishing again, with the renderer well, publishes.
	if out := a.publish(t); out.Status != statusPublished || !out.OK || len(a.archived(t)) != 1 {
		t.Fatalf("%+v, %v", out, a.archived(t))
	}
}

// TestArchiveIsReadOnly is the archive against a user: no save reaches it, and
// a name that leaves the archive is refused before anything is read.
func TestArchiveIsReadOnly(t *testing.T) {
	a := newArchiveServer(t)
	name := "pdf/ferry/" + time.Now().UTC().Format(archiveDate) + "_v1.10_" + blob12(ferryPage) + ".pdf"
	a.repo.land("", map[string]*string{name: str("%PDF-1.7\nthe record\n")})
	trunk := a.repo.heads[""]

	for _, req := range []map[string]any{
		{"draft": "sop", "message": "Add a PDF", "files": []map[string]any{{"path": name, "source": "%PDF-1.7\nmine\n", "base_version": ""}}},
		{"draft": "sop", "message": "Add a PDF", "files": []map[string]any{{"path": "pdf/notes.md", "source": "x\n", "base_version": ""}}},
		{"draft": "sop", "message": "Remove a PDF", "deletes": []map[string]any{{"path": name}}},
	} {
		err := call(as(cam), a.s.saveMany, req, nil)
		wantCode(t, err, plugin.CodeNotAllowed, "page archive")
	}
	err := call(as(cam), a.s.save, map[string]any{"slug": "pdf/ferry/whatever", "source": "%PDF\n", "base_version": ""}, nil)
	wantCode(t, err, plugin.CodeNotAllowed, "page archive")
	if a.repo.heads[""] != trunk || len(a.repo.drafts) != 0 {
		t.Error("a save that touches the archive wrote something")
	}

	// A name that leaves the archive is refused, and nothing is read.
	for _, req := range []map[string]any{
		{"group_id": "crew", "path": "content/en/ferry.md", "archived": "../x.pdf"},
		{"group_id": "crew", "path": "content/en/ferry.md", "archived": "ferry/2026-12-21_v1_0123456789ab.pdf"},
	} {
		var reply pdfReply
		err := call(asPassenger("crew"), a.s.pdf, req, &reply)
		if !errors.Is(err, errArchiveName) {
			t.Errorf("%v: err = %v", req, err)
		}
	}
}

// TestArchivedDownload is wiki.history's list of what the archive holds, and
// wiki.pdf's delivery of it unchanged.
func TestArchivedDownload(t *testing.T) {
	a := newArchiveServer(t)
	a.repo.newDraft("sop", "cam@example.com", map[string]*string{"content/en/ferry.md": str(strings.Replace(ferryPage, "north quay", "south quay", 1))})
	request(t, a, "content/en/ferry.md")
	if out := a.publish(t); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	names := a.archived(t)
	if len(names) != 1 {
		t.Fatalf("%v", names)
	}
	file := a.repo.trunk[names[0]]

	var hist struct {
		History []struct {
			Sha string `json:"sha"`
		} `json:"history"`
		Archived []archiveName `json:"archived"`
	}
	if err := call(asPassenger("crew"), a.s.history, map[string]any{"path": "content/en/ferry.md"}, &hist); err != nil {
		t.Fatal(err)
	}
	if len(hist.History) == 0 {
		t.Fatal("wiki.history answered no commits")
	}
	if len(hist.Archived) != 1 || path.Base(hist.Archived[0].Path) != path.Base(names[0]) || hist.Archived[0].Version != "1.10" {
		t.Errorf("archived = %+v", hist.Archived)
	}

	// The PDF of a published page whose blob has one is that file.
	var reply pdfReply
	if err := call(asPassenger("crew"), a.s.pdf, map[string]any{"group_id": "crew", "path": "content/en/ferry.md"}, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Name != path.Base(names[0]) || reply.Bytes != len(file) || reply.FileID == "" {
		t.Errorf("reply = %+v", reply)
	}
	id := a.pdfs.ids["crew/"+reply.Name]
	if got := string(a.pdfs.data[id]); got != file {
		t.Errorf("delivered %q, want %q", got, file)
	}
	// And the same file by name, in another group.
	other := pdfReply{}
	if err := call(asPassenger("office"), a.s.pdf, map[string]any{"group_id": "office", "path": "content/en/ferry.md", "archived": strings.TrimPrefix(names[0], pdfDir+"/")}, &other); err != nil {
		t.Fatal(err)
	}
	if other.FileID == reply.FileID || string(a.pdfs.data[other.FileID]) != file {
		t.Errorf("another group got %+v", other)
	}
	if len(a.drawn) != 1 {
		t.Errorf("the archived PDF was drawn again: %d", len(a.drawn))
	}
}

