package main

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

type fakePDFStore struct {
	mu           sync.Mutex
	files        map[string][]byte
	ids          map[string]string
	nextID       int
	findCalls    int
	storeCalls   int
	storeByGroup map[string]int
}

func newFakePDFStore() *fakePDFStore {
	return &fakePDFStore{
		files:        map[string][]byte{},
		ids:          map[string]string{},
		storeByGroup: map[string]int{},
	}
}

func (f *fakePDFStore) key(groupID, filename string) string {
	return groupID + "\x00" + filename
}

func (f *fakePDFStore) findPDF(_ context.Context, groupID, filename string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findCalls++
	if id, ok := f.ids[f.key(groupID, filename)]; ok {
		return id, true, nil
	}
	return "", false, nil
}

func (f *fakePDFStore) storePDF(_ context.Context, groupID, filename string, data []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storeCalls++
	f.storeByGroup[groupID]++
	f.nextID++
	id := "pdf-" + strconv.Itoa(f.nextID)
	f.files[f.key(groupID, filename)] = append([]byte(nil), data...)
	f.ids[f.key(groupID, filename)] = id
	return id, nil
}

func asCallerGroup(group string, fn func(context.Context, []byte) ([]byte, error)) func(context.Context, []byte) ([]byte, error) {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		return fn(plugin.WithIdentity(ctx, plugin.Identity{
			UserID: "u-1", GroupIDs: []string{group},
		}), body)
	}
}

func newPDFServer(t *testing.T, pdfs *fakePDFStore) (*server, *fakeSource) {
	t.Helper()
	files := map[string]string{
		"content/en/ferry.md":        "---\ntitle: Harbour Ferry\nversion: 1.0\nowner: Harbour Master\n---\nBody of the harbour ferry service.\n",
		"content/en/harbour.md":      "---\ntitle: Harbour\n---\nSee [Ferry](ferry.md).\n",
		"content/en/guide.md":        "---\ntitle: Ferry Guide\npartial: true\n---\n# Harbour\nharbour.md\nferry.md\n",
		"content/en/guide-locked.md": "---\ntitle: Locked Guide\n---\n# Harbour\nharbour.md\nferry.md\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs, pdfs: pdfs, scope: sign.Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en"}}}
	s.gitAt = func(string) (draftStore, error) { return fs, nil }
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s, fs
}

func callPDF(t *testing.T, fn func(context.Context, []byte) ([]byte, error), req any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(req)
	out, err := fn(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	var res map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPDFPage(t *testing.T) {
	pdfs := newFakePDFStore()
	s, _ := newPDFServer(t, pdfs)
	var lastDoc pdf.Document
	orig := buildPDF
	buildPDF = func(doc pdf.Document) ([]byte, error) {
		lastDoc = doc
		return []byte("PDF-BYTES"), nil
	}
	defer func() { buildPDF = orig }()

	h := asCallerGroup("g1", s.pdf)
	res := callPDF(t, h, map[string]any{
		"group_id": "g1",
		"path":     "content/en/ferry.md",
	})
	if res["file_id"] == "" {
		t.Fatalf("no file_id: %v", res)
	}
	if int(res["pages"].(float64)) != 1 {
		t.Fatalf("pages = %v", res["pages"])
	}
	if res["partial"] != false {
		t.Fatalf("partial = %v", res["partial"])
	}
	if res["left_out"] == nil {
		t.Fatalf("left_out nil")
	}
	if pdfs.storeCalls != 1 || pdfs.storeByGroup["g1"] != 1 {
		t.Fatalf("storeCalls = %d", pdfs.storeCalls)
	}
	if lastDoc.Title != "Harbour Ferry" {
		t.Fatalf("title = %q", lastDoc.Title)
	}
	if lastDoc.Draft {
		t.Fatalf("draft true")
	}
	if len(lastDoc.Facts) == 0 {
		t.Fatalf("no facts")
	}
}

func TestPDFDraft(t *testing.T) {
	pdfs := newFakePDFStore()
	s, _ := newPDFServer(t, pdfs)
	var lastDoc pdf.Document
	orig := buildPDF
	buildPDF = func(doc pdf.Document) ([]byte, error) {
		lastDoc = doc
		return []byte("PDF-BYTES"), nil
	}
	defer func() { buildPDF = orig }()

	// create a draft worktree containing a copy of the ferry page
	fs := s.src.(*fakeSource)
	fs.files["content/en/ferry.md"] = fakeFile{content: "---\ntitle: Harbour Ferry\nversion: 1.0\nowner: Harbour Master\n---\nDraft body.\n", version: "v-draft"}
	// reload not needed; draft reads on demand

	h := asCallerGroup("g1", s.pdf)
	res := callPDF(t, h, map[string]any{
		"group_id": "g1",
		"path":     "content/en/ferry.md",
		"draft":    "wt-1",
	})
	if res["file_id"] == "" {
		// partial? no, whole doc stored; draft whole docs stored too
	}
	if !lastDoc.Draft {
		t.Fatalf("draft not set")
	}
	for _, pg := range lastDoc.Pages {
		if len(pg.Signed) != 0 {
			t.Fatalf("signature present in draft")
		}
	}
	_ = res
}

func TestPDFGuidePartial(t *testing.T) {
	pdfs := newFakePDFStore()
	s, _ := newPDFServer(t, pdfs)
	var lastDoc pdf.Document
	orig := buildPDF
	buildPDF = func(doc pdf.Document) ([]byte, error) {
		lastDoc = doc
		return []byte("PDF-BYTES"), nil
	}
	defer func() { buildPDF = orig }()

	h := asCallerGroup("g1", s.pdf)

	// refused without partial: true
	_, err := h(context.Background(), mustJSON(t, map[string]any{
		"group_id": "g1",
		"guide":    "content/en/guide-locked.md",
		"exclude":  []string{"ferry.md"},
	}))
	if err == nil {
		t.Fatalf("expected refusal")
	}

	// allowed with partial: true
	res := callPDF(t, h, map[string]any{
		"group_id": "g1",
		"guide":    "content/en/guide.md",
		"exclude":  []string{"ferry.md"},
	})
	if res["partial"] != true {
		t.Fatalf("partial = %v", res["partial"])
	}
	if pdfs.storeCalls != 0 {
		t.Fatalf("stored partial: %d", pdfs.storeCalls)
	}
	lo, _ := res["left_out"].([]any)
	if len(lo) == 0 {
		t.Fatalf("no left_out reported")
	}
	if lastDoc.Stamp == "" || !hasPrefix(lastDoc.Stamp, "Generated ") {
		t.Fatalf("stamp = %q", lastDoc.Stamp)
	}
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

func TestPDFNoAccess(t *testing.T) {
	pdfs := newFakePDFStore()
	s, _ := newPDFServer(t, pdfs)
	orig := buildPDF
	buildPDF = func(doc pdf.Document) ([]byte, error) { return []byte("PDF"), nil }
	defer func() { buildPDF = orig }()

	// non-member
	hNonMember := asCallerGroup("g2", s.pdf)
	_, err1 := hNonMember(context.Background(), mustJSON(t, map[string]any{
		"group_id": "g1",
		"path":     "content/en/ferry.md",
	}))
	// missing page
	hMember := asCallerGroup("g1", s.pdf)
	_, err2 := hMember(context.Background(), mustJSON(t, map[string]any{
		"group_id": "g1",
		"path":     "content/en/nope.md",
	}))
	if err1 == nil || err2 == nil {
		t.Fatalf("expected errors: %v %v", err1, err2)
	}
	if err1.Error() != err2.Error() {
		t.Fatalf("errors differ: %q vs %q", err1, err2)
	}
	if !contains(err1.Error(), "page not found") {
		t.Fatalf("error = %q", err1)
	}
	if pdfs.storeCalls != 0 {
		t.Fatalf("stored on no access")
	}
}

func TestPDFRepeatIsStored(t *testing.T) {
	pdfs := newFakePDFStore()
	s, _ := newPDFServer(t, pdfs)
	orig := buildPDF
	draws := 0
	buildPDF = func(doc pdf.Document) ([]byte, error) {
		draws++
		return []byte("PDF-BYTES"), nil
	}
	defer func() { buildPDF = orig }()

	h1 := asCallerGroup("g1", s.pdf)
	res1 := callPDF(t, h1, map[string]any{
		"group_id": "g1",
		"path":     "content/en/ferry.md",
	})
	h2 := asCallerGroup("g2", s.pdf)
	// make caller a member of g2 by using g2 identity requesting g2
	res2 := callPDF(t, h2, map[string]any{
		"group_id": "g2",
		"path":     "content/en/ferry.md",
	})
	// second call in same group
	res3 := callPDF(t, h1, map[string]any{
		"group_id": "g1",
		"path":     "content/en/ferry.md",
	})

	if res1["file_id"] == res3["file_id"] {
		// good
	} else {
		t.Fatalf("repeat file_id differs: %v vs %v", res1["file_id"], res3["file_id"])
	}
	if res1["file_id"] == res2["file_id"] {
		t.Fatalf("different groups share file_id")
	}
	if draws != 2 {
		t.Fatalf("draws = %d, want 2", draws)
	}
	if pdfs.storeCalls != 2 {
		t.Fatalf("storeCalls = %d, want 2", pdfs.storeCalls)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, _ := json.Marshal(v)
	return b
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
