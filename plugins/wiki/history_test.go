package main

import (
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
)

type historyOut struct {
	History  []historyRow `json:"history"`
	More     bool         `json:"more"`
	Archived []struct{ Name string }
}

func (g *gitRig) history(t *testing.T, req map[string]any) historyOut {
	t.Helper()
	var out historyOut
	if err := call(as(cam), g.s.history, req, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (g *gitRig) restore(t *testing.T, req map[string]any) saveOutcome {
	t.Helper()
	var out saveOutcome
	if err := call(as(cam), g.s.historyRestore, req, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestE2E_HistoryIsWhatWasPublished: a draft of two saves is one version once it is
// published, with its message; any version opens, and comes back into a new draft.
func TestE2E_HistoryIsWhatWasPublished(t *testing.T) {
	t.Parallel()
	hours := func(version, text string) string {
		return "---\ntitle: Hours\nversion: \"" + version + "\"\n---\n" + text + "\n"
	}
	first := hours("1", "Nine to five.")
	g := newGitRig(t, map[string]string{"home.md": page("Home", "Hello."), "hours.md": first})
	g.draft(t, map[string]string{"hours.md": hours("2", "Nine to six.")})
	last := hours("2", "Nine to seven.")
	saveMany(t, g.s, map[string]any{"draft": "sop", "message": "Again", "files": []any{map[string]any{"path": "hours.md", "source": last}}})

	in := g.history(t, map[string]any{"slug": "hours", "draft": "sop"})
	if len(in.History) != 3 || in.History[0].Message != "Again" || in.More {
		t.Fatalf("in the draft: %+v", in)
	}
	g.mustPublish(t, map[string]any{"message": "Longer hours"})

	out := g.history(t, map[string]any{"slug": "hours"})
	if len(out.History) != 2 || out.More {
		t.Fatalf("published: %+v", out)
	}
	now, was := out.History[0], out.History[1]
	if now.Message != "Longer hours" || now.Version != ver(last) || now.Before != ver(first) || now.DocVersion != "2" || now.PDF != "" ||
		!strings.Contains(now.Diff, "+Nine to seven.") || strings.Contains(now.Diff, "six") {
		t.Errorf("the publish: %+v", now)
	}
	if was.Version != ver(first) || was.DocVersion != "1" || !slices.Equal(was.Authors, []string{"seed"}) {
		t.Errorf("the one before: %+v", was)
	}
	if one := g.history(t, map[string]any{"slug": "hours", "limit": 1}); len(one.History) != 1 || !one.More {
		t.Errorf("one of two: %+v", one)
	}

	// The version it has makes no draft.
	drafts := len(g.drafts(t))
	if out := g.restore(t, map[string]any{"slug": "hours", "version": now.Version}); out.Status != statusUnchanged || out.Draft != "" {
		t.Errorf("the same version: %+v", out)
	}
	if n := len(g.drafts(t)); n != drafts {
		t.Errorf("%d drafts, want %d", n, drafts)
	}
	back := g.restore(t, map[string]any{"slug": "hours", "version": was.Version})
	if back.Status != statusSaved || !back.Created || back.Versions["hours.md"] != ver(first) {
		t.Fatalf("restore: %+v", back)
	}
	rows := g.history(t, map[string]any{"slug": "hours", "draft": back.Draft})
	if rows.History[0].Message != "Restore an earlier version of Hours" || rows.History[0].Version != ver(first) {
		t.Errorf("the draft's history: %+v", rows.History[0])
	}
	if g.show("main", "hours.md") != strings.TrimRight(last, "\n") && g.show("main", "hours.md") != last {
		t.Errorf("the published page changed: %q", g.show("main", "hours.md"))
	}
	// Into a draft there is.
	if again := g.restore(t, map[string]any{"slug": "hours", "version": now.Version, "draft": back.Draft}); again.Status != statusSaved || again.Draft != back.Draft || again.Created {
		t.Errorf("into the draft: %+v", again)
	}
}

func (g *gitRig) drafts(t *testing.T) []backend.DraftRow {
	t.Helper()
	rows, err := g.git.Drafts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestRestore_WithTheErrorsItHas: a text whose link leads nowhere any more is saved,
// says so, and cannot be published; a save of the same text is refused.
func TestRestore_WithTheErrorsItHas(t *testing.T) {
	old := page("A", "See [B](/b/).")
	s, r := wtServer(t, map[string]string{"a.md": old, "b.md": page("B", "x")})
	r.land("", map[string]*string{"a.md": str(page("A", "Nothing to see.")), "b.md": nil})
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if out := saveMany(t, s, map[string]any{"message": "m", "files": []any{map[string]any{"path": "a.md", "source": old}}}); out.Status != statusInvalid {
		t.Fatalf("a save: %+v", out)
	}
	var out saveOutcome
	if err := call(as(cam), s.historyRestore, map[string]any{"path": "a.md", "version": ver(old)}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != statusSaved || out.Counts == nil || out.Counts.NewErrors != 1 || r.tree(out.Draft)["a.md"] != old {
		t.Fatalf("restore: %+v, page %q", out, r.tree(out.Draft)["a.md"])
	}
	// The page that is gone comes back, and with it the link leads somewhere.
	was := page("B", "x")
	draft := out.Draft
	out = saveOutcome{}
	if err := call(as(cam), s.historyRestore, map[string]any{"path": "b.md", "version": ver(was), "draft": draft}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != statusSaved || out.Draft != draft || out.Counts.Errors != 0 || r.tree(draft)["b.md"] != was {
		t.Errorf("a page that is gone: %+v", out)
	}
}

// TestRestore_KeepsTheSignaturesThereAre: an old text brings nobody's approval back,
// and takes none away.
func TestRestore_KeepsTheSignaturesThereAre(t *testing.T) {
	entry := func(who string) []sign.SignedEntry {
		return []sign.SignedEntry{{Email: who + "@example.com", Name: who, Title: "Pilot", SignedAt: "2026-01-02T03:04:05Z", Meaning: "approved", Fingerprint: "v1:" + who}}
	}
	with := func(text, who string) string {
		b, err := sign.WriteSigned([]byte(page("A", text)), entry(who))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	old, bare := with("Old.", "ana"), "No settings at all.\n"
	s, r := wtServer(t, map[string]string{"a.md": old, "c.md": bare})
	r.land("", map[string]*string{"a.md": str(with("New.", "ben"))})
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	var out saveOutcome
	if err := call(as(cam), s.historyRestore, map[string]any{"path": "a.md", "version": ver(old)}, &out); err != nil {
		t.Fatal(err)
	}
	if got := r.tree(out.Draft)["a.md"]; out.Status != statusSaved || got != with("Old.", "ben") {
		t.Errorf("%+v, page %q", out, got)
	}
	err := call(as(cam), s.historyRestore, map[string]any{"path": "a.md", "version": ver(bare)}, nil)
	wantCode(t, err, "NOT_ALLOWED", "cannot hold the signatures")
	if err := call(as(cam), s.historyRestore, map[string]any{"path": "a.md"}, nil); err == nil {
		t.Error("restored without a version")
	}
	err = call(as(cam), s.historyRestore, map[string]any{"path": "pdf/a.md", "version": ver(old)}, nil)
	wantCode(t, err, "NOT_ALLOWED", "archive")
}

// TestArchivedVersion: a version's PDF is the one made from its text, else one of its
// number; the publish's own before one drawn later, that before an imported one.
func TestArchivedVersion(t *testing.T) {
	var all []archivedPDF
	for _, n := range []string{
		"2020-01-01_v1_imported.pdf",
		"2020-02-01_v1_regen.pdf",
		"2021-01-01_v2_imported.pdf",
		"2021-02-01_v2_imported.pdf",
		"2022-01-01_v3_aaaaaaaaaaaa.pdf",
		"2022-02-01_v3_bbbbbbbbbbbb.pdf",
		"2022-03-01_v3_bbbbbbbbbbbb_regen.pdf",
	} {
		a, ok := parseArchiveName(n)
		if !ok {
			t.Fatal(n)
		}
		all = append(all, a)
	}
	blob := func(c string) string { return strings.Repeat(c, 40) }
	for _, c := range []struct{ blob, version, want string }{
		{blob("b"), "3", "2022-02-01_v3_bbbbbbbbbbbb.pdf"},
		{blob("a"), "9", "2022-01-01_v3_aaaaaaaaaaaa.pdf"},
		{blob("c"), "3", "2022-02-01_v3_bbbbbbbbbbbb.pdf"},
		{blob("c"), "02", "2021-02-01_v2_imported.pdf"},
		{blob("c"), "1", "2020-02-01_v1_regen.pdf"},
		{blob("c"), "4", ""},
		{blob("c"), "", ""},
	} {
		if got := archivedVersion(all, c.blob, c.version); got != c.want {
			t.Errorf("%s v%q: %q, want %q", c.blob[:3], c.version, got, c.want)
		}
	}
}
