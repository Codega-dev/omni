package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// enforceOut is a save_many answer with the validation fields.
type enforceOut struct {
	manyOut
	NewErrors []struct {
		Path   string `json:"path"`
		Code   string `json:"code"`
		Anchor struct {
			Target string `json:"target"`
		} `json:"anchor"`
	} `json:"new_errors"`
	Diagnostics []validate.FileResult `json:"diagnostics"`
	Counts      validate.Counts       `json:"counts"`
}

func saveEnforced(t *testing.T, s *server, req map[string]any) enforceOut {
	t.Helper()
	var out enforceOut
	if err := json.Unmarshal(callHandler(t, s.saveMany, req), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func asAna() context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "u-ana", Email: "ana@example.com"})
}

// TestEnforce_NewBrokenLinkRefused proves a save that adds a broken link is
// refused with the finding as data and nothing is written: no draft, no
// commit, and an existing draft's head does not move.
func TestEnforce_NewBrokenLinkRefused(t *testing.T) {
	a := page("Setup", "Read the intro.")
	s, r := wtServer(t, map[string]string{"guides/setup.md": a, "guides/intro.md": page("Intro", "")})

	out := saveEnforced(t, s, map[string]any{"message": "Link it", "files": []map[string]any{
		{"path": "guides/setup.md", "body": "Read [the steps](steps.md).\n", "base_version": ver(a)},
	}})
	if out.Status != statusInvalid || len(out.NewErrors) != 1 || out.NewErrors[0].Path != "guides/setup.md" ||
		out.NewErrors[0].Code != validate.CodeBrokenLink || out.NewErrors[0].Anchor.Target != "steps.md" {
		t.Fatalf("out = %+v", out)
	}
	if r.commitCalls != 0 || len(r.drafts) != 0 {
		t.Fatalf("a refused save wrote: commits=%d drafts=%d", r.commitCalls, len(r.drafts))
	}

	// The same refusal inside an existing draft leaves its head where it was.
	ok := saveEnforced(t, s, map[string]any{"message": "Fix the intro", "files": []map[string]any{
		{"path": "guides/intro.md", "source": page("Intro", "Welcome."), "base_version": ver(page("Intro", ""))},
	}})
	if ok.Status != statusSaved {
		t.Fatalf("valid save: %+v", ok)
	}
	head := r.heads[ok.Draft]
	out = saveEnforced(t, s, map[string]any{"draft": ok.Draft, "message": "Link it", "files": []map[string]any{
		{"path": "guides/setup.md", "body": "Read [the steps](steps.md).\n"},
	}})
	if out.Status != statusInvalid || r.heads[ok.Draft] != head || r.commitCalls != 1 {
		t.Fatalf("draft save: status=%s head %s -> %s commits=%d", out.Status, head, r.heads[ok.Draft], r.commitCalls)
	}
}

// TestEnforce_PreExistingErrorsDoNotBlock proves a page that already has a
// broken link saves when the change adds none, and the old error comes back
// as a diagnostic that is not new.
func TestEnforce_PreExistingErrorsDoNotBlock(t *testing.T) {
	a := page("Setup", "See [old](gone.md).")
	s, _ := wtServer(t, map[string]string{"guides/setup.md": a})
	out := saveEnforced(t, s, map[string]any{"message": "Reword", "files": []map[string]any{
		{"path": "guides/setup.md", "body": "Still see [old](gone.md), reworded.\n", "base_version": ver(a)},
	}})
	if out.Status != statusSaved {
		t.Fatalf("out = %+v", out)
	}
	if out.Counts.Errors != 1 || out.Counts.NewErrors != 0 || len(out.Diagnostics) != 1 ||
		out.Diagnostics[0].Findings[0].New || out.Diagnostics[0].Findings[0].Code != validate.CodeBrokenLink {
		t.Fatalf("diagnostics = %+v counts = %+v", out.Diagnostics, out.Counts)
	}
}

// TestEnforce_DeleteLeavingInboundLinks proves decision 5: deleting a linked
// page is refused (the new error is in the linking page), and the same
// delete saves once the save also removes the link.
func TestEnforce_DeleteLeavingInboundLinks(t *testing.T) {
	home := page("Home", "Start with [setup](guides/setup.md).")
	setup := page("Setup", "Steps.")
	s, r := wtServer(t, map[string]string{"home.md": home, "guides/setup.md": setup})

	out := saveEnforced(t, s, map[string]any{"message": "Drop setup", "deletes": []map[string]any{
		{"path": "guides/setup.md", "base_version": ver(setup)},
	}})
	if out.Status != statusInvalid || len(out.NewErrors) != 1 || out.NewErrors[0].Path != "home.md" {
		t.Fatalf("delete alone: %+v", out)
	}
	if r.commitCalls != 0 {
		t.Fatal("a refused delete was committed")
	}

	out = saveEnforced(t, s, map[string]any{"message": "Drop setup",
		"files":   []map[string]any{{"path": "home.md", "body": "Start here.\n", "base_version": ver(home)}},
		"deletes": []map[string]any{{"path": "guides/setup.md", "base_version": ver(setup)}},
	})
	if out.Status != statusSaved {
		t.Fatalf("delete with the link removed: %+v", out)
	}
	if _, still := r.drafts[out.Draft]["guides/setup.md"]; still {
		t.Error("the delete did not land")
	}
}

// TestEnforce_LegacySaveRefusalIsAnError proves today's single-file caller
// gets a NOT_ALLOWED error for a save that adds an error, so it never marks
// the page saved, and that nothing was written.
func TestEnforce_LegacySaveRefusalIsAnError(t *testing.T) {
	s, r := wtServer(t, map[string]string{"guides/setup.md": page("Setup", "Steps.")})
	err := callHandlerErr(t, s.save, map[string]any{"slug": "guides/setup", "body": "See [x](missing.md).\n"})
	var ce *plugin.CodedError
	if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed ||
		!strings.Contains(ce.Message, "1 new error") || !strings.Contains(ce.Message, "guides/setup.md") {
		t.Fatalf("err = %v, want NOT_ALLOWED naming the new error", err)
	}
	if r.commitCalls != 0 {
		t.Error("a refused legacy save was committed")
	}
	// A body save of a page that already lacks a title is still allowed.
	s2, _ := wtServer(t, map[string]string{"notes.md": "no front matter\n"})
	callHandler(t, s2.save, map[string]any{"slug": "notes", "body": "still none\n"})
}

// TestEnforce_MovedBetweenValidateAndWrite proves the commit is pinned to
// the head that was validated: a change landing in between answers moved
// when the caller pinned expect_head, and otherwise the save starts over and
// is validated again (here the competing change makes it invalid).
func TestEnforce_MovedBetweenValidateAndWrite(t *testing.T) {
	setup, target := page("Setup", "Steps."), page("Target", "")
	s, r := wtServer(t, map[string]string{"guides/setup.md": setup, "guides/target.md": target})
	first := saveEnforced(t, s, map[string]any{"message": "Start", "files": []map[string]any{
		{"path": "guides/setup.md", "body": "Steps, revised.\n"},
	}})
	draft := first.Draft

	// Pinned: the caller's expect_head is honoured and nothing is retried.
	r.beforeCommit = func() bool { r.land(draft, map[string]*string{"other.md": str(page("Other", ""))}); return false }
	out := saveEnforced(t, s, map[string]any{"draft": draft, "expect_head": r.heads[draft], "message": "Edit",
		"files": []map[string]any{{"path": "guides/setup.md", "body": "Pinned edit.\n"}}})
	if out.Status != statusMoved || strings.Contains(r.drafts[draft]["guides/setup.md"], "Pinned") {
		t.Fatalf("pinned: %+v", out)
	}

	// Unpinned: the competing change deletes the page the edit links to. The
	// first commit answers moved; the retry re-validates and refuses.
	r.beforeCommit = func() bool { r.land(draft, map[string]*string{"guides/target.md": nil}); return false }
	out = saveEnforced(t, s, map[string]any{"draft": draft, "message": "Link",
		"files": []map[string]any{{"path": "guides/setup.md", "body": "See [target](target.md).\n"}}})
	if out.Status != statusInvalid || strings.Contains(r.drafts[draft]["guides/setup.md"], "target.md") {
		t.Fatalf("unpinned: %+v", out)
	}

	// A draft that keeps moving answers moved after the retry.
	r.beforeCommit = func() bool { r.land(draft, map[string]*string{"other.md": str(page("Other", "again"))}); return true }
	out = saveEnforced(t, s, map[string]any{"draft": draft, "message": "Edit",
		"files": []map[string]any{{"path": "guides/setup.md", "body": "Busy edit.\n"}}})
	r.beforeCommit = nil
	if out.Status != statusMoved {
		t.Fatalf("busy: %+v", out)
	}
}

// TestEnforce_NewDraftPinnedToValidatedTrunk proves a new draft branches off
// exactly the trunk commit it was validated against, so a publish landing in
// between cannot slip an unvalidated state into it.
func TestEnforce_NewDraftPinnedToValidatedTrunk(t *testing.T) {
	setup, target := page("Setup", "Steps."), page("Target", "")
	s, r := wtServer(t, map[string]string{"guides/setup.md": setup, "guides/target.md": target})
	validated := r.heads[""]
	r.beforeCommit = func() bool { r.land("", map[string]*string{"guides/target.md": nil}); return false }
	out := saveEnforced(t, s, map[string]any{"message": "Link", "files": []map[string]any{
		{"path": "guides/setup.md", "body": "See [target](target.md).\n", "base_version": ver(setup)},
	}})
	if out.Status != statusSaved || r.lastReq.From != validated {
		t.Fatalf("out=%+v from=%q want %q", out, r.lastReq.From, validated)
	}
	if _, ok := r.drafts[out.Draft]["guides/target.md"]; !ok {
		t.Error("the draft was not cut from the validated trunk")
	}
}

// TestEnforce_RaceDeleteVersusLink runs two saves to one draft at once: one
// deletes a page, the other links to it. Each is valid alone; together they
// break a link. Pinning makes exactly one land and the other re-validate
// and be refused, every time. Run with -race.
func TestEnforce_RaceDeleteVersusLink(t *testing.T) {
	for i := 0; i < 25; i++ {
		setup, target := page("Setup", "Steps."), page("Target", "")
		s, r := wtServer(t, map[string]string{"guides/setup.md": setup, "guides/target.md": target})
		draft := saveEnforced(t, s, map[string]any{"message": "Start", "files": []map[string]any{
			{"path": "guides/setup.md", "body": "Steps, revised.\n"},
		}}).Draft

		reqs := []map[string]any{
			{"draft": draft, "message": "Drop target", "deletes": []map[string]any{{"path": "guides/target.md"}}},
			{"draft": draft, "message": "Link target", "files": []map[string]any{
				{"path": "guides/setup.md", "body": "See [target](target.md).\n"}}},
		}
		statuses := make([]string, len(reqs))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for k, req := range reqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				raw, _ := json.Marshal(req)
				b, err := s.saveMany(context.Background(), raw)
				if err != nil {
					statuses[k] = "error: " + err.Error()
					return
				}
				var o manyOut
				_ = json.Unmarshal(b, &o)
				statuses[k] = o.Status
			}()
		}
		close(start)
		wg.Wait()

		saved := 0
		for _, st := range statuses {
			switch st {
			case statusSaved:
				saved++
			case statusInvalid:
			default:
				t.Fatalf("run %d: status %q", i, st)
			}
		}
		r.mu.Lock()
		tree := r.drafts[draft]
		_, hasTarget := tree["guides/target.md"]
		linked := strings.Contains(tree["guides/setup.md"], "target.md")
		r.mu.Unlock()
		if saved != 1 || (linked && !hasTarget) {
			t.Fatalf("run %d: statuses %v, target kept %v, linked %v", i, statuses, hasTarget, linked)
		}
	}
}
