package main

import (
	"slices"
	"testing"

	"example.com/omni-plugin-wiki/internal/sign"
)

// TestE2E_PublishCheck proves the check tells beforehand what a publish refuses,
// what it leaves behind and what is scheduled, and changes nothing.
func TestE2E_PublishCheck(t *testing.T) {
	t.Parallel()
	r := newScheduleRig(t, map[string]string{
		"home.md": page("Home", ""), "en/sop.md": signed("SOP", "Old.", ana.Email), "de/sop.md": page("SOP", "Alt."),
		"en/tides.md": page("Tides", "Old."), "de/tides.md": page("Gezeiten", "Alt."), "fr/tides.md": page("Marées", ""),
	})
	r.s.scope = sign.Scope{DefaultLanguage: "en", Languages: []string{"en", "de", "fr"}}
	r.s.signs.scope = r.s.scope
	check := func() publishCheck {
		t.Helper()
		head := r.run(t, r.origin, "for-each-ref")
		var out publishCheck
		if err := call(as(cam), r.s.draftPublishCheck, map[string]any{"draft": "sop"}, &out); err != nil {
			t.Fatal(err)
		}
		if r.run(t, r.origin, "for-each-ref") != head {
			t.Error("the check wrote something")
		}
		return out
	}
	r.draft(t, map[string]string{"en/tides.md": page("Tides", "New."), "de/tides.md": page("Gezeiten", "Neu.")})
	got := check()
	if len(got.NewErrors)+len(got.Unsigned)+len(got.Suggestions)+got.CommentsOpen > 0 || got.Behind || got.Schedule != nil || !got.CanSchedule {
		t.Errorf("a draft with nothing wrong: %+v", got)
	}
	if want := []staleTranslation{{Path: "fr/tides.md", Lang: "fr", LangName: "Français", Of: "en/tides.md"}}; !slices.Equal(got.Translations, want) {
		t.Errorf("translations = %+v", got.Translations)
	}
	r.schedule(t)
	if got := check(); got.Schedule == nil || got.Schedule.State != scheduleWaiting {
		t.Errorf("schedule = %+v", got.Schedule)
	}
	r.s.schedules = &fakeSchedules{missing: true}
	if got := check(); got.CanSchedule || got.Schedule != nil {
		t.Errorf("without the table: %+v", got)
	}

	r.gitDraft(t, map[string]string{"en/sop.md": signed("SOP", "New.", ana.Email), "home.md": page("Home", "[gone](nowhere.md)")})
	r.mustWriteReview(t, "home.md", "c1")
	r.push(t, "Publish", map[string]string{"fr/new.md": page("New", "")})
	r.pull(t)
	got = check()
	if len(got.NewErrors) != 1 || got.NewErrors[0].Path != "home.md" || got.CommentsOpen != 1 || !got.Behind || got.Schedule != nil {
		t.Errorf("check = %+v", got)
	}
	if len(got.Unsigned) != 1 || got.Unsigned[0].Path != "en/sop.md" || !slices.Equal(got.Unsigned[0].Missing, []string{ana.Email}) {
		t.Errorf("unsigned = %+v", got.Unsigned)
	}
	if len(got.Unsigned) == 1 && got.MinorCorrection.Possible != (len(got.Unsigned[0].Correction) == 0) {
		t.Errorf("minor correction = %+v for %+v", got.MinorCorrection, got.Unsigned[0].Correction)
	}
}
