package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// filesStoreServer fakes the omni Files API the server backend reads, holding
// one page, home.md.
func filesStoreServer(t *testing.T) *httptest.Server {
	t.Helper()
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(page("Home", "Welcome.")))
			return
		}
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := map[string]any{"filesDownloadURL": ts.URL + "/home.md"}
		if strings.Contains(req.Query, "folders(") {
			data = map[string]any{
				"files":   []any{map[string]any{"id": "f1", "filename": "home.md", "confirmedAt": "2026-01-01T00:00:00Z"}},
				"folders": []any{},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(ts.Close)
	return ts
}

// omniClient is the plugin's client to the server at url, holding key.
func omniClient(t testing.TB, url, key string) *plugin.Client {
	t.Helper()
	c, err := plugin.NewClient(plugin.Credentials{Endpoint: url + "/query", APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestServerStore_BrowsesAndRefusesTheRest runs the handlers over the server
// backend as buildSource makes it: reading works, and everything a capability
// is needed for answers errNeeds, naming it.
func TestServerStore_BrowsesAndRefusesTheRest(t *testing.T) {
	ts := filesStoreServer(t)
	src, at, err := buildSource(omniClient(t, ts.URL, "key"), Config{Backend: "server"})
	if err != nil || at != nil {
		t.Fatalf("buildSource: at set %v, err %v", at != nil, err)
	}
	s := &server{src: src}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		fn   plugin.HandleFunc
		req  string
		want string
	}{
		"tree":      {s.tree, `{}`, `"Home"`},
		"page":      {s.page, `{"slug":"home"}`, `Welcome.`},
		"page_path": {s.pagePath, `{"title":"Home"}`, `home-2.md`},
		"get_page":  {s.getPageTool, `{"slug":"home"}`, `Welcome.`},
		"find":      {s.findPagesTool, `{"query":"home"}`, `/home`},
		"refresh":   {s.refresh, `{}`, `"ok":true`},
	} {
		out, err := c.fn(context.Background(), []byte(c.req))
		if err != nil || !strings.Contains(string(out), c.want) {
			t.Errorf("%s: %s, err %v; want %s", name, out, err, c.want)
		}
	}

	const (
		versions, commit, drafts = backend.CapVersions, backend.CapCommit, backend.CapDrafts
		publish, files, blobs    = backend.CapPublish, backend.CapDraftFiles, backend.CapBlobs
	)
	signReq := `{"draft":"d","title":"x","page":"home.md","path":"home.md","pages":[{"path":"home.md","fingerprint":"v1:x"}]}`
	for name, c := range map[string]struct {
		fn   plugin.HandleFunc
		req  string
		need backend.Capability
	}{
		"save":                 {s.save, `{"slug":"home","source":"---\ntitle: H\n---\nx\n"}`, commit},
		"save_many":            {s.saveMany, `{"message":"m","deletes":[{"path":"home.md"}]}`, commit},
		"tree of a draft":      {s.tree, `{"draft":"d"}`, drafts},
		"page of a draft":      {s.page, `{"slug":"home","draft":"d"}`, drafts},
		"page at a version":    {s.page, `{"slug":"home","version":"abc"}`, versions},
		"page_path of a draft": {s.pagePath, `{"title":"t","draft":"d"}`, drafts},
		"history":              {s.history, `{"slug":"home"}`, versions},
		"history of a draft":   {s.history, `{"slug":"home","draft":"d"}`, drafts},
		"history.restore":      {s.historyRestore, `{"slug":"home","version":"abc"}`, versions},
		"validate":             {s.validate, `{}`, versions},
		"inbound":              {s.inbound, `{"paths":["home.md"]}`, versions},
		"image.read":           {s.imageRead, `{"slug":"home","ref":"images/x.png"}`, blobs},
		"image.upload":         {s.imageUpload, `{"name":"x.png","type":"image/png","size":9}`, blobs},
		"image.save":           {s.imageSave, `{"slug":"home","ref":"images/x.png","file_id":"f"}`, blobs},
		"pdf.outline of draft": {s.pdfOutline, `{"guide":"home.md","draft":"d"}`, drafts},
		"drafts.list":          {s.draftsList, `{}`, drafts},
		"draft.details":        {s.draftDetails, `{"draft":"d"}`, drafts},
		"draft.assign":         {s.draftAssign, `{"draft":"d","assignee":"a@example.com"}`, files},
		"draft.rename":         {s.draftRename, `{"draft":"d","name":"n"}`, files},
		"draft.create":         {s.draftCreate, `{"name":"n"}`, drafts},
		"draft.publish":        {s.draftPublish, `{"draft":"d"}`, publish},
		"draft.discard":        {s.draftDiscard, `{"draft":"d"}`, files},
		"draft.discard_any":    {s.draftDiscardAny, `{"draft":"d"}`, drafts},
		"draft.pages":          {s.draftPages, `{"draft":"d"}`, drafts},
		"draft.comments":       {s.draftComments, `{"draft":"d"}`, files},
		"draft.comment":        {s.draftComment, `{"draft":"d","comment":"c"}`, files},
		"review.read":          {s.reviewRead, `{"draft":"d","path":"home.md"}`, files},
		"review.comment":       {s.reviewComment, `{"draft":"d","path":"home.md","review":{"v":1}}`, files},
		"review.write":         {s.reviewWrite, `{"draft":"d","path":"home.md","review":{"v":1}}`, files},
		"signatures.state":     {s.signaturesState, signReq, drafts},
		"signatures.request":   {s.signaturesRequest, signReq, drafts},
		"signatures.unrequest": {s.signaturesUnrequest, signReq, drafts},
		"signatures.history":   {s.signaturesHistory, signReq, publish},
		"sign":                 {s.signPages, signReq, drafts},
		"sign.withdraw":        {s.signWithdraw, signReq, drafts},
	} {
		// fresh is a signed-in person, which the signing handlers ask first.
		_, err := c.fn(fresh(ana), []byte(c.req))
		if !errors.Is(err, errDraftsNeedGit) || !strings.Contains(err.Error(), `"`+string(c.need)+`"`) {
			t.Errorf("%s: err = %v, want it to need %q", name, err, c.need)
		}
	}
}

// TestNoConcreteGitStoreOutsideBackend is the rule that the plugin asks a
// store what it can do: no non-test Go file outside internal/backend names
// GitContentSource, the construction site aside.
func TestNoConcreteGitStoreOutsideBackend(t *testing.T) {
	// The lines that may name it, by file, and why.
	allowed := map[string]string{
		// gitOpener is where the git store is built; its callers see a Store.
		"main.go": "src, err := backend.NewGitContentSource(omni, worktree)",
	}
	seen := map[string]int{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path == filepath.Join("internal", "backend") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if !strings.Contains(line, "GitContentSource") {
				continue
			}
			seen[path]++
			if strings.TrimSpace(line) != allowed[filepath.ToSlash(path)] || seen[path] > 1 {
				t.Errorf("%s:%d names the concrete git store; ask for a capability with backend.As: %s",
					path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for path := range allowed {
		if seen[path] == 0 {
			t.Errorf("%s no longer names the git store; take it off the list", path)
		}
	}
}
