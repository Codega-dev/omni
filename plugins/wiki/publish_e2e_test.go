package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// The publish gate against the git plugin's own code and real repositories.
//
// The git plugin is another module whose handlers are in package main, so it
// cannot be imported. It is built from its source as it is, with one file laid
// over it (go build -overlay) that serves its handlers over HTTP; neither
// module depends on the other for this. The wiki side is wired as main wires it.

var gitServe = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "gitserve")
	if err != nil {
		return "", err
	}
	gitServeDir = dir
	src, err := filepath.Abs("testdata/gitserve/serve.go.txt")
	if err != nil {
		return "", err
	}
	git, err := filepath.Abs("../git")
	if err != nil {
		return "", err
	}
	overlay, _ := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(git, "zz_gitserve.go"): src}})
	list, bin := filepath.Join(dir, "overlay.json"), filepath.Join(dir, "gitserve")
	if err := os.WriteFile(list, overlay, 0o600); err != nil {
		return "", err
	}
	cmd := exec.Command("go", "build", "-overlay", list, "-o", bin, ".")
	cmd.Dir, cmd.Env = git, cleanGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the git plugin: %v\n%s", err, out)
	}
	return bin, nil
})

// gitServeDir is where gitServe builds, "" until it has.
var gitServeDir string

func TestMain(m *testing.M) {
	code := m.Run()
	if gitServeDir != "" {
		_ = os.RemoveAll(gitServeDir)
	}
	os.Exit(code)
}

// cleanGitEnv is the environment without the caller's git settings, and with
// git's background maintenance off, which would race the temporary folders'
// removal.
func cleanGitEnv() []string {
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0"}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	return env
}

// gitRig is a wiki over the real git plugin and a bare origin of its own, with
// the signatures table, accounts and mail of signRig.
type gitRig struct {
	signRig
	origin, seed string
	git          *backend.GitContentSource

	mu sync.Mutex
	// fail, when set, is asked about every call to the git plugin: before it is
	// made (done false) and after (done true). Returning true fails the call,
	// without making it or losing its reply. It runs outside mu.
	fail func(handler string, done bool) bool
	// answer, when set, sees the body of every call before it is made, and
	// answers it in the git plugin's place when its reply is not nil.
	answer func(handler string, body []byte) any
}

func (g *gitRig) run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := g.tryRun(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func (g *gitRig) tryRun(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=seed", "-c", "user.email=seed@example.com"}, args...)...)
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	return string(bytes.TrimRight(out, "\n")), err
}

// onFail sets the fault a test injects; nil for none.
func (g *gitRig) onFail(f func(handler string, done bool) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail = f
}

// failOnce fails the nth call of handler from now, before or after it is made.
func (g *gitRig) failOnce(handler string, nth int, after bool) {
	n := 0
	var mu sync.Mutex
	g.onFail(func(h string, done bool) bool {
		mu.Lock()
		defer mu.Unlock()
		if h != handler || done != after {
			return false
		}
		n++
		return n == nth
	})
}

func newGitRig(t testing.TB, files map[string]string) *gitRig {
	t.Helper()
	return newGitRigIn(t, "", files)
}

// newGitRigIn is newGitRig with contentDir as the wiki's root (WIKI_CONTENT_DIR).
// files are the repository's.
func newGitRigIn(t testing.TB, contentDir string, files map[string]string) *gitRig {
	t.Helper()
	for _, tool := range []string{"git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	bin, err := gitServe()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	g := &gitRig{origin: filepath.Join(root, "origin.git"), seed: filepath.Join(root, "seed")}
	g.run(t, root, "init", "-q", "--bare", "-b", "main", g.origin)
	g.run(t, root, "clone", "-q", g.origin, g.seed)
	g.run(t, g.seed, "checkout", "-q", "-B", "main")
	g.push(t, "Start", files)

	cmd := exec.Command(bin)
	cmd.Env = append(cleanGitEnv(), "GITSERVE_URL="+g.origin, "GITSERVE_DIR="+filepath.Join(root, "plugin"))
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("the git plugin did not start: %v", err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		fail, answer := g.fail, g.answer
		g.mu.Unlock()
		h := strings.TrimPrefix(r.URL.Path, "/plugin/")
		if fail != nil && fail(h, false) {
			http.Error(w, "injected: "+h+" not called", http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if answer != nil {
			if reply := answer(h, body); reply != nil {
				_ = json.NewEncoder(w).Encode(reply)
				return
			}
		}
		resp, err := http.Post("http://"+strings.TrimSpace(addr)+r.URL.Path, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer resp.Body.Close()
		if fail != nil && fail(h, true) {
			http.Error(w, "injected: the reply of "+h+" was lost", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxy.Close)

	omni := omniClient(t, proxy.URL, "key")
	if g.git, err = backend.NewGitContentSource(omni, ""); err != nil {
		t.Fatal(err)
	}
	s := &server{}
	s.gitAt = gitOpener(omni, "", contentDir)
	if s.src, err = s.gitAt(""); err != nil {
		t.Fatal(err)
	}
	s.val = validate.NewEngine(gitValidateSource{at: s.gitAt}, validate.WithSchema(validateSchema()))
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	g.s, g.store, g.mail = s, newFakeSigns(), &fakeMail{broken: map[string]bool{}}
	g.people = testPeople()
	s.signs.store, s.signs.people, s.signs.mail = g.store, g.people, g.mail
	return g
}

// push commits files to origin's main from outside the wiki; "" content deletes.
func (g *gitRig) push(t testing.TB, message string, files map[string]string) {
	t.Helper()
	if _, err := g.tryRun(g.seed, "rev-parse", "origin/main"); err == nil {
		g.run(t, g.seed, "fetch", "-q", "origin")
		g.run(t, g.seed, "reset", "-q", "--hard", "origin/main")
	}
	for p, c := range files {
		full := filepath.Join(g.seed, p)
		if c == "" {
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g.run(t, g.seed, "add", "-A")
	g.run(t, g.seed, "commit", "-q", "-m", message)
	g.run(t, g.seed, "push", "-q", "origin", "main")
}

// show is a file at a ref of origin, "" when it is not there.
func (g *gitRig) show(ref, path string) string {
	cmd := exec.Command("git", "-C", g.origin, "show", ref+":"+path)
	cmd.Env = cleanGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

const sopBranch = "garnish-draft/sop"

// draft saves files to the draft "sop" through wiki.save_many, as Cam.
func (g *gitRig) draft(t testing.TB, files map[string]string) {
	t.Helper()
	req := map[string]any{"message": "Work on it", "draft_name": "sop"}
	if g.show(sopBranch, "home.md") != "" {
		req = map[string]any{"message": "More work", "draft": "sop"}
	}
	var list []map[string]any
	for p, c := range files {
		list = append(list, map[string]any{"path": p, "source": c, "base_version": g.version(t, p)})
	}
	req["files"] = list
	var out manyOut
	if err := call(as(cam), g.s.saveMany, req, &out); err != nil || out.Status != statusSaved || out.Draft != "sop" {
		t.Fatalf("save: %+v, %v", out, err)
	}
}

// version is a page's version in the draft, or on main without one.
func (g *gitRig) version(t testing.TB, path string) string {
	t.Helper()
	ref := "main"
	if g.show(sopBranch, "home.md") != "" {
		ref = sopBranch
	}
	if c := g.show(ref, path); c != "" {
		return ver(c)
	}
	return ""
}

// signAll asks for signatures and has Ana and Ben sign every path.
func (g *gitRig) signAll(t *testing.T, paths ...string) {
	t.Helper()
	g.request(t, cam)
	g.sign(t, ana, paths...)
	g.sign(t, ben, paths...)
}

// publish calls wiki.draft.publish as Cam, with statuses.
func (g *gitRig) publish(extra map[string]any) (publishOutcome, error) {
	req := map[string]any{"draft": "sop", "statuses": true}
	for k, v := range extra {
		req[k] = v
	}
	var out publishOutcome
	err := call(as(cam), g.s.draftPublish, req, &out)
	return out, err
}

func (g *gitRig) mustPublish(t *testing.T, extra map[string]any) publishOutcome {
	t.Helper()
	out, err := g.publish(extra)
	if err != nil || out.Status != statusPublished || !out.OK || out.Unrecorded {
		t.Fatalf("publish: %+v, %v", out, err)
	}
	return out
}

func (g *gitRig) main(t *testing.T) string {
	t.Helper()
	return g.run(t, g.origin, "rev-parse", "main")
}

// wantSigned fails unless path on origin's main carries the signatures of Ana
// and Ben for exactly the text and images it has there.
func (g *gitRig) wantSigned(t *testing.T, path string) {
	t.Helper()
	raw := g.show("main", path)
	fp := g.mainFingerprint(t, path)
	entries, err := sign.ReadSigned([]byte(raw))
	if err != nil || len(entries) != 2 {
		t.Fatalf("%s on main has signatures %+v, %v:\n%s", path, entries, err, raw)
	}
	for i, who := range []string{"ana@example.com", "ben@example.com"} {
		e := entries[i]
		if e.Email != who || e.Name == "" || e.Title != "Lab lead" || e.SignedAt != "2026-12-17T09:00:00Z" || e.Meaning != "approved" || e.Fingerprint != fp {
			t.Errorf("%s: signature %+v, want %s on %s", path, e, who, fp)
		}
	}
}

// mainFingerprint is the fingerprint of a page as origin's main has it.
func (g *gitRig) mainFingerprint(t *testing.T, path string) string {
	t.Helper()
	fp, err := sign.Fingerprint(path, []byte(g.show("main", path)), func(p string) (string, bool) {
		out, err := g.tryRun(g.origin, "rev-parse", "main:"+p)
		return out, err == nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

// recorded are the whole rows of a kind, as "page email>signer" lines, sorted.
func (g *signRig) recorded(kind sign.Kind) []string {
	rows := wholeBatches(g.store.all())
	var out []string
	for _, r := range rows {
		if r.Kind != kind {
			continue
		}
		line := r.PagePath + " " + r.Email
		for _, s := range rows {
			if s.ID == r.RefersTo {
				line += ">" + s.Email
			}
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return out
}

// wantGone fails if the draft or its details are still on origin.
func (g *gitRig) wantGone(t *testing.T) {
	t.Helper()
	if refs := g.run(t, g.origin, "for-each-ref", "--format=%(refname)", "refs/heads/garnish-draft", "refs/heads/garnish-draft-meta"); refs != "" {
		t.Errorf("left on origin: %s", refs)
	}
}

// fullOnly skips a test in a -short run: these start many git processes.
func fullOnly(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts many git processes")
	}
}

// startFiles is the published wiki of these tests: a page with several
// paragraphs, so that two people can change it without a conflict.
func startFiles() map[string]string {
	return map[string]string{"home.md": page("Home", ""), "guides/pic.png": "pic one", "guides/a.md": longA("First step.", "Last step.")}
}

func longA(first, last string) string {
	return signed("A", first+"\n\nTwo.\n\nThree.\n\nFour.\n\n![pic](pic.png)\n\nFive.\n\nSix.\n\n"+last, "ana@example.com", "ben@example.com")
}

// TestE2E_SignThenPublish follows a draft through the real git plugin: two
// pages signed by two people, published, and then read back from origin.
func TestE2E_SignThenPublish(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, startFiles())
	signedA := longA("First step, reworded.", "Last step.")
	g.draft(t, map[string]string{"guides/a.md": signedA, "guides/b.md": pageB})
	out, err := g.publish(nil)
	if err != nil || out.Status != statusUnsigned || len(out.Unsigned) != 2 || strings.Join(out.Unsigned[0].Missing, " ") != "ana@example.com ben@example.com" {
		t.Fatalf("an unsigned draft: %+v, %v", out, err)
	}
	before, draftHead := g.main(t), g.run(t, g.origin, "rev-parse", sopBranch)
	if out.Head != draftHead {
		t.Errorf("a refusal wrote to the draft")
	}
	g.signAll(t, "guides/a.md", "guides/b.md")
	out = g.mustPublish(t, map[string]any{"message": "Reword A"})

	if out.Commit != g.main(t) || g.run(t, g.origin, "rev-parse", "main^1") != before {
		t.Errorf("published %s, main is %s", out.Commit, g.main(t))
	}
	g.wantSigned(t, "guides/a.md")
	g.wantSigned(t, "guides/b.md")
	if got := g.show("main", "guides/a.md"); string(sign.Strip([]byte(got))) != signedA {
		t.Errorf("the published text is not the signed one:\n%s", got)
	}
	if n := g.run(t, g.origin, "rev-list", "--count", "main^1..main^2"); n != "2" {
		t.Errorf("the draft has %s commits, want the save and one for the signatures", n)
	}
	want := "guides/a.md cam@example.com>ana@example.com|guides/a.md cam@example.com>ben@example.com|" +
		"guides/b.md cam@example.com>ana@example.com|guides/b.md cam@example.com>ben@example.com"
	if got := strings.Join(g.recorded(sign.KindPublished), "|"); got != want {
		t.Errorf("published rows %s", got)
	}
	landed := g.run(t, g.origin, "rev-parse", "main^2")
	for _, r := range g.store.all() {
		if r.Kind == sign.KindPublished && (r.TrunkCommit != out.Commit || r.DraftCommit != landed || r.Fingerprint != g.mainFingerprint(t, r.PagePath) || r.UserID != camID || r.Name != "Cam Example") {
			t.Errorf("row %+v", r)
		}
	}
	g.wantGone(t)
}

// TestE2E_MergeCannotSlipTextPastTheSigners is the reason the gate merges
// first. Ana and Ben sign a page; then trunk changes another paragraph of it.
// Git merges the two without a conflict, so a gate that looked at the draft
// alone would publish a paragraph nobody signed under their names.
func TestE2E_MergeCannotSlipTextPastTheSigners(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, startFiles())
	g.draft(t, map[string]string{"guides/a.md": longA("First step, reworded.", "Last step.")})
	g.signAll(t, "guides/a.md")
	g.push(t, "Someone else's change", map[string]string{"guides/a.md": longA("First step.", "Last step, and NOBODY SIGNED THIS.")})

	// What git.publish alone would have done.
	merged := g.run(t, g.origin, "merge-tree", "--write-tree", "main", sopBranch)
	if text := g.run(t, g.origin, "show", merged+":guides/a.md"); !strings.Contains(text, "NOBODY SIGNED") || !strings.Contains(text, "reworded") {
		t.Fatalf("the test's merge is not the dangerous one:\n%s", text)
	}

	before := g.main(t)
	out, err := g.publish(nil)
	if err != nil || out.Status != statusUnsigned || len(out.Unsigned) != 1 || out.Unsigned[0].Reason != unsignedPublishedChanged ||
		!strings.Contains(out.Unsigned[0].Message, "sign it again") {
		t.Fatalf("publish: %+v, %v", out, err)
	}
	if g.main(t) != before || len(g.recorded(sign.KindPublished)) != 0 {
		t.Fatal("a refused publish reached main or was recorded")
	}
	if text := g.show(sopBranch, "guides/a.md"); !strings.Contains(text, "NOBODY SIGNED") || !strings.Contains(text, "reworded") || strings.Contains(text, "signed:") {
		t.Errorf("the draft should now hold both changes, unsigned:\n%s", text)
	}
	// It stays refused until both have signed what is in the draft now.
	g.sign(t, ana, "guides/a.md")
	if out, err := g.publish(nil); err != nil || out.Status != statusUnsigned || strings.Join(out.Unsigned[0].Missing, " ") != "ben@example.com" {
		t.Fatalf("with one signature: %+v, %v", out, err)
	}
	g.sign(t, ben, "guides/a.md")
	g.mustPublish(t, nil)
	g.wantSigned(t, "guides/a.md")
}

// TestE2E_TrunkChangesWhatTheMergeYields covers the other ways trunk changes a
// signed page without touching its file in the draft: the image it shows, the
// page's own path, and a page trunk added that shows an image the draft
// replaces. Each is refused with the distinct reason.
func TestE2E_TrunkChangesWhatTheMergeYields(t *testing.T) {
	fullOnly(t)
	t.Parallel()
	for name, tc := range map[string]struct {
		draft, push map[string]string
		sign        []string
		path        string
	}{
		"image": {
			draft: map[string]string{"guides/a.md": longA("First step, reworded.", "Last step.")},
			push:  map[string]string{"guides/pic.png": "pic two"}, sign: []string{"guides/a.md"}, path: "guides/a.md",
		},
		"renamed": {
			draft: map[string]string{"guides/a.md": longA("First step, reworded.", "Last step.")},
			push:  map[string]string{"guides/a.md": "", "guides/z.md": longA("First step.", "Last step, unsigned.")},
			sign:  []string{"guides/a.md"}, path: "guides/z.md",
		},
		"new page": {
			draft: map[string]string{"free.md": page("Free", "")},
			push:  map[string]string{"guides/new.md": signed("New", "![pic](pic.png)", "ana@example.com")}, path: "guides/new.md",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGitRig(t, startFiles())
			g.draft(t, tc.draft)
			if name == "new page" { // wiki.save_many writes pages only, so the image comes from the Files page
				if _, err := g.git.Commit(as(cam), backend.CommitRequest{Worktree: "sop", Message: "New picture",
					Ops: []backend.CommitOp{{Op: backend.OpWrite, Path: "guides/pic.png", Content: []byte("pic three")}}}); err != nil {
					t.Fatal(err)
				}
				tc.sign = []string{"guides/a.md"}
			}
			g.signAll(t, tc.sign...)
			g.push(t, "Elsewhere", tc.push)
			before := g.main(t)
			out, err := g.publish(nil)
			if err != nil || out.Status != statusUnsigned || len(out.Unsigned) != 1 || out.Unsigned[0].Path != tc.path ||
				out.Unsigned[0].Reason != unsignedPublishedChanged || g.main(t) != before {
				t.Fatalf("publish: %+v, %v", out, err)
			}
		})
	}
}

// TestE2E_StopsAnywhere stops a publish at every gap between two of its steps,
// by failing a call or losing its reply, and publishes again. Another draft was
// published before the first try, so the run has every step: merge trunk, write the
// signatures, plan the record, publish, record, delete the draft.
//
// After the stop, main is either untouched or holds the fully signed page.
// After the retry the page is signed, each signature is recorded as published
// once, and the draft is gone.
func TestE2E_StopsAnywhere(t *testing.T) {
	fullOnly(t)
	t.Parallel()
	type world struct {
		*gitRig
		t *testing.T
	}
	for _, tc := range []struct {
		name string
		stop func(w world)
		// landed: the stop is after the publish reached main.
		landed bool
		// answered: the first call still answers published.
		answered, unrecorded bool
	}{
		{name: "before the merge", stop: func(w world) { w.failOnce("git.commit", 1, false) }},
		{name: "merge made, reply lost", stop: func(w world) { w.failOnce("git.commit", 1, true) }},
		{name: "before the signatures", stop: func(w world) { w.failOnce("git.commit", 2, false) }},
		{name: "signatures written, reply lost", stop: func(w world) { w.failOnce("git.commit", 2, true) }},
		{name: "before the plan", stop: func(w world) { w.failOnce("git.drafts.meta.write", 1, false) }},
		{name: "plan written, reply lost", stop: func(w world) { w.failOnce("git.drafts.meta.write", 1, true) }},
		{name: "before the publish", stop: func(w world) { w.failOnce("git.publish", 1, false) }},
		{name: "main refuses the push", stop: func(w world) {
			hook := filepath.Join(w.origin, "hooks", "update")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\ntest \"$1\" != refs/heads/main\n"), 0o755); err != nil {
				w.t.Fatal(err)
			}
			w.t.Cleanup(func() { _ = os.Remove(hook) })
		}},
		{name: "published, reply lost", landed: true, answered: true, stop: func(w world) { w.failOnce("git.publish", 1, true) }},
		{name: "published, then the plugin dies", landed: true, stop: func(w world) {
			dead := false
			var mu sync.Mutex
			w.onFail(func(h string, done bool) bool {
				mu.Lock()
				defer mu.Unlock()
				dead = dead || h == "git.publish" && done
				return dead
			})
		}},
		{name: "nothing recorded", landed: true, answered: true, unrecorded: true, stop: func(w world) {
			w.store.mu.Lock()
			defer w.store.mu.Unlock()
			w.store.failAfter, w.store.failErr = 0, errors.New("server 500")
		}},
		{name: "half recorded", landed: true, answered: true, unrecorded: true, stop: func(w world) {
			w.store.mu.Lock()
			defer w.store.mu.Unlock()
			w.store.failAfter, w.store.failErr = 1, errors.New("server 500")
		}},
		{name: "recorded, reply lost", landed: true, answered: true, stop: func(w world) {
			w.store.mu.Lock()
			defer w.store.mu.Unlock()
			w.store.loseReply = true
		}},
		{name: "draft not deleted", landed: true, answered: true, stop: func(w world) { w.failOnce("git.worktrees.delete", 1, false) }},
		{name: "draft deleted, reply lost", landed: true, answered: true, stop: func(w world) { w.failOnce("git.worktrees.delete", 1, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newGitRig(t, startFiles())
			g.draft(t, map[string]string{"guides/a.md": longA("First step, reworded.", "Last step.")})
			g.signAll(t, "guides/a.md")
			// Through the wiki, so that the git plugin's own copy of main has it.
			raw := callHandler(t, g.s.saveMany, map[string]any{"message": "Elsewhere", "draft_name": "other",
				"files": []map[string]any{{"path": "home.md", "source": page("Home", "Hello.")}}})
			if out := publish(t, g.s, "other"); out.Status != statusPublished {
				t.Fatalf("%s, then %+v", raw, out)
			}
			before := g.main(t)

			tc.stop(world{g, t})
			out, err := g.publish(nil)
			g.onFail(nil)
			_ = os.Remove(filepath.Join(g.origin, "hooks", "update"))
			if answered := err == nil && out.Status == statusPublished; answered != tc.answered || out.Unrecorded != tc.unrecorded {
				t.Fatalf("the stopped publish: %+v, %v", out, err)
			}
			if tc.unrecorded && !strings.Contains(out.Message, "publish it again") {
				t.Errorf("message %q", out.Message)
			}
			if tc.landed {
				g.wantSigned(t, "guides/a.md")
			} else if g.main(t) != before {
				t.Fatal("main moved")
			}
			landed := g.main(t)
			if g.show(sopBranch, "home.md") != "" {
				again := g.mustPublish(t, nil)
				if tc.landed && (g.main(t) != landed || again.Commit != landed) {
					t.Errorf("the retry published again: %s, then %s", landed, g.main(t))
				}
			} else if !tc.landed {
				t.Fatal("the draft is gone and nothing was published")
			}
			g.wantSigned(t, "guides/a.md")
			g.wantGone(t)
			if got := strings.Join(g.recorded(sign.KindPublished), "|"); got != "guides/a.md cam@example.com>ana@example.com|guides/a.md cam@example.com>ben@example.com" {
				t.Errorf("published rows %s", got)
			}
			for _, r := range wholeBatches(g.store.all()) {
				if r.Kind == sign.KindPublished && r.TrunkCommit != g.main(t) {
					t.Errorf("recorded at %s, main is %s", r.TrunkCommit, g.main(t))
				}
			}
		})
	}
}

// TestE2E_TrunkMovesInTheLastMoment lands another publish between the gate's
// look at the draft and git.publish. One that changes the same page is refused,
// although the gate's own signed block is already in the draft and trunk's page
// has gained another; one elsewhere is published over.
func TestE2E_TrunkMovesInTheLastMoment(t *testing.T) {
	fullOnly(t)
	t.Parallel()
	withSigned := func(t *testing.T, text, by string) string {
		t.Helper()
		out, err := sign.WriteSigned([]byte(text), []sign.SignedEntry{{Email: by, Name: "Old", Title: "Old", SignedAt: "2026-01-01T00:00:00Z"}})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for name, samePage := range map[string]bool{"the same page": true, "elsewhere": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := startFiles()
			files["guides/a.md"] = withSigned(t, files["guides/a.md"], "ana@example.com")
			g := newGitRig(t, files)
			g.draft(t, map[string]string{"guides/a.md": withSigned(t, longA("First step, reworded.", "Last step."), "ana@example.com")})
			g.signAll(t, "guides/a.md")
			moved := false
			g.onFail(func(h string, done bool) bool {
				if h == "git.publish" && !done && !moved {
					moved = true
					change := map[string]string{"home.md": page("Home", "Hello.")}
					if samePage {
						change = map[string]string{"guides/a.md": withSigned(t, longA("First step.", "Last step, changed."), "ben@example.com")}
					}
					g.push(t, "Meanwhile", change)
				}
				return false
			})
			out, err := g.publish(nil)
			if !samePage {
				if err != nil || out.Status != statusPublished || !strings.Contains(g.show("main", "home.md"), "Hello") {
					t.Fatalf("publish: %+v, %v", out, err)
				}
				g.wantSigned(t, "guides/a.md")
				return
			}
			if err != nil || out.Status != statusUnsigned || len(out.Unsigned) != 1 || out.Unsigned[0].Reason != unsignedPublishedChanged {
				t.Fatalf("publish: %+v, %v", out, err)
			}
			g.signAll(t, "guides/a.md")
			g.mustPublish(t, nil)
			g.wantSigned(t, "guides/a.md")
			if text := g.show("main", "guides/a.md"); !strings.Contains(text, "reworded") || !strings.Contains(text, "Last step, changed.") {
				t.Errorf("a change was lost:\n%s", text)
			}
		})
	}
}

// TestE2E_MinorCorrection publishes a typo fix under the published page's
// signatures after trunk has moved the page on to a newer signed version: the
// fix lands with trunk's version and trunk's signatures, and is recorded.
func TestE2E_MinorCorrection(t *testing.T) {
	fullOnly(t)
	t.Parallel()
	by := func(text, version, when string) string {
		text = strings.Replace(text, `version: "2.0"`, `version: "`+version+`"`, 1)
		var es []sign.SignedEntry
		for _, who := range []string{"ana@example.com", "ben@example.com"} {
			es = append(es, sign.SignedEntry{Email: who, Name: who, Title: "Lead", SignedAt: when})
		}
		out, err := sign.WriteSigned([]byte(text), es)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	files := startFiles()
	files["guides/a.md"] = by(longA("First stpe.", "Last step."), "9", "2026-01-01T00:00:00Z")
	g := newGitRig(t, files)
	g.draft(t, map[string]string{"guides/a.md": by(longA("First step.", "Last step."), "9", "2026-01-01T00:00:00Z")})
	g.push(t, "Version 10", map[string]string{"guides/a.md": by(longA("First stpe.", "Last step, new."), "10", "2026-06-01T00:00:00Z")})

	out := g.mustPublish(t, map[string]any{"minor_correction": true, "message": "Fix a typo"})
	want := by(longA("First step.", "Last step, new."), "10", "2026-06-01T00:00:00Z")
	if got := g.show("main", "guides/a.md"); got != want {
		t.Errorf("published:\n%s\nwant:\n%s", got, want)
	}
	if msg := g.run(t, g.origin, "log", "-1", "--format=%an %B", "main"); !strings.HasPrefix(msg, "cam Fix a typo") || !strings.Contains(msg, "Minor correction") || !strings.Contains(msg, "- guides/a.md") {
		t.Errorf("message %q", msg)
	}
	rows := g.store.all()
	if len(rows) != 1 || rows[0].Kind != sign.KindCorrected || rows[0].Email != "cam@example.com" || rows[0].UserID != camID ||
		rows[0].TrunkCommit != out.Commit || rows[0].PagePath != "guides/a.md" || rows[0].RequestID == "" || rows[0].Fingerprint != g.mainFingerprint(t, "guides/a.md") {
		t.Errorf("rows %+v", rows)
	}
	g.wantGone(t)
}

// remove saves the deletion of pages to the draft "sop", with new files.
func (g *gitRig) remove(t *testing.T, files map[string]string, paths ...string) {
	t.Helper()
	req := map[string]any{"message": "Move things", "draft_name": "sop"}
	if g.show(sopBranch, "home.md") != "" {
		req = map[string]any{"message": "Move things", "draft": "sop"}
	}
	var list, gone []map[string]any
	for p, c := range files {
		list = append(list, map[string]any{"path": p, "source": c, "base_version": g.version(t, p)})
	}
	for _, p := range paths {
		gone = append(gone, map[string]any{"path": p, "base_version": g.version(t, p)})
	}
	req["files"], req["deletes"] = list, gone
	var out manyOut
	if err := call(as(cam), g.s.saveMany, req, &out); err != nil || out.Status != statusSaved {
		t.Fatalf("save: %+v, %v", out, err)
	}
}

// TestE2E_MovedPage moves a signed page, which git itself calls a rename, while
// trunk replaces its picture: one of its signers approves that it goes, after
// the change and not before it, both approve the new page, and both are on the
// record.
func TestE2E_MovedPage(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, startFiles())
	g.remove(t, map[string]string{"guides/z.md": longA("First step.", "Last step.")}, "guides/a.md")
	if stat := g.run(t, g.origin, "diff", "--name-status", "-M", "main", sopBranch); !strings.HasPrefix(stat, "R100") {
		t.Fatalf("git sees no rename: %s", stat)
	}
	before := g.main(t)
	refused := func(want string) publishOutcome {
		t.Helper()
		out, err := g.publish(nil)
		if err != nil || out.Status != statusUnsigned || out.waiting() != want || g.main(t) != before {
			t.Fatalf("publish: %+v, %v", out, err)
		}
		return out
	}
	refused("guides/a.md:/ana@example.com,ben@example.com guides/z.md:ana@example.com,ben@example.com/")
	g.signAll(t, "guides/z.md")
	refused("guides/a.md:/ana@example.com,ben@example.com")
	g.sign(t, ben, "guides/a.md")

	g.push(t, "New picture", map[string]string{"guides/pic.png": "pic two"})
	before = g.main(t)
	// First the deletion, which the change on trunk outdates as it is; then, with
	// trunk merged into the draft, the page that shows the picture.
	for _, step := range []struct {
		waits, path string
		who         []plugin.Identity
	}{
		{"guides/a.md:/ana@example.com,ben@example.com", "guides/a.md", []plugin.Identity{ana}},
		{"guides/z.md:ana@example.com,ben@example.com/", "guides/z.md", []plugin.Identity{ana, ben}},
	} {
		if out := refused(step.waits); out.Unsigned[0].Reason != unsignedPublishedChanged {
			t.Errorf("%+v", out.Unsigned)
		}
		for _, who := range step.who {
			g.sign(t, who, step.path)
		}
	}
	g.mustPublish(t, nil)
	g.wantSigned(t, "guides/z.md")
	if g.show("main", "guides/a.md") != "" {
		t.Error("the old path is still there")
	}
	if got := strings.Join(g.recorded(sign.KindPublished), "|"); got != "guides/a.md cam@example.com>ana@example.com|guides/z.md cam@example.com>ana@example.com|guides/z.md cam@example.com>ben@example.com" {
		t.Errorf("published rows %s", got)
	}
	g.wantGone(t)
}

// TestE2E_DeletionMeetsAnEdit deletes a page whose text trunk changes meanwhile.
// With the deletion signed again git still cannot merge the two, so the publish
// answers the conflict; the way on is to take trunk's page into the draft, and
// to delete it in another one.
func TestE2E_DeletionMeetsAnEdit(t *testing.T) {
	fullOnly(t)
	t.Parallel()
	g := newGitRig(t, startFiles())
	g.remove(t, map[string]string{"free.md": page("Free", "")}, "guides/a.md")
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")
	edited := longA("First step.", "Last step, edited.")
	g.push(t, "An edit", map[string]string{"guides/a.md": edited})
	if out, err := g.publish(nil); err != nil || out.why() != "guides/a.md:published_changed" {
		t.Fatalf("publish: %+v, %v", out, err)
	}
	g.sign(t, ana, "guides/a.md")
	out, err := g.publish(nil)
	if err != nil || out.Status != statusConflict || len(out.Files) != 1 || out.Files[0].Path != "guides/a.md" || out.Files[0].DraftVersion != "" || g.show("main", "guides/a.md") != edited {
		t.Fatalf("publish: %+v, %v", out, err)
	}
	g.draft(t, map[string]string{"guides/a.md": edited})
	g.mustPublish(t, nil)
	if g.show("main", "guides/a.md") != edited || g.show("main", "free.md") == "" {
		t.Error("the rest of the draft did not land, or the page changed")
	}
}

// TestE2E_MergeCannotDropASignedPage looks for a page lost to the way git merges
// rather than to the draft's own change. In each case the draft does something
// to pages nobody signs, and trunk meanwhile makes one of them, or a neighbour,
// a signed page. Trunk's page must still be there with its signers, or the
// publish refused.
func TestE2E_MergeCannotDropASignedPage(t *testing.T) {
	fullOnly(t)
	t.Parallel()
	long := func(title string) string {
		return page(title, "One "+title+".\n\nTwo.\n\nThree.\n\nFour.\n\nFive.\n\nSix.")
	}
	withList := func(s string) string {
		return strings.Replace(s, "\n---\n", "\nsignatures:\n  - ana@example.com\n---\n", 1)
	}
	free := map[string]string{"home.md": page("Home", ""), "free/a.md": long("A"), "free/b.md": long("B"), "free/c.md": long("C")}
	for name, tc := range map[string]struct {
		files   map[string]string
		gone    []string
		push    map[string]string
		protect []string // any of these must be on main with its signer
	}{
		"folder moved, a signed page added to it": {
			files: map[string]string{"moved/a.md": long("A"), "moved/b.md": long("B"), "moved/c.md": long("C")}, gone: []string{"free/a.md", "free/b.md", "free/c.md"},
			push: map[string]string{"free/new.md": withList(long("New"))}, protect: []string{"free/new.md"},
		},
		"deleted, and renamed and signed on trunk": {
			gone: []string{"free/a.md"}, push: map[string]string{"free/a.md": "", "free/z.md": withList(long("A"))}, protect: []string{"free/z.md"},
		},
		"moved, and signed on trunk": {
			files: map[string]string{"moved/a.md": long("A")}, gone: []string{"free/a.md"},
			push: map[string]string{"free/a.md": withList(long("A"))}, protect: []string{"free/a.md"},
		},
		"deleted, and signed on trunk": {
			gone: []string{"free/a.md"}, push: map[string]string{"free/a.md": withList(long("A"))}, protect: []string{"free/a.md"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGitRig(t, free)
			g.remove(t, tc.files, tc.gone...)
			g.push(t, "Meanwhile", tc.push)
			for range 2 { // and again, from wherever the first left the draft
				out, err := g.publish(nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%s %s", out.Status, out.waiting())
				for _, p := range tc.protect {
					if got := g.show("main", p); !strings.Contains(got, "ana@example.com") {
						t.Fatalf("%s is %q after %+v", p, got, out)
					}
				}
				if out.Status == statusPublished {
					break
				}
			}
		})
	}
}
