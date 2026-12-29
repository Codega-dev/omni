package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

func TestParseRepositories(t *testing.T) {
	got, err := parseRepositories(`[{"name":"a","url":"u","group_id":"g"},{"name":"b-2","url":"v","ssh_key":"k"}]`, "first-key")
	if err != nil {
		t.Fatal(err)
	}
	want := []Repository{{Name: "a", URL: "u", SSHKey: "first-key", GroupID: "g"}, {Name: "b-2", URL: "v", SSHKey: "k"}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v", got)
	}
	for list, says := range map[string]string{
		`{"name":"a"}`:                                    "not a JSON list",
		`[{"name":"a","url":"u"}] x`:                      "text after",
		`[{"name":"","url":"u"}]`:                         "is not a name",
		`[{"name":"../a","url":"u"}]`:                     "is not a name",
		`[{"name":"A","url":"u"}]`:                        "is not a name",
		`[{"name":"a"}]`:                                  "no url",
		`[{"name":"a","url":"u","group":"g"}]`:            "unknown field",
		`[{"name":"a","url":"u"},{"name":"a","url":"v"}]`: "twice",
	} {
		if _, err := parseRepositories(list, ""); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want %q", list, err, says)
		}
	}
	if _, reason := loadGitConfigFrom(map[string]string{"GIT_REPO_URL": "u", "GIT_REPOSITORIES": "x"}); !strings.HasPrefix(reason, "GIT_REPOSITORIES: ") {
		t.Errorf("a list that cannot be read is reported as %q", reason)
	}
}

// Who may use which repository. The refusal of one that exists is the refusal of
// one that does not.
func TestRepositories_WhoMayUseWhich(t *testing.T) {
	asked := ""
	mayInvoke := func(_ context.Context, handler, group string) (bool, error) {
		asked = handler + " " + group
		if group == "broken" {
			return false, errors.New("no answer")
		}
		return group == "mine", nil
	}
	called := ""
	name := func(rs *repositories) handler {
		return func(s *server, _ context.Context, _ []byte) ([]byte, error) {
			for n, r := range rs.byName {
				if r.srv == s {
					called = "repo " + n
				}
			}
			return nil, nil
		}
	}
	person, other := humanCtx("anywhere"), pluginCtx()
	several := Config{GroupID: "first", Repositories: []Repository{{Name: "mine", GroupID: "mine"}, {Name: "theirs", GroupID: "theirs"},
		{Name: "plugins-only"}, {Name: "broken", GroupID: "broken"}}}
	ungrouped := several
	ungrouped.GroupID = ""
	for _, c := range []struct {
		why  string
		cfg  Config
		ctx  context.Context
		body string
		runs string
		code string // of the refusal; "?" for any error
		asks string
	}{
		{"one repository and no group", Config{}, person, ``, "repo ", "", ""},
		{"one repository with a group they are not in", Config{GroupID: "theirs"}, person, `{}`, "", "NOT_FOUND", "git.x theirs"},
		{"one repository with their group", Config{GroupID: "mine"}, person, `{}`, "repo ", "", "git.x mine"},
		{"a group of theirs", several, person, `{"repo":"mine"}`, "repo mine", "", "git.x mine"},
		{"another group", several, person, `{"repo":"theirs"}`, "", "NOT_FOUND", "git.x theirs"},
		{"the first, of another group", several, person, `{}`, "", "NOT_FOUND", "git.x first"},
		{"the first without a group, among several", ungrouped, person, `{}`, "", "NOT_FOUND", ""},
		{"no group", several, person, `{"repo":"plugins-only"}`, "", "NOT_FOUND", ""},
		{"no such repository", several, person, `{"repo":"nowhere"}`, "", "NOT_FOUND", ""},
		{"omni does not say", several, person, `{"repo":"broken"}`, "", "?", "git.x broken"},
		{"nobody", several, context.Background(), `{"repo":"plugins-only"}`, "", "NOT_FOUND", ""},
		{"a plugin", several, other, `{"repo":"plugins-only"}`, "repo plugins-only", "", ""},
		{"a plugin, the first", ungrouped, other, `{}`, "repo ", "", ""},
		{"a body that is no JSON", several, other, `{`, "", "?", ""},
		{"a repo that is no name", several, other, `{"repo":["mine"]}`, "", "?", ""},
	} {
		rs := newRepositories(c.cfg, mayInvoke)
		for _, r := range rs.byName {
			r.srv = &server{}
		}
		asked, called = "", ""
		_, err := rs.handle("git.x", name(rs))(c.ctx, []byte(c.body))
		var refused *plugin.CodedError
		code := ""
		if errors.As(err, &refused) {
			code = refused.Code
		} else if err != nil {
			code = "?"
		}
		if called != c.runs || code != c.code || asked != c.asks {
			t.Errorf("%s: ran %q, refused %q (%v), asked %q", c.why, called, code, err, asked)
		}
	}
}

// A repository that cannot be opened says so to its own callers and is tried
// again; the others answer meanwhile.
func TestRepositories_OneThatCannotBeOpened(t *testing.T) {
	old := openRetry
	openRetry = 1
	defer func() { openRetry = old }()
	_, dir := testRepo(t)
	origin, late := filepath.Dir(dir), filepath.Join(t.TempDir(), "late.git")
	out, err := gitrepo.Open(gitrepo.Config{URL: dir, Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("%s: %v", origin, err)
	}
	rs := newRepositories(Config{RepoDir: t.TempDir(), Repositories: []Repository{{Name: "late", URL: late}}}, nil)
	rs.byName[""].srv = &server{repo: out}
	ls := rs.handle("git.ls", (*server).ls)
	if _, err := ls(pluginCtx(), []byte(`{"repo":"late"}`)); err == nil || !strings.Contains(err.Error(), "being opened") {
		t.Errorf("before it is open: %v", err)
	}
	tries, open := 0, make(chan struct{})
	r := rs.byName["late"]
	go r.keepOpening(context.Background(), func() error {
		if tries++; tries == 3 {
			if err := os.Symlink(dir, late); err != nil {
				t.Error(err)
			}
		}
		return r.open("", nil, func(context.Context, *gitrepo.Repo) {})
	}, func(*server) { close(open) })
	<-open
	if tries != 3 {
		t.Errorf("%d tries", tries)
	}
	for _, body := range []string{`{}`, `{"repo":"late"}`} {
		raw, err := ls(pluginCtx(), []byte(body))
		var list struct{ Files []struct{ Path string } }
		if err != nil || json.Unmarshal(raw, &list) != nil || len(list.Files) == 0 {
			t.Errorf("%s: %s, %v", body, raw, err)
		}
	}
}

// Every handler goes through the gate, but the one that has no repository and
// git.status, which asks for each (TestStatusAndPull).
func TestEveryHandlerIsGated(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`p\.(?:Handle|Tool\w*)\(([^,]+),`).FindAllStringSubmatch(string(src), -1) {
		if m[1] != "name" && m[1] != `"git.views.describe"` && m[1] != `"git.status"` {
			t.Errorf("%s is registered without repositories.handle: a role in one repository would reach the others", m[1])
		}
	}
}
