package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// The archive of published pages (pdf_archive.go). Every page here is invented:
// a harbour's ferry service.

const ferryFile = "content/en/ferry.md"

// ferryText is the controlled page, sailing from quay.
func ferryText(quay string) string {
	return "---\ntitle: Night ferry\nversion: 1.10\nsignatures:\n  - " + anaMail + "\n  - " + benMail +
		"\n---\nThe night ferry leaves from the " + quay + " quay.\n"
}

// archiveSrc is the fake repository's published branch with the listing the git
// backend has, and a Commit that can fail before or after it lands.
type archiveSrc struct {
	*wtView
	noBlobs
	failBefore, failAfter bool
}

func (a *archiveSrc) Capabilities() []backend.Capability {
	return append(a.wtView.Capabilities(), backend.CapBlobs)
}

func (a *archiveSrc) Listing(context.Context) (backend.Listing, error) {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	out := backend.Listing{Head: a.r.heads[""]}
	for p, c := range a.r.trunk {
		meta := backend.FileMeta{Path: p, Version: ver(c)}
		if strings.HasSuffix(p, ".md") {
			out.Pages = append(out.Pages, meta)
		} else {
			out.Assets = append(out.Assets, meta)
		}
	}
	return out, nil
}

func (a *archiveSrc) Commit(ctx context.Context, req backend.CommitRequest) (backend.CommitResult, error) {
	adds := slices.ContainsFunc(req.Ops, func(op backend.CommitOp) bool { return isArchived(op.Path) })
	if adds && a.failBefore {
		a.failBefore = false
		return backend.CommitResult{}, errors.New("fake: not committed")
	}
	res, err := a.wtView.Commit(ctx, req)
	if adds && a.failAfter {
		a.failAfter = false
		return backend.CommitResult{}, errors.New("fake: the reply was lost")
	}
	return res, err
}

// archiveRig is a signRig over the harbour wiki that draws PDFs and has file
// storage.
type archiveRig struct {
	*signRig
	src   *archiveSrc
	pdfs  *fakePDFs
	drawn []pdf.Document
	fail  bool // drawing fails
}

var harbourScope = sign.Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en", "de"}}

func newArchiveRig(t *testing.T) *archiveRig {
	t.Helper()
	s, r := wtServer(t, map[string]string{
		ferryFile:               ferryText("north"),
		"content/en/harbour.md": page("Harbour", "Moorings."),
	})
	a := &archiveRig{
		signRig: &signRig{s: s, repo: r, store: newFakeSigns(), mail: &fakeMail{broken: map[string]bool{}}, people: testPeople()},
		src:     &archiveSrc{wtView: r.at("")},
		pdfs:    &fakePDFs{ids: map[string]string{}, data: map[string][]byte{}, stores: map[string]int{}},
	}
	s.src, s.pdfs, s.files = a.src, a.pdfs, a.pdfs
	s.scope, s.signs.scope = harbourScope, harbourScope
	s.signs.store, s.signs.people, s.signs.mail = a.store, a.people, a.mail
	s.drawPDF = func(_ context.Context, doc pdf.Document) ([]byte, error) {
		if a.fail {
			return nil, errors.New("the renderer said no")
		}
		a.drawn = append(a.drawn, doc)
		return fmt.Appendf(nil, "%%PDF-1.7 %s %d", doc.Title, len(a.drawn)), nil
	}
	return a
}

// signedDraft is the draft "sop" moving the ferry to quay, signed by both.
func (a *archiveRig) signedDraft(t *testing.T, quay string) {
	t.Helper()
	text := ferryText(quay)
	a.repo.newDraft("sop", "cam@example.com", map[string]*string{ferryFile: &text})
	a.signBoth(t)
}

func (a *archiveRig) signBoth(t *testing.T) {
	t.Helper()
	a.request(t, cam)
	a.sign(t, ana, ferryFile)
	a.sign(t, ben, ferryFile)
}

// archived are the files of the archive in a draft, or published for "".
func (a *archiveRig) archived(draft string) []string {
	a.repo.mu.Lock()
	defer a.repo.mu.Unlock()
	var out []string
	for p := range a.repo.tree(draft) {
		if isArchived(p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (a *archiveRig) trunkFile(p string) string {
	a.repo.mu.Lock()
	defer a.repo.mu.Unlock()
	return a.repo.trunk[p]
}

// ferryPDF is the name a publish today gives the ferry page as it is published.
func (a *archiveRig) ferryPDF() string {
	return "pdf/en/ferry/" + time.Now().UTC().Format(time.DateOnly) + "_v1.10_" + ver(a.trunkFile(ferryFile))[:12] + ".pdf"
}

func (a *archiveRig) wantOnePDF(t *testing.T) {
	t.Helper()
	if got, want := a.archived(""), a.ferryPDF(); !slices.Equal(got, []string{want}) {
		t.Errorf("the archive holds %v, want %s", got, want)
	}
}

func TestArchiveName(t *testing.T) {
	s := &server{scope: harbourScope}
	blob := func(raw string) string { return ver(raw)[:12] }
	for _, c := range []struct{ file, front, want string }{
		{"content/en/ferry.md", "version: 1.10", "pdf/en/ferry/2026-02-03_v1.10_"},
		{"content/en/Routes/Night.md", `version: "2.0"`, "pdf/en/routes/night/2026-02-03_v2.0_"},
		{"content/en/ferry.md", "version: '007'", "pdf/en/ferry/2026-02-03_v7_"},
		{"content/en/ferry.md", "version: 000", "pdf/en/ferry/2026-02-03_v0_"},
		{"content/en/ferry.md", "version: 1.05", "pdf/en/ferry/2026-02-03_v1.05_"},
		{"content/en/ferry.md", `version: "3 (draft)/b_1"`, "pdf/en/ferry/2026-02-03_v3--draft--b-1_"},
		{"content/en/ferry.md", "owner: Harbour office", "pdf/en/ferry/2026-02-03_"},
		{"notes.md", "version: 4", "pdf/notes/2026-02-03_v4_"},
	} {
		raw := "---\ntitle: T\n" + c.front + "\n---\nSails at dusk.\n"
		got := s.archivePath(c.file, []byte(raw), "2026-02-03")
		if want := c.want + blob(raw) + ".pdf"; got != want {
			t.Errorf("%s with %s: %s, want %s", c.file, c.front, got, want)
		}
		if a, ok := parseArchiveName(path.Base(got)); !ok || a.blob != blob(raw) || a.Source != sourcePublished {
			t.Errorf("%s does not read back: %+v, %v", got, a, ok)
		}
	}

	for name, want := range map[string]archivedPDF{
		"2026-02-03_v1-b_0123456789ab.pdf":       {Date: "2026-02-03", Version: "1-b", Source: sourcePublished, blob: "0123456789ab"},
		"2026-02-03_0123456789ab.pdf":            {Date: "2026-02-03", Source: sourcePublished, blob: "0123456789ab"},
		"2026-02-03_v2_0123456789ab_regen.pdf":   {Date: "2026-02-03", Version: "2", Source: sourceRegen, blob: "0123456789ab"},
		"2019-05-06_v2_imported.pdf":             {Date: "2019-05-06", Version: "2", Source: sourceImported},
		"Timetable of the old ferry_regen.pdf":   {Source: sourceRegen},
		"harbour-master-scan 3_imported.pdf":     {Source: sourceImported},
		"2026-13-40_0123456789ab_imported.pdf":   {Source: sourceImported},
		"2026-02-03_v1_0123456789ab_x_regen.pdf": {Source: sourceRegen},
	} {
		want.Name = name
		if got, ok := parseArchiveName(name); !ok || got != want {
			t.Errorf("%s: %+v, %v, want %+v", name, got, ok, want)
		}
	}
	for _, name := range []string{
		"", "x.pdf", "../x.pdf", "../x_regen.pdf", "a/b_imported.pdf", `a\b_regen.pdf`, ".._regen.pdf",
		"2026-13-01_0123456789ab.pdf", "2026-02-03_0123456789.pdf", "2026-02-03_v1_0123456789ab_other.pdf",
		"2026-02-03_v_1_0123456789ab.pdf", "2026-02-03_0123456789ab.pdf.md",
	} {
		if _, ok := parseArchiveName(name); ok {
			t.Errorf("%q is taken for a name of the archive", name)
		}
	}
}

func TestPublishArchives(t *testing.T) {
	a := newArchiveRig(t)
	text := ferryText("south")
	a.repo.newDraft("sop", "cam@example.com", map[string]*string{
		ferryFile:               &text,
		"content/de/ferry.md":   str("---\ntitle: Nachtfähre\nversion: 1\n---\nAb Südkai.\n"), // a translation
		"content/en/harbour.md": str(page("Harbour", "More moorings.")),                       // not controlled
	})
	a.signBoth(t)
	if out := a.publish(t, nil); out.Status != statusPublished || !out.OK {
		t.Fatalf("%+v", out)
	}
	a.wantOnePDF(t)
	a.wantPublished(t, ferryFile, anaMail, benMail)
	if got := len(a.recorded(sign.KindPublished)); got != 2 {
		t.Errorf("%d published rows", got)
	}
	if len(a.drawn) != 1 || a.drawn[0].Draft || len(a.drawn[0].Pages) != 1 || len(a.drawn[0].Pages[0].Signed) != 2 ||
		!strings.Contains(a.drawn[0].Pages[0].Markdown, "south quay") {
		t.Errorf("drawn %+v", a.drawn)
	}

	// A version is enough, without signers.
	a.repo.newDraft("sop", "cam@example.com", map[string]*string{"content/en/tides.md": str("---\ntitle: Tides\nversion: 3\n---\nHigh at noon.\n")})
	if out := a.publish(t, nil); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	want := "pdf/en/tides/" + time.Now().UTC().Format(time.DateOnly) + "_v3_" + ver(a.trunkFile("content/en/tides.md"))[:12] + ".pdf"
	if !slices.Contains(a.archived(""), want) || len(a.archived("")) != 2 {
		t.Errorf("the archive holds %v, want %s too", a.archived(""), want)
	}

	// The real git plugin and the real renderer.
	t.Run("git", func(t *testing.T) {
		fullOnly(t)
		g := newGitRig(t, map[string]string{"home.md": page("Home", "")})
		g.s.drawPDF = func(_ context.Context, doc pdf.Document) ([]byte, error) { return pdf.Build(doc) }
		g.draft(t, map[string]string{"ferry.md": ferryText("south")})
		g.signAll(t, "ferry.md")
		g.mustPublish(t, nil)
		g.wantSigned(t, "ferry.md")
		want := "pdf/ferry/" + time.Now().UTC().Format(time.DateOnly) + "_v1.10_" + ver(g.show("main", "ferry.md"))[:12] + ".pdf"
		if got := strings.Fields(g.run(t, g.origin, "ls-tree", "-r", "--name-only", "main", "pdf/")); !slices.Equal(got, []string{want}) {
			t.Errorf("main holds %v, want %s", got, want)
		}
		if !strings.HasPrefix(g.show("main", want), "%PDF") {
			t.Error("the archived file is no PDF")
		}
	})
}

func TestPublishArchiveRepeat(t *testing.T) {
	// publishFails is a publish that stops with an error.
	publishFails := func(t *testing.T, a *archiveRig) {
		t.Helper()
		if err := call(as(cam), a.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, nil); err == nil {
			t.Fatal("the publish that stopped answered")
		}
	}
	for name, stop := range map[string]func(t *testing.T, a *archiveRig){
		"before the archive commit": func(t *testing.T, a *archiveRig) {
			a.src.failBefore = true
			publishFails(t, a)
		},
		"after the archive commit": func(t *testing.T, a *archiveRig) {
			a.src.failAfter = true
			publishFails(t, a)
		},
		"at the merge": func(t *testing.T, a *archiveRig) {
			a.repo.publishErr = errNoPublish
			publishFails(t, a)
			a.repo.publishErr = nil
		},
		"after the merge": func(t *testing.T, a *archiveRig) {
			a.repo.losePublishReply = true
			a.repo.beforePublish = func() bool { // and it cannot be looked up
				a.repo.mu.Lock()
				defer a.repo.mu.Unlock()
				a.repo.changesErr["sop"] = errors.New("fake: down")
				return false
			}
			publishFails(t, a)
			delete(a.repo.changesErr, "sop")
		},
		"before the record": func(t *testing.T, a *archiveRig) {
			a.store.missing = false
			store := a.s.signs.store
			a.s.signs.store = noInsert{store}
			if out := a.publish(t, nil); !out.Unrecorded {
				t.Fatalf("%+v", out)
			}
			a.s.signs.store = store
		},
		"the draft's PDF is of another day": func(t *testing.T, a *archiveRig) {
			a.repo.publishErr = errNoPublish
			publishFails(t, a)
			a.repo.publishErr = nil
			name := a.archived("sop")[0]
			older := "pdf/en/ferry/2020-01-01" + path.Base(name)[10:]
			a.repo.land("sop", map[string]*string{name: nil, older: str("%PDF older")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newArchiveRig(t)
			a.signedDraft(t, "south")
			stop(t, a)
			if out := a.publish(t, nil); out.Status != statusPublished || !out.OK || out.Unrecorded {
				t.Fatalf("%+v", out)
			}
			if name == "the draft's PDF is of another day" {
				if got := a.archived(""); len(got) != 1 || !strings.HasPrefix(got[0], "pdf/en/ferry/2020-01-01_") || len(a.drawn) != 1 {
					t.Errorf("the archive holds %v after %d draws", got, len(a.drawn))
				}
			} else {
				a.wantOnePDF(t)
			}
			a.wantPublished(t, ferryFile, anaMail, benMail)
			if got := len(a.recorded(sign.KindPublished)); got != 2 {
				t.Errorf("%d published rows", got)
			}
			if len(a.repo.drafts) != 0 {
				t.Error("the draft was kept")
			}
		})
	}

	// Text edited after a stopped publish leaves no PDF of what never was.
	t.Run("edited in between", func(t *testing.T) {
		a := newArchiveRig(t)
		a.signedDraft(t, "south")
		a.repo.publishErr = errNoPublish
		publishFails(t, a)
		a.repo.publishErr = nil
		a.repo.land("sop", map[string]*string{ferryFile: str(ferryText("east"))})
		a.sign(t, ana, ferryFile)
		a.sign(t, ben, ferryFile)
		if out := a.publish(t, nil); out.Status != statusPublished {
			t.Fatalf("%+v", out)
		}
		a.wantOnePDF(t)
	})
}

// noInsert is a signature table that cannot be written to.
type noInsert struct{ signStore }

func (noInsert) Insert(context.Context, []signRow) ([]signRow, error) {
	return nil, errors.New("fake: not inserted")
}

func TestPublishArchiveRefused(t *testing.T) {
	a := newArchiveRig(t)
	a.signedDraft(t, "south")
	trunk := a.repo.heads[""]
	a.fail = true

	out := a.publish(t, nil)
	if out.Status != statusInvalid || out.OK || !strings.Contains(out.Message, "PDF of "+ferryFile) {
		t.Fatalf("%+v", out)
	}
	wantCode(t, call(as(cam), a.s.draftPublish, map[string]any{"draft": "sop"}, nil), plugin.CodeNotAllowed, "can't be drawn")
	if a.repo.heads[""] != trunk || len(a.archived("")) != 0 || len(a.archived("sop")) != 0 || len(a.repo.published) != 0 {
		t.Error("a refused publish wrote a PDF or published")
	}
	a.fail = false
	if out := a.publish(t, nil); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	a.wantOnePDF(t)
}

func TestArchiveIsReadOnly(t *testing.T) {
	a := newArchiveRig(t)
	name := "pdf/en/ferry/2020-01-01_v1_0123456789ab.pdf"
	a.repo.land("", map[string]*string{name: str("%PDF the record")})
	trunk := a.repo.heads[""]

	for _, req := range []map[string]any{
		{"files": []map[string]any{{"path": name, "source": "mine", "base_version": ver("%PDF the record")}}},
		{"files": []map[string]any{{"path": "pdf/notes.md", "source": "x\n", "base_version": ""}}},
		{"files": []map[string]any{{"slug": "pdf/notes", "source": "x\n", "base_version": ""}}},
		{"deletes": []map[string]any{{"path": name}}},
	} {
		req["message"] = "Change the record"
		wantCode(t, call(as(cam), a.s.saveMany, req, nil), plugin.CodeNotAllowed, "page archive")
	}
	wantCode(t, call(as(cam), a.s.save, map[string]any{"slug": "pdf/notes", "source": "x\n", "base_version": ""}, nil),
		plugin.CodeNotAllowed, "page archive")
	if a.repo.heads[""] != trunk || len(a.repo.drafts) != 0 {
		t.Error("a save that touches the archive wrote something")
	}

	// A draft changed outside the wiki cannot take the record along.
	for _, content := range []*string{nil, str("%PDF another")} {
		a.repo.newDraft("sop", "cam@example.com", map[string]*string{name: content})
		if out := a.publish(t, nil); out.Status != statusInvalid || !strings.Contains(out.Message, name) {
			t.Errorf("%+v", out)
		}
	}
	if a.repo.heads[""] != trunk {
		t.Error("the published archive changed")
	}

	// A name that leaves the archive is refused before anything is read: with
	// no source, a read would panic.
	a.s.src = nil
	for _, bad := range []string{"../x.pdf", "../x_regen.pdf", "ferry/2020-01-01_0123456789ab.pdf", "x.md"} {
		req := map[string]any{"group_id": "crew", "path": ferryFile, "archived": bad}
		if err := call(asPassenger("crew"), a.s.pdf, req, nil); !errors.Is(err, errArchiveName) {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
}

func TestArchivedDownload(t *testing.T) {
	a := newArchiveRig(t)
	regen, imported := "2020-01-01_v1_0123456789ab_regen.pdf", "harbour scan_imported.pdf"
	a.repo.land("", map[string]*string{"pdf/en/ferry/" + regen: str("%PDF redrawn"), "pdf/en/ferry/" + imported: str("%PDF scanned")})
	a.signedDraft(t, "south")
	if out := a.publish(t, nil); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	file := a.ferryPDF()

	var hist struct {
		Archived []map[string]string `json:"archived"`
	}
	if err := call(asPassenger("crew"), a.s.history, map[string]any{"path": ferryFile}, &hist); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	want := []map[string]string{
		{"name": imported, "date": "", "version": "", "source": "imported"},
		{"name": regen, "date": "2020-01-01", "version": "1", "source": "regen"},
		{"name": path.Base(file), "date": today, "version": "1.10", "source": "published"},
	}
	if fmt.Sprint(hist.Archived) != fmt.Sprint(want) {
		t.Errorf("archived = %v, want %v", hist.Archived, want)
	}

	get := func(req map[string]any) (pdfReply, string) {
		t.Helper()
		req["group_id"], req["path"] = "crew", ferryFile
		var reply pdfReply
		if err := call(asPassenger("crew"), a.s.pdf, req, &reply); err != nil {
			t.Fatal(err)
		}
		checkPDFLink(t, &reply)
		return reply, string(a.pdfs.data[reply.FileID])
	}
	draws := len(a.drawn)
	reply, data := get(map[string]any{})
	if reply.Name != path.Base(file) || data != a.trunkFile(file) || reply.Bytes != len(data) {
		t.Errorf("the page's PDF: %+v %q", reply, data)
	}
	if _, data := get(map[string]any{"archived": imported}); data != "%PDF scanned" {
		t.Errorf("by name: %q", data)
	}
	if len(a.drawn) != draws {
		t.Error("an archived PDF was drawn again")
	}
	err := call(asPassenger("crew"), a.s.pdf, map[string]any{"group_id": "crew", "path": ferryFile, "archived": "lost_regen.pdf"}, nil)
	if !errors.Is(err, errPDFNotFound) {
		t.Errorf("a name the page does not have: %v", err)
	}

	// Text with no PDF of its own is drawn, older records or not.
	a.repo.land("", map[string]*string{ferryFile: str(ferryText("west"))})
	if _, data := get(map[string]any{}); len(a.drawn) != draws+1 || !strings.HasPrefix(data, "%PDF-1.7") {
		t.Errorf("a page changed since: %d draws, %q", len(a.drawn)-draws, data)
	}
}

// A draft written outside the wiki that adds a page under pdf/ would be served
// by reload without ever being validated, so a publish refuses it.
func TestPublishRefusesPageUnderPDF(t *testing.T) {
	a := newArchiveRig(t)
	trunk := a.repo.heads[""]
	text := page("Timetable", "Sailings.")
	a.repo.newDraft("sneak", "cam@example.com", map[string]*string{"pdf/x.md": &text})

	out := a.publish(t, map[string]any{"draft": "sneak"})
	if out.Status != statusInvalid || out.OK || !strings.Contains(out.Message, "pdf/x.md") {
		t.Fatalf("%+v", out)
	}
	if a.repo.heads[""] != trunk || a.trunkFile("pdf/x.md") != "" || len(a.repo.published) != 0 {
		t.Error("a refused publish published")
	}
}
