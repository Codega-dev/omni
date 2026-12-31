//go:build unix

package gitrepo

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// set gives v another value for the test.
func set[T any](t *testing.T, v *T, to T) {
	was := *v
	*v = to
	t.Cleanup(func() { *v = was })
}

// hang is a script that hangs, and does not stop when it is told to. The time of the git
// command that starts it is over once it runs; no other command has a limit, so a slow
// machine changes nothing.
type hang struct {
	script  string
	started chan struct{} // closed when the script hangs
	done    chan struct{} // closed when the script, and all it started, is gone
}

// newHang makes one that first runs the shell commands of before.
func newHang(t *testing.T, before string) *hang {
	t.Helper()
	dir := t.TempDir()
	h := &hang{script: filepath.Join(dir, "hang"), started: make(chan struct{}), done: make(chan struct{})}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	// Whoever reads the pipe sees its end when nothing has it open for writing any more. The
	// script hangs only the first time.
	body := "#!/bin/sh\n" + before + "\nmkdir '" + filepath.Join(dir, "once") + "' 2>/dev/null || exit 0\ntrap '' TERM\nexec 3>'" + pipe + "'\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(h.script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(h.done)
		f, err := os.Open(pipe) // waits for the script
		if err != nil {
			t.Error(err)
			return
		}
		close(h.started)
		_, _ = io.Copy(io.Discard, f)
		_ = f.Close()
	}()
	set(t, &stopTime, 200*time.Millisecond)
	var over atomic.Bool
	set(t, &withTimeout, func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(ctx)
		go func() {
			select {
			case <-ctx.Done():
			case <-h.started:
				if over.CompareAndSwap(false, true) {
					cancel()
				}
			}
		}()
		return ctx, cancel
	})
	return h
}

// gone waits until the script is.
func (h *hang) gone(t *testing.T) {
	t.Helper()
	select {
	case <-h.done:
	case <-time.After(time.Minute):
		t.Fatal("what git started still runs")
	}
}

func locks(t *testing.T, r *Repo) (found []string) {
	t.Helper()
	_ = filepath.WalkDir(filepath.Join(r.mainDir, ".git"), func(p string, _ os.DirEntry, _ error) error {
		if strings.HasSuffix(p, ".lock") {
			found = append(found, p)
		}
		return nil
	})
	return found
}

func hook(t *testing.T, repo, name, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "hooks", name), []byte("#!/bin/sh\nexec '"+script+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestACommandHasALimit(t *testing.T) {
	set(t, &commandLimit.time, 50*time.Millisecond)
	_, err := run("", "-c", "alias.hang=!sleep 600", "hang")
	if !errors.Is(err, errTooLong) || !strings.Contains(err.Error(), "GIT_COMMAND_TIMEOUT allows 50ms") {
		t.Errorf("says %v", err)
	}
}

// A git that hangs on its origin is stopped with the ssh that it started, also when that
// does not want to stop.
func TestAnOriginThatHangs(t *testing.T) {
	h := newHang(t, "")
	_, err := run("", "-c", "core.sshCommand='"+h.script+"'", "-c", "ssh.variant=simple", "ls-remote", "ssh://example.test/wiki.git")
	if !errors.Is(err, errTooLong) {
		t.Errorf("says %v", err)
	}
	h.gone(t)
}

// git is done when it is, whatever it left running.
func TestAProgramThatStays(t *testing.T) {
	set(t, &stopTime, time.Second)
	out, err := run("", "-c", "alias.stay=!sleep 30 & echo done", "stay")
	if err != nil || out != "done\n" {
		t.Errorf("says %q, %v", out, err)
	}
}

// A save that is stopped while git holds the index leaves no lock and nothing saved, and the
// next one works.
func TestASaveThatIsStopped(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "a.md", "a\n", "Alpha page")
	head := draftHead(t, r, id)
	h := newHang(t, "")
	hook(t, filepath.Join(r.mainDir, ".git"), "pre-commit", h.script)
	save := func() error {
		_, err := r.Commit(CommitRequest{Worktree: id, Message: "Second", Ops: []CommitOp{{Op: OpWrite, Path: "b.md", Content: []byte("b\n")}}})
		return err
	}
	if err := save(); !errors.Is(err, errTooLong) {
		t.Fatalf("says %v", err)
	}
	h.gone(t)
	if left := locks(t, r); len(left) > 0 {
		t.Errorf("locks stay: %v", left)
	}
	if now := draftHead(t, r, id); now != head {
		t.Errorf("the draft is at %s, was at %s", now, head)
	}
	draftClean(t, r, id)
	if err := save(); err != nil {
		t.Errorf("the next save says %v", err)
	}
}

// A publish whose push was stopped after origin took it has landed.
func TestAPublishThatLandedBeforeItWasStopped(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "a.md", "a\n", "Alpha page")
	h := newHang(t, "")
	hook(t, origin, "post-receive", h.script)
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id), DeleteAfter: true})
	if err != nil || res.Status != PublishPublished || res.Commit != originRef(t, origin, "main") {
		t.Errorf("says %+v, %v; origin is at %s", res, err, originRef(t, origin, "main"))
	}
	h.gone(t)
	if draftExists(t, r, id) {
		t.Error("the draft is still there")
	}
}

// What a fetch had received when it was stopped goes, and nothing that was there before.
func TestAFetchThatIsStoppedLeavesNothing(t *testing.T) {
	r, origin := commitFixture(t)
	advanceOrigin(t, origin, "big.md", strings.Repeat("a line\n", 1000))
	packs := filepath.Join(r.mainDir, ".git", "objects", "pack")
	if err := os.MkdirAll(packs, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(packs, "tmp_pack_other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHang(t, "echo x > '"+filepath.Join(packs, "tmp_pack_ours")+"'")
	if _, err := run(r.mainDir, "config", "remote.origin.uploadpack", h.script); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pull(); !errors.Is(err, errTooLong) {
		t.Fatalf("says %v", err)
	}
	h.gone(t)
	if left, _ := filepath.Glob(filepath.Join(packs, "tmp_*")); len(left) != 1 || left[0] != other {
		t.Errorf("there are %v", left)
	}
	if _, err := run(r.mainDir, "config", "--unset", "remote.origin.uploadpack"); err != nil {
		t.Fatal(err)
	}
	if changed, err := r.Pull(); err != nil || !changed {
		t.Errorf("the next pull says %v, %v", changed, err)
	}
}

// A clone that takes too long is not tried again as a full one, which takes longer.
func TestACloneThatIsStopped(t *testing.T) {
	origin := setupOrigin(t)
	asked := filepath.Join(t.TempDir(), "asked")
	h := newHang(t, "echo x >> '"+asked+"'")
	t.Setenv("GIT_SSH_COMMAND", h.script)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	dir := t.TempDir()
	_, err := Open(Config{URL: "ssh://example.test" + origin, Dir: dir})
	if !errors.Is(err, errTooLong) || !strings.Contains(err.Error(), "GIT_CLONE_TIMEOUT") {
		t.Errorf("says %v", err)
	}
	h.gone(t)
	if raw, _ := os.ReadFile(asked); string(raw) != "x\n" {
		t.Errorf("asked origin %d times", len(raw)/2)
	}
	if _, err := os.Stat(filepath.Join(dir, "main")); !os.IsNotExist(err) {
		t.Errorf("a part of the clone stays: %v", err)
	}
}

// A program that ends stops the git that runs: a clone stops at once then, and is not tried
// again.
func TestAProgramThatEnds(t *testing.T) {
	h := newHang(t, "")
	set(t, &withTimeout, func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-h.started
		Stop()
	}()
	t.Setenv("GIT_SSH_COMMAND", h.script)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	dir := t.TempDir()
	if _, err := Open(Config{URL: "ssh://example.test/wiki.git", Dir: dir}); !errors.Is(err, errStopped) {
		t.Errorf("says %v", err)
	}
	h.gone(t)
	<-stopped
	if _, err := os.Stat(filepath.Join(dir, "main")); !os.IsNotExist(err) {
		t.Errorf("a part of the clone stays: %v", err)
	}
	Stop() // with nothing to stop
}

// landsUnheard has the next push of r land on origin although nobody here can hear of it:
// the push is stopped, and origin cannot be asked. The answer lets it be asked again.
func landsUnheard(t *testing.T, r *Repo, origin string) (over func()) {
	t.Helper()
	h := newHang(t, "")
	hook(t, origin, "post-receive", h.script)
	gitOut(t, r.mainDir, "config", "remote.origin.uploadpack", "false")
	return func() {
		h.gone(t)
		gitOut(t, r.mainDir, "config", "--unset", "remote.origin.uploadpack")
	}
}

// A save that landed unheard was undone here. The next one brings the draft to where origin
// has it, and the one after that is saved.
func TestASaveThatLandedUnheard(t *testing.T) {
	for _, expect := range []bool{true, false} {
		r, origin := commitFixture(t)
		id := mustDraft(t, r, "a.md", "a\n", "Alpha page")
		head := draftHead(t, r, id)
		save := func(file string) (CommitResult, error) {
			req := CommitRequest{Worktree: id, Message: "More", Ops: []CommitOp{wr(file, "b\n")}}
			if expect {
				req.ExpectHead = draftHead(t, r, id)
			}
			return r.Commit(req)
		}
		over := landsUnheard(t, r, origin)
		if _, err := save("b.md"); !errors.Is(err, errTooLong) || draftHead(t, r, id) != head {
			t.Fatalf("says %v", err)
		}
		over()
		landed := originRef(t, origin, r.draftPrefix+"/"+id)
		res, err := save("c.md")
		if expect && (err != nil || res.Status != StatusMoved || res.Head != landed) {
			t.Errorf("the next save says %+v, %v; origin is at %s", res, err, landed)
		}
		if !expect && (err == nil || !strings.Contains(err.Error(), "try again")) {
			t.Errorf("the next save says %+v, %v", res, err)
		}
		if now := draftHead(t, r, id); landed == head || now != landed {
			t.Errorf("the draft is at %s, on origin at %s", now, landed)
		}
		draftClean(t, r, id)
		if res, err := save("c.md"); err != nil || res.Status != StatusCommitted {
			t.Errorf("the save after says %+v, %v", res, err)
		}
	}
}

// The same for a draft's details.
func TestDetailsThatLandedUnheard(t *testing.T) {
	for _, based := range []bool{true, false} {
		r, origin := commitFixture(t)
		id := mustDraft(t, r, "a.md", "a\n", "Alpha page")
		write := func() (MetaWriteResult, error) {
			var base *string
			if based {
				base = strp(localRef(t, r, metaRef(id)))
			}
			return r.WriteMeta(id, base, []MetaOp{{Op: MetaAppend, Name: "log", Content: []byte("x\n")}}, "", "")
		}
		over := landsUnheard(t, r, origin)
		if _, err := write(); !errors.Is(err, errTooLong) {
			t.Fatalf("says %v", err)
		}
		over()
		landed := originRef(t, origin, metaRef(id))
		res, err := write()
		if based && (err != nil || res != (MetaWriteResult{Status: StatusStale, Version: landed})) {
			t.Errorf("the next write says %+v, %v; origin is at %s", res, err, landed)
		}
		if !based && (err == nil || !strings.Contains(err.Error(), "try again")) {
			t.Errorf("the next write says %+v, %v", res, err)
		}
		if now := localRef(t, r, metaRef(id)); now != landed {
			t.Errorf("the details are at %s, on origin at %s", now, landed)
		}
		if res, err := write(); err != nil || res.Status != StatusWritten {
			t.Errorf("the write after says %+v, %v", res, err)
		}
	}
}

// A push that origin had not taken when it was stopped may still land.
func TestAPublishThatIsStoppedBeforeItLands(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "a.md", "a\n", "Alpha page")
	h := newHang(t, "")
	hook(t, origin, "pre-receive", h.script)
	publish := func() (PublishResult, error) {
		return r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	}
	trunk := mainHead(t, r)
	if res, err := publish(); !errors.Is(err, errTooLong) || !strings.Contains(err.Error(), "had not landed when") {
		t.Errorf("says %+v, %v", res, err)
	}
	h.gone(t)
	if now := mainHead(t, r); now != trunk {
		t.Errorf("main is at %s, was at %s", now, trunk)
	}
	if res, err := publish(); err != nil || res.Status != PublishPublished || originRef(t, origin, "main") != res.Commit {
		t.Errorf("the next publish says %+v, %v", res, err)
	}
}
