package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os/exec"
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
// "" means "must not exist", that stale is data, and that rename and meta are
// UNSUPPORTED coded errors.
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
		"meta": {"message": "Meta", "meta": []map[string]any{{"op": "put", "name": "draft.json", "content_b64": b64("{}")}},
			"ops": []map[string]any{{"op": "write", "path": "a.md", "content_b64": b64("a\n")}}},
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
