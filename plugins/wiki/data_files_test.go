package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// dataOut is what the tests read of the answers of wiki.save_many, wiki.validate and
// wiki.draft.publish.
type dataOut struct {
	Status    string                `json:"status"`
	Draft     string                `json:"draft"`
	Versions  map[string]string     `json:"versions"`
	NewErrors []pathFinding         `json:"new_errors"`
	Files     []validate.FileResult `json:"files"`
	Counts    validate.Counts       `json:"counts"`
}

func callData(t *testing.T, fn plugin.HandleFunc, req any) (out dataOut) {
	t.Helper()
	if err := json.Unmarshal(callHandler(t, fn, req), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type obj = map[string]any

func TestCheckDataPath(t *testing.T) {
	for _, p := range []string{"a.json", "guides/tides.CSV", "guides/x.yaml", "x.yml", "deep/er/words.txt", "guides/static/x.txt"} {
		if err := checkDataPath(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range []string{"", ".json", "a.md", "a.png", "a.json.sh", "/a.json", "../a.json", "a//b.json", "a/../b.json", `a\b.json`,
		".hidden.json", ".git/x.txt", ".ci/run.yml", "guides/.x/a.json", "static/x.json", "static/a/x.json", "pdf/x.txt", "_drafts/x.txt"} {
		if err := checkDataPath(p); err == nil {
			t.Errorf("%q is accepted", p)
		}
	}
}

// TestDataFiles_ListAndRead: the listing is the data files of the asked tree and is
// only there when asked for; reading gives the file as it is.
func TestDataFiles_ListAndRead(t *testing.T) {
	yaml := "---\ntitle: not front matter\n---\nrest: 1\n"
	s, r := wtServer(t, map[string]string{
		"guides/tides.md": page("Tides", "[levels](levels.json)"), "guides/levels.json": `{"a": 1}`, "guides/set.yaml": yaml,
		".ci.yml": "x: 1", "static/map.json": "{}", "guides/quay.png": "png",
	})
	r.newDraft("d1", "ana@example.com", map[string]*string{"new.csv": str("a,b\n"), "guides/levels.json": nil})

	list := func(req obj) []string {
		t.Helper()
		var out treeResponse
		if err := json.Unmarshal(callHandler(t, s.tree, req), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	if got := list(obj{}); got != nil {
		t.Errorf("listed unasked: %v", got)
	}
	if got := list(obj{"data": true}); !slices.Equal(got, []string{"guides/levels.json", "guides/set.yaml"}) {
		t.Errorf("published: %v", got)
	}
	if got := list(obj{"data": true, "draft": "d1"}); !slices.Equal(got, []string{"guides/set.yaml", "new.csv"}) {
		t.Errorf("draft: %v", got)
	}

	read := func(req obj) (out pageResponse) {
		t.Helper()
		if err := json.Unmarshal(callHandler(t, s.page, req), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := read(obj{"path": "guides/set.yaml"})
	if got.Source != yaml || got.Body != yaml || got.FrontMatter != "" || got.Title != "set.yaml" || got.Version != ver(yaml) || got.Head == "" {
		t.Errorf("read: %+v", got)
	}
	if got := read(obj{"path": "guides/set.yaml", "version": ver(`{"a": 1}`)}); got.Source != `{"a": 1}` {
		t.Errorf("read by version: %+v", got)
	}
	if got := read(obj{"link": "levels.json#x", "from": "guides/tides.md"}); got.Path != "guides/levels.json" {
		t.Errorf("read by link: %+v", got)
	}
	for _, req := range []obj{{"path": "guides/none.json"}, {"path": "new.csv"}, {"path": "guides/levels.json", "draft": "d1"},
		{"link": "/none.csv"}, {"link": "/static/map.json"}, {"link": "/.ci.yml"}} {
		if err := callHandlerErr(t, s.page, req); codeOf(err) != plugin.CodeNotFound {
			t.Errorf("%v: %v", req, err)
		}
	}
	for _, p := range []string{".ci.yml", "static/map.json", "../x.json"} {
		if err := callHandlerErr(t, s.page, obj{"path": p}); err == nil {
			t.Errorf("%s was read", p)
		}
	}
	if err := callHandlerErr(t, s.history, obj{"path": "guides/none.json"}); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("history of nothing: %v", err)
	}
	callHandler(t, s.history, obj{"path": "guides/set.yaml"})
}

func TestDataFiles_ReadOnlyText(t *testing.T) {
	s, _ := wtServer(t, map[string]string{"a.md": page("A", "x"), "big.txt": strings.Repeat("x", maxDataFile+1), "latin.csv": "caf\xe9"})
	for _, p := range []string{"big.txt", "latin.csv"} {
		if err := callHandlerErr(t, s.page, obj{"path": p}); codeOf(err) != plugin.CodeNotAllowed {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// TestDataFiles_Save: data files ride a save with pages, under the same stale check,
// and are written as they were sent.
func TestDataFiles_Save(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "x"), "old.csv": "1,2\n"})
	yaml := "---\na: 1\n---\n"
	out := callData(t, s.saveMany, obj{"message": "Data", "files": []obj{
		{"path": "a.md", "source": page("A", "[y](set.yaml)"), "base_version": ver(page("A", "x"))},
		{"path": "set.yaml", "source": yaml, "base_version": ""},
		{"path": "empty.txt", "source": "", "base_version": ""},
		{"path": "sub/new.csv", "source": "1,2\n", "base_version": "", "moved_from": "old.csv"},
	}, "deletes": []obj{{"path": "old.csv", "base_version": ver("1,2\n")}}})
	if out.Status != statusSaved || out.Versions["set.yaml"] != ver(yaml) {
		t.Fatalf("%+v", out)
	}
	got := r.tree(out.Draft)
	if _, there := got["old.csv"]; there || got["set.yaml"] != yaml || got["sub/new.csv"] != "1,2\n" {
		t.Errorf("draft: %v", got)
	}
	if again := callData(t, s.saveMany, obj{"message": "x", "draft": out.Draft, "files": []obj{{"path": "set.yaml", "source": "b: 1\n", "base_version": ver("other")}}}); again.Status != statusStale {
		t.Errorf("stale: %+v", again)
	}
	// Without a base the file has to be there.
	if again := callData(t, s.saveMany, obj{"message": "x", "draft": out.Draft, "files": []obj{{"path": "set.yaml", "source": "b: 1\n"}}}); again.Status != statusSaved {
		t.Errorf("no base: %+v", again)
	}
	if err := callHandlerErr(t, s.saveMany, obj{"message": "x", "draft": out.Draft, "files": []obj{{"path": "none.yaml", "source": "b: 1\n"}}}); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("no base, no file: %v", err)
	}
	for name, file := range map[string]obj{
		"body":            {"path": "x.txt", "body": "x", "base_version": ""},
		"nothing":         {"path": "x.txt", "base_version": ""},
		"dot file":        {"path": ".x.yml", "source": "x", "base_version": ""},
		"dot folder":      {"path": ".ci/x.yml", "source": "x", "base_version": ""},
		"static":          {"path": "static/x.txt", "source": "x", "base_version": ""},
		"outside":         {"path": "../x.txt", "source": "x", "base_version": ""},
		"other extension": {"path": "x.sh", "source": "x", "base_version": ""},
		"too large":       {"path": "x.txt", "source": strings.Repeat("x", maxDataFile+1), "base_version": ""},
		"from a page":     {"path": "x.txt", "source": "x", "base_version": "", "moved_from": "a.md"},
		"review":          {"path": "x.txt", "source": "x", "base_version": "", "review": obj{"comments": []obj{{"id": "c1", "text": "x"}}}},
	} {
		before := r.commitCalls
		if err := callHandlerErr(t, s.saveMany, obj{"message": "x", "files": []obj{file}, "deletes": []obj{{"path": "a.md"}}}); err == nil || r.commitCalls != before {
			t.Errorf("%s: err %v, %d commits", name, err, r.commitCalls-before)
		}
	}
	// A deleted file that a page links to breaks the page.
	if broken := callData(t, s.saveMany, obj{"message": "x", "draft": out.Draft, "files": []obj{}, "deletes": []obj{{"path": "set.yaml"}}}); broken.Status != statusInvalid || len(broken.NewErrors) != 1 || broken.NewErrors[0].Path != "a.md" {
		t.Errorf("delete of a linked file: %+v", broken)
	}
}

// TestDataFiles_InvalidJSON: a save or publish that breaks a .json file is refused with
// a finding on it; one that finds it broken is not.
func TestDataFiles_InvalidJSON(t *testing.T) {
	bad := "{\n  \"a\": 1,\n  \"é\": }\n"
	s, r := wtServer(t, map[string]string{"a.md": page("A", "x"), "ok.json": "{}", "was.json": "{old"})
	save := func(p, source string, base string) dataOut {
		return callData(t, s.saveMany, obj{"message": "x", "files": []obj{{"path": p, "source": source, "base_version": base}}})
	}
	out := save("ok.json", bad, ver("{}"))
	if out.Status != statusInvalid || len(out.NewErrors) != 1 || r.commitCalls != 0 {
		t.Fatalf("%+v", out)
	}
	if e := out.NewErrors[0]; e.Path != "ok.json" || e.Code != codeInvalidJSON || e.Line != 3 || e.Column != 8 || !strings.HasPrefix(e.Message, "Invalid JSON: line 3: ") {
		t.Errorf("finding: %+v", e)
	}
	for name, got := range map[string]dataOut{
		"was broken": save("was.json", "{still", ver("{old")),
		"empty":      save("ok.json", " \n", ver("{}")),
		"yaml":       save("x.yaml", "{", ""),
		"json":       save("new.json", `[1.50, "x"]`, ""),
	} {
		if got.Status != statusSaved {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if v := callData(t, s.validate, obj{"files": []obj{{"path": "a.md", "source": page("A", "y")}, {"path": "ok.json", "source": bad}, {"path": "was.json", "source": "{x"}}}); v.Counts.Errors != 2 || v.Counts.NewErrors != 1 {
		t.Errorf("validate: %+v", v)
	} else if !slices.IsSortedFunc(v.Files, func(a, b validate.FileResult) int { return strings.Compare(a.Path, b.Path) }) {
		t.Errorf("files out of order: %+v", v.Files)
	}

	// Written past the wiki, so nobody checked it.
	r.newDraft("d1", "ana@example.com", map[string]*string{"ok.json": str(bad), "was.json": str("{more")})
	if v := callData(t, s.validate, obj{"draft": "d1", "scope": "draft"}); v.Counts.Errors != 2 || v.Counts.NewErrors != 1 {
		t.Errorf("validate the draft: %+v", v)
	}
	if v := callData(t, s.validate, obj{"draft": "d1", "scope": "draft", "removed": []string{"ok.json"}}); v.Counts.NewErrors != 0 {
		t.Errorf("validate the draft without the file: %+v", v)
	}
	if got := publish(t, s, "d1"); got.Status != "invalid" || len(got.NewErrors) != 1 || got.NewErrors[0].Path != "ok.json" {
		t.Errorf("publish: %+v", got)
	}
	r.land("d1", map[string]*string{"ok.json": str("[]")})
	if got := publish(t, s, "d1"); got.Status != "published" || r.trunk["ok.json"] != "[]" {
		t.Errorf("publish when mended: %+v", got)
	}
}

// dataSrc is a worktree whose files can be exported.
type dataSrc struct {
	*wtView
	*fakeImageGit
}

func (v dataSrc) Capabilities() []backend.Capability {
	return append(v.wtView.Capabilities(), backend.CapBlobs)
}

func TestDataRead(t *testing.T) {
	s, r := wtServer(t, map[string]string{"guides/a.md": page("A", "x"), "guides/x.json": "{}", ".x.json": "{}", "guides/b.md": page("B", "x"),
		"guides/Plan of the quay.pdf": "%PDF", "guides/run.sh": "#!", "pdf/old.pdf": "%PDF"})
	git := &fakeImageGit{exportID: "f-1"}
	s.src, s.files = dataSrc{r.at(""), git}, &fakeFiles{}
	call := func(req obj) (out map[string]any) {
		t.Helper()
		if err := json.Unmarshal(callHandler(t, asCaller(s.dataRead), req), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, req := range []obj{{"path": "guides/x.json"}, {"link": "x.json", "from": "guides/a.md"}, {"link": "/guides/x.json"}} {
		if got := call(req); got["path"] != "guides/x.json" || got["name"] != "x.json" || got["url"] != "https://storage.test/f-1?sig=s" || got["expires_at"] == nil {
			t.Errorf("%v: %v", req, got)
		}
	}
	if e := git.exports[0]; e.path != "guides/x.json" || e.groupID != "g1" || e.worktree != "" {
		t.Errorf("export: %+v", e)
	}
	for _, req := range []obj{{"path": "guides/Plan of the quay.pdf"}, {"link": "Plan%20of%20the%20quay.pdf", "from": "guides/a.md"},
		{"link": "/guides/Plan of the quay.pdf#page=2"}} {
		if got := call(req); got["path"] != "guides/Plan of the quay.pdf" || got["name"] != "Plan of the quay.pdf" || got["url"] == nil {
			t.Errorf("%v: %v", req, got)
		}
	}
	n := len(git.exports)
	for _, req := range []obj{{}, {"path": "guides/a.md"}, {"path": ".x.json"}, {"path": "../x.json"}, {"path": "guides/run.sh"}, {"link": "/guides/b"},
		{"link": "/guides/run.sh"}, {"link": "/pdf/old.pdf"}, {"path": "pdf/old.pdf"}, {"path": "static/x.png"}, {"link": "/guides/none.pdf"},
		{"link": "/.x.json"}, {"path": "guides/x.json", "link": "x.json"}} {
		if err := callHandlerErr(t, asCaller(s.dataRead), req); err == nil {
			t.Errorf("%v was answered", req)
		}
	}
	if len(git.exports) != n {
		t.Errorf("exported for a refusal: %+v", git.exports[n:])
	}
	git.missing = true
	if got := call(obj{"path": "guides/gone.json", "draft": "d1"}); got["missing"] != true {
		t.Errorf("missing: %v", got)
	}
}
