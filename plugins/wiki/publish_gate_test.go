package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// newDraft cuts a draft off trunk and applies changes to it directly, as a
// writer outside the wiki (the Files page) could, so its content was never
// validated. nil content deletes.
func (r *wtRepo) newDraft(id, creator string, changes map[string]*string) {
	r.mu.Lock()
	r.drafts[id] = copyTree(r.trunk)
	r.bases[id], r.baseHeads[id] = copyTree(r.trunk), r.heads[""]
	r.creators[id] = creator
	r.initMetaLocked(id, creator, id)
	r.heads[id] = id + "-0"
	r.mu.Unlock()
	r.land(id, changes)
}

// pubOut is wiki.draft.publish's answer.
type pubOut struct {
	OK        bool                   `json:"ok"`
	Status    string                 `json:"status"`
	Commit    string                 `json:"commit"`
	Head      string                 `json:"head"`
	Trunk     string                 `json:"trunk"`
	Files     []backend.ConflictFile `json:"files"`
	NewErrors []struct {
		Path string `json:"path"`
		Code string `json:"code"`
	} `json:"new_errors"`
}

func publish(t *testing.T, s *server, draft string) pubOut {
	t.Helper()
	var out pubOut
	raw := callHandler(t, s.draftPublish, map[string]any{"draft": draft, "statuses": true})
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// countingGate counts Publish calls on a wtRepo.
type countingGate struct {
	*wtView
	mu       sync.Mutex
	publishN int
}

func (g *countingGate) Publish(ctx context.Context, req backend.PublishRequest) (backend.PublishResult, error) {
	g.mu.Lock()
	g.publishN++
	g.mu.Unlock()
	return g.wtView.Publish(ctx, req)
}

// TestGate_PublishLands proves a clean draft publishes pinned to the head
// and trunk it validated, the draft is gone, and the old-client answer still
// carries ok: true.
func TestGate_PublishLands(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "Hi.")})
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", "[home](home.md)"))})
	head := r.heads["ana-intro"]

	raw := callHandler(t, s.draftPublish, map[string]any{"draft": "ana-intro"})
	var out pubOut
	_ = json.Unmarshal(raw, &out)
	if !out.OK || out.Status != statusPublished || out.Commit == "" {
		t.Fatalf("out = %s", raw)
	}
	if len(r.published) != 1 || r.published[0] != head || r.drafts["ana-intro"] != nil {
		t.Fatalf("published %v (want %s), draft left %v", r.published, head, r.drafts["ana-intro"] != nil)
	}
	if _, ok := r.trunk["intro.md"]; !ok {
		t.Error("the draft's page is not on trunk")
	}
	if _, ok := s.pages["intro"]; !ok {
		t.Error("the served tree was not reloaded")
	}
}

// TestGate_NewErrorRefused proves a draft that would add an error to trunk
// (here a delete leaving an inbound link, made outside the wiki) is refused:
// as data with statuses, as a NOT_ALLOWED error without, and trunk and the
// draft are untouched either way.
func TestGate_NewErrorRefused(t *testing.T) {
	s, r := wtServer(t, map[string]string{
		"home.md": page("Home", "See [setup](guides/setup.md)."), "guides/setup.md": page("Setup", ""),
	})
	r.newDraft("ben-cleanup", "ben@example.com", map[string]*string{"guides/setup.md": nil})
	trunk := r.heads[""]

	out := publish(t, s, "ben-cleanup")
	if out.Status != statusInvalid || len(out.NewErrors) != 1 || out.NewErrors[0].Path != "home.md" ||
		out.NewErrors[0].Code != validate.CodeBrokenLink {
		t.Fatalf("out = %+v", out)
	}
	err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": "ben-cleanup"})
	var ce *plugin.CodedError
	if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed || !strings.Contains(ce.Message, "1 new error") {
		t.Fatalf("old client err = %v", err)
	}
	if r.heads[""] != trunk || len(r.published) != 0 || r.drafts["ben-cleanup"] == nil {
		t.Fatal("a refused publish changed trunk or dropped the draft")
	}
}

// TestGate_PreExistingErrorsPublish proves errors trunk already has do not
// block a draft that adds none.
func TestGate_PreExistingErrorsPublish(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "[old](gone.md)")})
	r.newDraft("ana-more", "ana@example.com", map[string]*string{"more.md": str(page("More", ""))})
	if out := publish(t, s, "ana-more"); out.Status != statusPublished {
		t.Fatalf("out = %+v", out)
	}
}

// TestGate_MovedAfterValidation proves a save landing between the gate's
// validation and git.publish is never published unvalidated: the answer is
// moved and trunk is unchanged.
func TestGate_MovedAfterValidation(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", ""))})
	r.beforePublish = func() bool {
		r.land("ana-intro", map[string]*string{"intro.md": str(page("Intro", "[broken](nowhere.md)"))})
		return false
	}
	trunk := r.heads[""]
	out := publish(t, s, "ana-intro")
	if out.Status != statusMoved || out.Head != r.heads["ana-intro"] || r.heads[""] != trunk {
		t.Fatalf("out = %+v", out)
	}
	// The save that landed broke a link: the next publish validates the new
	// head and refuses it, so it never reaches trunk.
	if out := publish(t, s, "ana-intro"); out.Status != statusInvalid || r.heads[""] != trunk {
		t.Fatalf("after the move: %+v", out)
	}

	// An old client gets the move as an error.
	r.newDraft("ana-next", "ana@example.com", map[string]*string{"next.md": str(page("Next", ""))})
	r.beforePublish = func() bool {
		r.land("ana-next", map[string]*string{"other.md": str(page("Other", ""))})
		return false
	}
	err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": "ana-next"})
	if err == nil || !strings.Contains(err.Error(), "changed while publishing") {
		t.Fatalf("old client err = %v", err)
	}
}

// TestGate_TrunkMovedRevalidates proves a trunk move between validation and
// publish makes the gate validate again against the new trunk: here the
// newly published page links to one the draft deletes, so the second pass
// refuses.
func TestGate_TrunkMovedRevalidates(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", ""), "old.md": page("Old", "")})
	g := &countingGate{wtView: r.at("")}
	s.src = g
	r.newDraft("ana-tidy", "ana@example.com", map[string]*string{"old.md": nil})
	r.beforePublish = func() bool {
		r.land("", map[string]*string{"news.md": str(page("News", "[old](old.md)"))})
		return false
	}
	out := publish(t, s, "ana-tidy")
	if out.Status != statusInvalid || len(out.NewErrors) != 1 || out.NewErrors[0].Path != "news.md" || g.publishN != 1 {
		t.Fatalf("out = %+v publishes = %d", out, g.publishN)
	}

	// A harmless trunk move publishes on the next pass.
	r.land("", map[string]*string{"news.md": str(page("News", ""))})
	r.beforePublish = func() bool {
		r.land("", map[string]*string{"later.md": str(page("Later", ""))})
		return false
	}
	g.publishN = 0
	out = publish(t, s, "ana-tidy")
	if out.Status != statusPublished || g.publishN != 2 {
		t.Fatalf("out = %+v publishes = %d", out, g.publishN)
	}
	if _, ok := r.trunk["later.md"]; !ok {
		t.Error("the publish dropped trunk's newer page")
	}
}

// TestGate_TrunkKeepsMoving proves the gate gives up after
// maxPublishAttempts passes with trunk_moved, and the draft is kept.
func TestGate_TrunkKeepsMoving(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	g := &countingGate{wtView: r.at("")}
	s.src = g
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", ""))})
	n := 0
	r.beforePublish = func() bool {
		n++
		r.land("", map[string]*string{"busy.md": str(page("Busy", strings.Repeat("x", n)))})
		return true
	}
	out := publish(t, s, "ana-intro")
	if out.Status != statusTrunkMoved || out.Trunk != r.heads[""] || g.publishN != maxPublishAttempts {
		t.Fatalf("out = %+v publishes = %d", out, g.publishN)
	}
	if err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": "ana-intro"}); err == nil ||
		!strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("old client err = %v", err)
	}
	if r.drafts["ana-intro"] == nil {
		t.Error("the draft was dropped")
	}
}

// TestGate_ConflictCarriesThreeVersions proves a conflict answers each file
// with its base, draft and trunk versions, each readable through wiki.page
// {version}, so a publisher can resolve it in the app.
func TestGate_ConflictCarriesThreeVersions(t *testing.T) {
	base, mine, theirs := page("Setup", "one"), page("Setup", "draft two"), page("Setup", "trunk two")
	s, r := wtServer(t, map[string]string{"guides/setup.md": base})
	r.newDraft("ana-setup", "ana@example.com", map[string]*string{"guides/setup.md": str(mine)})
	r.land("", map[string]*string{"guides/setup.md": str(theirs)})

	out := publish(t, s, "ana-setup")
	want := backend.ConflictFile{Path: "guides/setup.md", BaseVersion: ver(base), DraftVersion: ver(mine), TrunkVersion: ver(theirs)}
	if out.Status != statusConflict || out.Trunk != r.heads[""] || len(out.Files) != 1 || out.Files[0] != want {
		t.Fatalf("out = %+v", out)
	}
	for v, text := range map[string]string{want.BaseVersion: "one", want.DraftVersion: "draft two", want.TrunkVersion: "trunk two"} {
		var p struct {
			Body string `json:"body"`
		}
		_ = json.Unmarshal(callHandler(t, s.page, map[string]any{"path": "guides/setup.md", "version": v}), &p)
		if !strings.Contains(p.Body, text) {
			t.Errorf("version %s body = %q, want %q", v, p.Body, text)
		}
	}
	err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": "ana-setup"})
	if err == nil || !strings.Contains(err.Error(), "guides/setup.md") || !strings.Contains(err.Error(), "kept") {
		t.Fatalf("old client err = %v", err)
	}
}

// TestGate_RaceSavesAndPublish publishes while saves land in the same
// draft, some of which would break a link. Whatever interleaving wins, what
// reaches trunk is exactly a draft head the gate validated, and it adds no
// error. Run with -race.
func TestGate_RaceSavesAndPublish(t *testing.T) {
	landed := 0
	for i := 0; i < 40; i++ {
		s, r := wtServer(t, map[string]string{"home.md": page("Home", ""), "guides/target.md": page("Target", "")})
		r.newDraft("ana-work", "ana@example.com", map[string]*string{"guides/setup.md": str(page("Setup", ""))})
		trunk0, err := s.val.Snapshot(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}

		reqs := []map[string]any{
			{"draft": "ana-work", "message": "Drop target", "deletes": []map[string]any{{"path": "guides/target.md"}}},
			{"draft": "ana-work", "message": "Link", "files": []map[string]any{
				{"path": "guides/setup.md", "source": page("Setup", "[t](target.md)")}}},
			{"draft": "ana-work", "message": "More", "files": []map[string]any{
				{"path": "more.md", "source": page("More", ""), "base_version": ""}}},
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, req := range reqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				raw, _ := json.Marshal(req)
				_, _ = s.saveMany(context.Background(), raw) // a save after the publish finds no draft
			}()
		}
		var pub pubOut
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			raw, _ := json.Marshal(map[string]any{"draft": "ana-work", "statuses": true})
			b, err := s.draftPublish(context.Background(), raw)
			if err == nil {
				_ = json.Unmarshal(b, &pub)
			}
		}()
		close(start)
		wg.Wait()

		if pub.Status != statusPublished {
			continue // moved or invalid: nothing landed, which the other tests cover
		}
		landed++
		r.mu.Lock()
		published := copyTree(r.trees[r.published[0]])
		now := copyTree(r.trunk)
		r.mu.Unlock()
		for p, c := range published {
			if now[p] != c {
				t.Fatalf("run %d: trunk %s differs from the validated draft head", i, p)
			}
		}
		after, err := s.val.Snapshot(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		res := validate.Validate(validate.NewView(trunk0, nil, nil), validate.NewView(after, nil, nil), validate.NewView(after, nil, nil).Pages())
		if res.Counts.NewErrors != 0 {
			t.Fatalf("run %d: publish added errors: %+v", i, res)
		}
	}
	if landed == 0 {
		t.Fatal("no run published, so the race was never checked")
	}
	t.Logf("%d of 40 runs published", landed)
}
