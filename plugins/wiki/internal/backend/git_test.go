package backend

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	mu     sync.Mutex
	files  map[string]string // path → content (default worktree)
	writes []map[string]any
	wts    []string
	// mergeReply/mergeStatus, when set, replace the canned merge answer.
	mergeReply  string
	mergeStatus int
}

func (s *gitStub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/plugin/git.readdir", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var req struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type entry struct {
			Name  string `json:"name"`
			IsDir bool   `json:"isDir"`
		}
		var out []entry
		if req.Path == "" {
			out = []entry{{Name: "a.md"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": out})
	})
	mux.HandleFunc("/plugin/git.read", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var req struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		content, ok := s.files[req.Path]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content_b64": base64.StdEncoding.EncodeToString([]byte(content)),
		})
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
	mux.HandleFunc("/plugin/git.stat", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var req struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		content, ok := s.files[req.Path]
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"exists": false})
			return
		}
		sum := sha256.Sum256([]byte(content))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"exists": true,
			"size":   len(content),
			"sha256": fmt.Sprintf("%x", sum),
		})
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
	mux.HandleFunc("/plugin/git.worktrees.merge", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		reply, status := s.mergeReply, s.mergeStatus
		s.mu.Unlock()
		if reply == "" {
			reply = `{"merged":true,"commit":"abc"}`
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		w.Write([]byte(reply))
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

// TestGit_WriteFileSendsFileID proves an upload-backed write sends the Files
// id instead of bytes, forwards the author, and answers the forked worktree.
func TestGit_WriteFileSendsFileID(t *testing.T) {
	stub := &gitStub{}
	src := testGitSource(t, stub)
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{
		UserID: "u-1", Email: "ada@example.com",
	})
	wt, err := src.WriteFile(ctx, "", "images/x.png", "f1", "Add image images/x.png")
	if err != nil {
		t.Fatal(err)
	}
	if wt != "ada-forked-doc" {
		t.Errorf("worktree = %q, want the forked id", wt)
	}
	if len(stub.writes) != 1 {
		t.Fatalf("writes = %d, want 1", len(stub.writes))
	}
	w := stub.writes[0]
	if w["file_id"] != "f1" || w["path"] != "images/x.png" || w["message"] != "Add image images/x.png" {
		t.Errorf("write body = %v", w)
	}
	if _, ok := w["content_b64"]; ok {
		t.Errorf("file_id write also sent content_b64: %v", w)
	}
	if w["author_name"] != "ada" || w["author_email"] != "ada@example.com" {
		t.Errorf("author fields = %v", w)
	}
}

// TestGit_Stat proves a present file reports its sha256 and a missing one
// reports exists=false without an error.
func TestGit_Stat(t *testing.T) {
	stub := &gitStub{files: map[string]string{"a.md": "hello"}}
	src := testGitSource(t, stub)
	ctx := context.Background()

	exists, sum, err := src.Stat(ctx, "", "a.md")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("hello")))
	if !exists || sum != want {
		t.Errorf("stat = (%v, %q), want (true, %q)", exists, sum, want)
	}
	exists, sum, err = src.Stat(ctx, "", "nope.md")
	if err != nil {
		t.Fatal(err)
	}
	if exists || sum != "" {
		t.Errorf("missing stat = (%v, %q), want (false, \"\")", exists, sum)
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
	if err := src.PublishDraft(ctx, d.ID); err != nil {
		t.Fatal(err)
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

// TestGit_PublishDraftConflictNamesFiles proves a conflict answer (a nil
// error with conflict:true from the git plugin) becomes an error naming the
// conflicted files, instead of reporting success.
func TestGit_PublishDraftConflictNamesFiles(t *testing.T) {
	stub := &gitStub{mergeReply: `{"conflict":true,"files":["a.md","docs/b.md"]}`}
	src := testGitSource(t, stub)
	err := src.PublishDraft(context.Background(), "wt-x")
	if err == nil {
		t.Fatal("conflicted publish reported success")
	}
	for _, want := range []string{"a.md", "docs/b.md", "kept"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to mention %q", err, want)
		}
	}
}

// TestGit_PublishDraftFailedPushIsError proves the git plugin's error for a
// push that did not land reaches the caller.
func TestGit_PublishDraftFailedPushIsError(t *testing.T) {
	stub := &gitStub{
		mergeStatus: http.StatusBadGateway,
		mergeReply:  `{"message":"gitrepo: publish did not land (draft \"wt-x\" kept, main reset to origin): push main: rejected"}`,
	}
	src := testGitSource(t, stub)
	err := src.PublishDraft(context.Background(), "wt-x")
	if err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Errorf("err = %v, want the did-not-land message", err)
	}
}

// TestGit_PublishDraftUnmergedAnswerIsError proves an answer that neither
// merged nor conflicted is not treated as success.
func TestGit_PublishDraftUnmergedAnswerIsError(t *testing.T) {
	stub := &gitStub{mergeReply: `{}`}
	src := testGitSource(t, stub)
	if err := src.PublishDraft(context.Background(), "wt-x"); err == nil {
		t.Error("empty merge answer reported success")
	}
}
