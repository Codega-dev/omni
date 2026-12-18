package backend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"example.com/omni/plugin"
)

// gitStub emulates the git plugin's HTTP handlers with canned state,
// capturing write bodies for authorship assertions.
type gitStub struct {
	mu      sync.Mutex
	files   map[string]string // path → content (default worktree)
	writes  []map[string]any
	wts     []string
	lsCalls int
	commits []map[string]any
	// commitReply, when set, replaces the canned committed answer.
	commitReply string
	// publishReply/publishStatus, when set, replace the canned publish answer.
	publishReply  string
	publishStatus int
	publishes     []map[string]any
}

func (s *gitStub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/plugin/git.ls", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var req struct {
			Prefix string `json:"prefix"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.lsCalls++
		type file struct {
			Path    string `json:"path"`
			Version string `json:"version"`
		}
		files := []file{}
		if req.Prefix == "" {
			files = []file{{"a.md", "v-a"}, {"docs/b.md", "v-b"}, {"img/logo.png", "v-logo"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"head": "head-1", "files": files})
	})
	mux.HandleFunc("/plugin/git.read", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var req struct {
			Path    string `json:"path"`
			Version string `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Version != "" {
			if req.Version != "v-old" {
				http.Error(w, "unknown version", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content_b64": base64.StdEncoding.EncodeToString([]byte("old text")),
			})
			return
		}
		content, ok := s.files[req.Path]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content_b64": base64.StdEncoding.EncodeToString([]byte(content)),
		})
	})
	mux.HandleFunc("/plugin/git.commit", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.commits = append(s.commits, req)
		reply := s.commitReply
		s.mu.Unlock()
		if reply == "" {
			reply = `{"status":"committed","worktree":"ada-save-it","commit":"c1","created":true,"pushed":true,"versions":{"a.md":"v2","gone.md":""}}`
		}
		w.Write([]byte(reply))
	})
	mux.HandleFunc("/plugin/git.write", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.writes = append(s.writes, req)
		s.mu.Unlock()
		wt, _ := req["worktree"].(string)
		if wt == "" {
			wt = "ada-forked-doc"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"worktree": wt, "commit": "abc123"})
	})
	mux.HandleFunc("/plugin/git.remove", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/plugin/git.worktrees.list", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		type wt struct {
			ID     string `json:"id"`
			Branch string `json:"branch"`
		}
		var out []wt
		for _, id := range s.wts {
			out = append(out, wt{ID: id, Branch: id})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"worktrees": out})
	})
	mux.HandleFunc("/plugin/git.worktrees.create", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.wts = append(s.wts, "wt-"+req.Name)
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"worktree": "wt-" + req.Name})
	})
	mux.HandleFunc("/plugin/git.worktrees.delete", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/plugin/git.publish", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.publishes = append(s.publishes, req)
		reply, status := s.publishReply, s.publishStatus
		s.mu.Unlock()
		if reply == "" {
			reply = `{"status":"published","commit":"m1","trunk_before":"t1","trunk_after":"m1"}`
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		w.Write([]byte(reply))
	})
	mux.HandleFunc("/plugin/git.changes", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"head":"h1","trunk":"t1","base":"b1","files":[{"path":"a.md","status":"M","version":"v2","old_version":"v1"},{"path":"gone.md","status":"D","version":"","old_version":"v3"}]}`))
	})
	mux.HandleFunc("/plugin/git.drafts.meta.read", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Worktree string `json:"worktree"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Worktree != "wt-x" {
			w.Write([]byte(`{"version":"","files":{}}`))
			return
		}
		dj := base64.StdEncoding.EncodeToString([]byte(`{"schema":1,"id":"wt-x","creator":"ana@example.com","assignee":"","name":"Fix it"}`))
		w.Write([]byte(`{"version":"m1","files":{"draft.json":"` + dj + `"}}`))
	})
	return mux
}

func testGitSource(t *testing.T, stub *gitStub) *GitContentSource {
	t.Helper()
	ts := httptest.NewServer(stub.handler())
	t.Cleanup(ts.Close)
	src, err := NewGitContentSource(ts.URL+"/query", "key", "")
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// TestGit_WriteForksAndForwardsAuthor proves a default-branch write returns
// the forked id and carries the ctx identity as explicit author fields,
// while a draft write rides without forking.
func TestGit_WriteForksAndForwardsAuthor(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := context.Background()

	wt, err := src.Write(ctx, "", "a.md", []byte("---\ntitle: A\n---\n# x\n"), "Update a")
	if err != nil {
		t.Fatal(err)
	}
	if wt != "ada-forked-doc" {
		t.Errorf("worktree = %q, want the forked id", wt)
	}
	wt2, err := src.Write(ctx, wt, "a.md", []byte("---\ntitle: A\n---\n# y\n"), "Update a")
	if err != nil {
		t.Fatal(err)
	}
	if wt2 != wt {
		t.Errorf("second write worktree = %q, want the ride %q", wt2, wt)
	}
	if len(stub.writes) != 2 {
		t.Fatalf("writes = %d, want 2", len(stub.writes))
	}
	if stub.writes[0]["message"] != "Update a" {
		t.Errorf("message = %v", stub.writes[0]["message"])
	}
	if _, ok := stub.writes[0]["author_name"]; ok {
		t.Errorf("anonymous ctx forwarded author fields: %v", stub.writes[0])
	}
}

// TestGit_WriteForwardsIdentity proves an authenticated ctx travels as
// explicit author fields so commits carry the end user, not the plugin.
func TestGit_WriteForwardsIdentity(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{
		UserID: "u-1", Email: "ada@example.com",
	})
	if _, err := src.Write(ctx, "", "a.md", []byte("x"), "msg"); err != nil {
		t.Fatal(err)
	}
	if len(stub.writes) != 1 {
		t.Fatalf("writes = %d", len(stub.writes))
	}
	if stub.writes[0]["author_name"] != "ada" || stub.writes[0]["author_email"] != "ada@example.com" {
		t.Errorf("author fields = %v", stub.writes[0])
	}
}

// TestGit_DraftLifecycle proves list/create/publish/discard round-trip
// through the worktrees ops with branch names surfaced.
func TestGit_DraftLifecycle(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := context.Background()

	d, err := src.CreateDraft(ctx, "my-draft")
	if err != nil {
		t.Fatal(err)
	}
	if d.ID != "wt-my-draft" || d.Name != "my-draft" {
		t.Errorf("draft = %+v", d)
	}
	drafts, err := src.ListDrafts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 || drafts[0].ID != "wt-my-draft" {
		t.Errorf("drafts = %+v", drafts)
	}
	if err := src.DiscardDraft(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
}

// TestGit_ReadMissingIsError proves a missing file surfaces instead of
// decoding to empty content.
func TestGit_ReadMissingIsError(t *testing.T) {
	stub := &gitStub{files: map[string]string{}}
	src := testGitSource(t, stub)
	if _, err := src.Read(context.Background(), "nope.md"); err == nil {
		t.Error("read of missing file succeeded")
	}
}

// TestGit_PublishSendsGuardsAndAuthor proves Publish sends the validated
// commits, delete_after and the caller's identity, and decodes a landed
// publish.
func TestGit_PublishSendsGuardsAndAuthor(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{Email: "ana@example.com"})
	res, err := src.Publish(ctx, PublishRequest{Draft: "wt-x", ExpectHead: "h1", ExpectTrunk: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != PublishPublished || res.Commit != "m1" {
		t.Errorf("res = %+v", res)
	}
	got := stub.publishes[0]
	for k, want := range map[string]any{"worktree": "wt-x", "expect_head": "h1", "expect_trunk": "t1",
		"delete_after": true, "author_email": "ana@example.com"} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
}

// TestGit_PublishRefusalsAreData proves moved, trunk_moved and a conflict
// with its three versions come back as data, not errors.
func TestGit_PublishRefusalsAreData(t *testing.T) {
	for _, tc := range []struct{ reply, status string }{
		{`{"status":"moved","head":"h2"}`, PublishMoved},
		{`{"status":"trunk_moved","trunk":"t2"}`, PublishTrunkMoved},
		{`{"status":"conflict","trunk":"t2","files":[{"path":"a.md","base_version":"b","draft_version":"d","trunk_version":"t"}]}`, PublishConflict},
	} {
		stub := &gitStub{publishReply: tc.reply}
		res, err := testGitSource(t, stub).Publish(context.Background(), PublishRequest{Draft: "wt-x", ExpectHead: "h1"})
		if err != nil || res.Status != tc.status {
			t.Fatalf("%s: res=%+v err=%v", tc.status, res, err)
		}
		if tc.status == PublishConflict && (len(res.Files) != 1 || res.Files[0] != (ConflictFile{"a.md", "b", "d", "t"})) {
			t.Errorf("conflict files = %+v", res.Files)
		}
	}
}

// TestGit_PublishFailuresAreErrors proves a push that did not land and an
// answer with no known status are errors, never a publish.
func TestGit_PublishFailuresAreErrors(t *testing.T) {
	stub := &gitStub{
		publishStatus: http.StatusBadGateway,
		publishReply:  `{"message":"gitrepo: publish did not land (draft \"wt-x\" kept, main reset to origin): push main: rejected"}`,
	}
	_, err := testGitSource(t, stub).Publish(context.Background(), PublishRequest{Draft: "wt-x", ExpectHead: "h1"})
	if err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Errorf("err = %v, want the did-not-land message", err)
	}
	stub = &gitStub{publishReply: `{}`}
	if _, err := testGitSource(t, stub).Publish(context.Background(), PublishRequest{Draft: "wt-x", ExpectHead: "h1"}); err == nil {
		t.Error("an answer with no status reported success")
	}
}

// TestGit_ChangesAndDetails proves the draft's changes and its creator decode
// from git.changes and git.drafts.meta.read, and a draft with no details has
// no creator.
func TestGit_ChangesAndDetails(t *testing.T) {
	src := testGitSource(t, &gitStub{})
	ctx := context.Background()
	ch, err := src.Changes(ctx, "wt-x")
	if err != nil {
		t.Fatal(err)
	}
	if ch.Head != "h1" || ch.Trunk != "t1" || len(ch.Files) != 2 || ch.Files[1] != (Change{"gone.md", "D"}) {
		t.Errorf("changes = %+v", ch)
	}
	d, err := src.DraftDetails(ctx, "wt-x")
	if err != nil || d.Creator != "ana@example.com" || d.Name != "Fix it" {
		t.Errorf("details = %+v, %v", d, err)
	}
	d, err = src.DraftDetails(ctx, "wt-legacy")
	if err != nil || d.Creator != "" {
		t.Errorf("legacy details = %+v, %v", d, err)
	}
}

// TestGit_ListUsesOneLsCall proves List is one git.ls call: .md files come
// back with their blob ids and everything else is an asset.
func TestGit_ListUsesOneLsCall(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := context.Background()
	files, err := src.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "a.md" || files[0].Version != "v-a" || files[1].Path != "docs/b.md" {
		t.Errorf("files = %+v", files)
	}
	assets, err := src.Assets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(assets) != 1 || assets[0].Path != "img/logo.png" || assets[0].Version != "v-logo" {
		t.Errorf("assets = %+v", assets)
	}
	if stub.lsCalls != 2 {
		t.Errorf("ls calls = %d, want 1 per listing", stub.lsCalls)
	}
	head, err := src.Head(ctx)
	if err != nil || head != "head-1" {
		t.Errorf("head = %q, %v", head, err)
	}
}

// TestGit_ReadVersion proves a version reads back its blob, and an unknown
// one is an error.
func TestGit_ReadVersion(t *testing.T) {
	src := testGitSource(t, &gitStub{})
	got, err := src.ReadVersion(context.Background(), "v-old")
	if err != nil || string(got) != "old text" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := src.ReadVersion(context.Background(), "v-nope"); err == nil {
		t.Error("unknown version read succeeded")
	}
}

// TestGit_BlobVersionMatchesGit pins BlobVersion to what `git hash-object`
// prints (the empty blob, and "hello\n").
func TestGit_BlobVersionMatchesGit(t *testing.T) {
	for in, want := range map[string]string{
		"":        "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391",
		"hello\n": "ce013625030ba8dba906f756967f9e9ca394464a",
	} {
		if got := BlobVersion([]byte(in)); got != want {
			t.Errorf("BlobVersion(%q) = %s, want %s", in, got, want)
		}
	}
}

// TestGit_CommitSendsOpsAndAuthor proves one git.commit carries every op with
// base only where set, the draft options, and the caller's identity, and that
// the answer's versions come back.
func TestGit_CommitSendsOpsAndAuthor(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "u-1", Email: "ana@example.com"})
	base, none := "v1", ""
	res, err := src.Commit(ctx, CommitRequest{
		Message: "Fix it", DraftName: "my draft",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "a.md", Content: []byte("x"), Base: &base},
			{Op: OpWrite, Path: "new.md", Content: []byte("y"), Base: &none},
			{Op: OpRemove, Path: "gone.md"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusCommitted || res.Worktree != "ada-save-it" || res.Versions["a.md"] != "v2" || !res.Created {
		t.Errorf("res = %+v", res)
	}
	if len(stub.commits) != 1 {
		t.Fatalf("commits = %d, want 1", len(stub.commits))
	}
	c := stub.commits[0]
	if c["message"] != "Fix it" || c["draft_name"] != "my draft" || c["author_email"] != "ana@example.com" {
		t.Errorf("request = %v", c)
	}
	if _, ok := c["expect_head"]; ok {
		t.Errorf("empty expect_head sent: %v", c)
	}
	ops := c["ops"].([]any)
	if len(ops) != 3 {
		t.Fatalf("ops = %v", ops)
	}
	o0, o1, o2 := ops[0].(map[string]any), ops[1].(map[string]any), ops[2].(map[string]any)
	if o0["base"] != "v1" || o1["base"] != "" || o2["op"] != "remove" {
		t.Errorf("ops = %v", ops)
	}
	if _, ok := o1["base"]; !ok {
		t.Error(`create op lost its "" base`)
	}
	if _, ok := o2["base"]; ok {
		t.Error("an op with no base sent one")
	}
	if _, ok := o2["content_b64"]; ok {
		t.Error("a remove sent content")
	}
}

// TestGit_CommitStaleIsData proves a stale answer comes back as data.
func TestGit_CommitStaleIsData(t *testing.T) {
	stub := &gitStub{commitReply: `{"status":"stale","worktree":"","head":"h","stale":[{"path":"a.md","base":"v1","current":"v9"}]}`}
	src := testGitSource(t, stub)
	res, err := src.Commit(context.Background(), CommitRequest{Message: "m", Ops: []CommitOp{{Op: OpRemove, Path: "a.md"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStale || len(res.Stale) != 1 || res.Stale[0].Current != "v9" || res.Head != "h" {
		t.Errorf("res = %+v", res)
	}
}
