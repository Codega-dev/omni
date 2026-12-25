package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"testing"

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

// call invokes a handler with a JSON body and decodes the answer.
func call(t *testing.T, h func(context.Context, []byte) ([]byte, error), req any) (map[string]any, error) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := h(context.Background(), body)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("answer %s: %v", out, err)
	}
	return m, nil
}

// originBranch returns a draft branch's commit on origin, or "".
func originBranch(origin, id string) string {
	out, err := exec.Command("git", "-C", origin, "rev-parse", "--verify", "--quiet", "refs/heads/garnish-draft/"+id).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// TestLegacyHandlers_CompatibleAndPushing proves git.write answers as before
// plus version, and that git.remove and git.rename keep their {ok} answer and
// now push their commit.
func TestLegacyHandlers_CompatibleAndPushing(t *testing.T) {
	origin, srv, _ := eventFixture(t)

	w, err := call(t, srv.write, map[string]any{
		"path": "guides/setup.md", "content_b64": b64("Setup.\n"), "message": "Add setup",
		"author_name": "ana", "author_email": "ana@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(keys(w), ","); got != "commit,version,worktree" {
		t.Errorf("git.write keys = %s", got)
	}
	id, _ := w["worktree"].(string)
	if id != "ana-add-setup" || w["version"] != gitrepo.Version([]byte("Setup.\n")) {
		t.Errorf("git.write = %v", w)
	}
	if originBranch(origin, id) != w["commit"] {
		t.Error("git.write did not push")
	}

	// Riding the draft: a second write lands on the same branch.
	w2, err := call(t, srv.write, map[string]any{
		"worktree": id, "path": "guides/setup.md", "content_b64": b64("Setup two.\n"), "message": "Revise",
	})
	if err != nil || w2["worktree"] != id {
		t.Fatalf("second git.write = %v, %v", w2, err)
	}

	rm, err := call(t, srv.remove, map[string]any{"worktree": id, "path": "README.md"})
	if err != nil || rm["ok"] != true || len(rm) != 1 {
		t.Fatalf("git.remove = %v, %v", rm, err)
	}
	afterRemove := originBranch(origin, id)
	if afterRemove == w2["commit"] {
		t.Error("git.remove did not push")
	}

	mv, err := call(t, srv.rename, map[string]any{"worktree": id, "oldPath": "guides/setup.md", "newPath": "guides/start.md"})
	if err != nil || mv["ok"] != true || len(mv) != 1 {
		t.Fatalf("git.rename = %v, %v", mv, err)
	}
	if originBranch(origin, id) == afterRemove {
		t.Error("git.rename did not push")
	}

	// The default branch is still refused.
	if _, err := call(t, srv.remove, map[string]any{"path": "README.md"}); err == nil {
		t.Error("git.remove on the default branch succeeded")
	}
}

// TestCommitHandler_BaseAndRefusals proves an absent base is unchecked while
// "" means "must not exist", that stale is data, and that rename is an
// UNSUPPORTED coded error.
func TestCommitHandler_BaseAndRefusals(t *testing.T) {
	_, srv, _ := eventFixture(t)
	hello := gitrepo.Version([]byte("hello\n"))

	st, err := call(t, srv.commit, map[string]any{
		"message": "Create readme", "author_email": "ana@example.com",
		"ops": []map[string]any{{"op": "write", "path": "README.md", "content_b64": b64("x\n"), "base": ""}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stale, _ := st["stale"].([]any)
	if st["status"] != "stale" || len(stale) != 1 || stale[0].(map[string]any)["current"] != hello {
		t.Errorf("stale answer = %v", st)
	}

	ok, err := call(t, srv.commit, map[string]any{
		"message": "Edit readme", "author_email": "ana@example.com",
		"ops": []map[string]any{
			{"op": "write", "path": "README.md", "content_b64": b64("x\n")},
			{"op": "write", "path": "guides/new.md", "content_b64": b64("n\n"), "base": ""},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok["status"] != "committed" || ok["worktree"] != "ana-edit-readme" || ok["pushed"] != true || ok["created"] != true {
		t.Errorf("committed answer = %v", ok)
	}

	for name, req := range map[string]map[string]any{
		"rename": {"message": "Move", "ops": []map[string]any{{"op": "rename", "from": "README.md", "to": "START.md"}}},
	} {
		_, err := call(t, srv.commit, req)
		var coded *plugin.CodedError
		if !errors.As(err, &coded) || coded.Code != plugin.CodeUnsupported {
			t.Errorf("%s: err = %v, want UNSUPPORTED", name, err)
		}
	}
	if _, err := call(t, srv.commit, map[string]any{
		"message": "No content", "ops": []map[string]any{{"op": "write", "path": "a.md"}},
	}); err == nil {
		t.Error("a write op without content_b64 succeeded")
	}
}

// TestDraftsHandlers_ListAndDetails proves the wire shape of git.drafts.list,
// git.drafts.meta.read and git.drafts.meta.write, including a stale base as
// data, a creating commit's meta, and base64 content.
func TestDraftsHandlers_ListAndDetails(t *testing.T) {
	origin, srv, _ := eventFixture(t)
	c, err := call(t, srv.commit, map[string]any{
		"message": "Add notes", "author_email": "ana@example.com",
		"ops":  []map[string]any{{"op": "write", "path": "notes.md", "content_b64": b64("n\n")}},
		"meta": []map[string]any{{"op": "append", "name": "comments.jsonl", "content_b64": b64("first\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := c["worktree"].(string)

	r, err := call(t, srv.metaRead, map[string]any{"worktree": id})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := r["files"].(map[string]any)
	if files["comments.jsonl"] != b64("first\n") || files["draft.json"] == nil || r["version"] == "" {
		t.Errorf("read = %v", r)
	}

	w, err := call(t, srv.metaWrite, map[string]any{"worktree": id, "base": r["version"],
		"author_name": "bob", "author_email": "bob@example.com",
		"ops": []map[string]any{{"op": "put", "name": "assignee.txt", "content_b64": b64("bob")}}})
	if err != nil || w["status"] != "written" || w["version"] == r["version"] {
		t.Fatalf("write = %v %v", w, err)
	}
	if who, err := exec.Command("git", "-C", origin, "log", "-1", "--format=%an %ae", "garnish-draft-meta/"+id).Output(); err != nil || string(who) != "bob bob@example.com\n" {
		t.Errorf("the details commit is by %q, %v; want the forwarded author", who, err)
	}
	st, err := call(t, srv.metaWrite, map[string]any{"worktree": id, "base": r["version"],
		"ops": []map[string]any{{"op": "append", "name": "comments.jsonl", "content_b64": b64("x\n")}}})
	if err != nil || st["status"] != "stale" || st["version"] != w["version"] {
		t.Errorf("stale write = %v %v", st, err)
	}
	if _, err := call(t, srv.metaWrite, map[string]any{"worktree": id,
		"ops": []map[string]any{{"op": "put", "name": "x"}}}); err == nil {
		t.Error("a put without content_b64 succeeded")
	}

	l, err := call(t, srv.draftsList, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := l["drafts"].([]any)
	if len(rows) != 1 {
		t.Fatalf("list = %v", l)
	}
	row := rows[0].(map[string]any)
	details, _ := row["details"].(map[string]any)
	if row["id"] != id || row["pushed"] != true || row["meta_version"] != w["version"] || details["creator"] != "ana@example.com" {
		t.Errorf("row = %v", row)
	}
}

// TestCommitHandler_AllowEmptyRecordsCreator proves git.commit's allow_empty
// wire field: a new draft with no ops is made, its draft.json names the
// forwarded author as creator, and the draft is listed with one own commit.
func TestCommitHandler_AllowEmptyRecordsCreator(t *testing.T) {
	_, srv, _ := eventFixture(t)
	if _, err := call(t, srv.commit, map[string]any{"message": "m", "ops": []any{}}); err == nil {
		t.Fatal("an empty commit without allow_empty succeeded")
	}
	c, err := call(t, srv.commit, map[string]any{
		"message": "Refund rewrite", "draft_name": "Refund rewrite", "allow_empty": true,
		"author_name": "ana", "author_email": "ana@example.com",
	})
	if err != nil || c["status"] != "committed" || c["created"] != true {
		t.Fatalf("commit = %v %v", c, err)
	}
	id, _ := c["worktree"].(string)
	l, err := call(t, srv.draftsList, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := l["drafts"].([]any)
	if len(rows) != 1 {
		t.Fatalf("list = %v", l)
	}
	row := rows[0].(map[string]any)
	details, _ := row["details"].(map[string]any)
	if row["id"] != id || row["ahead"] != float64(1) || details["creator"] != "ana@example.com" || details["name"] != "Refund rewrite" {
		t.Errorf("row = %v", row)
	}
}

// TestDraftsHandlers_FilteredRead proves git.drafts.meta.read's names and
// prefix fields, their union, the unchanged answer with neither, and that
// nested names are written over the wire and invalid ones refused.
func TestDraftsHandlers_FilteredRead(t *testing.T) {
	_, srv, _ := eventFixture(t)
	c, err := call(t, srv.commit, map[string]any{
		"message": "Add notes", "author_email": "ana@example.com",
		"ops":  []map[string]any{{"op": "write", "path": "notes.md", "content_b64": b64("n\n")}},
		"meta": []map[string]any{{"op": "put", "name": "review/guides/setup.md.json", "content_b64": b64("{}")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := c["worktree"].(string)
	w, err := call(t, srv.metaWrite, map[string]any{"worktree": id,
		"ops": []map[string]any{{"op": "put", "name": "review/top.json", "content_b64": b64("t")}}})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		req  map[string]any
		want []string
	}{
		{map[string]any{}, []string{"draft.json", "review/guides/setup.md.json", "review/top.json"}},
		{map[string]any{"names": []string{"draft.json", "nope"}}, []string{"draft.json"}},
		{map[string]any{"names": []string{}}, []string{}},
		{map[string]any{"prefix": "review/guides/"}, []string{"review/guides/setup.md.json"}},
		{map[string]any{"names": []string{"draft.json"}, "prefix": "review/t"}, []string{"draft.json", "review/top.json"}},
	} {
		tc.req["worktree"] = id
		r, err := call(t, srv.metaRead, tc.req)
		if err != nil {
			t.Fatal(err)
		}
		files, _ := r["files"].(map[string]any)
		got := slices.AppendSeq([]string{}, maps.Keys(files))
		slices.Sort(got)
		if !slices.Equal(got, tc.want) || r["version"] != w["version"] {
			t.Errorf("%v: files = %q at %v, want %q at %v", tc.req, got, r["version"], tc.want, w["version"])
		}
	}
	if _, err := call(t, srv.metaRead, map[string]any{"worktree": id, "names": []string{"/draft.json"}}); err == nil {
		t.Error("an invalid name was accepted in a read")
	}
}
