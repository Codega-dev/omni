package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

var publishNow = time.Date(2026, 12, 21, 23, 30, 0, 0, time.UTC)

func publishCase(change func(*publishCheck)) publishCheck {
	c := publishCheck{Draft: "spring", Head: "h1", CanSchedule: true}
	change(&c)
	return c
}

func TestPublishRows(t *testing.T) {
	unsigned := []unsignedPage{{Path: "sop.md", Missing: []string{"Ada"}, AnyOf: []string{"Grace"}}}
	owed := []owedLog{{Title: "Guide", Page: "guide.md", Pages: []string{"a.md", "b.md"}}}
	for name, c := range map[string]struct {
		check  publishCheck
		behind behindCount
		not    bool // the caller may not publish
		choose publishChoices
		want   string // the outline
		says   string // stop | warn | info | the button, ! when it is not ready
	}{
		"nothing": {check: publishCase(func(*publishCheck) {}), says: "||| Publish"},
		"stopped": {
			check: publishCase(func(c *publishCheck) {
				c.NewErrors = []pathFinding{{Path: "a.md", Finding: validate.Finding{Message: "a broken link"}}}
				c.Suggestions = []pendingPage{{Path: "a.md"}, {Path: "b.md", Unreadable: true}}
				c.Unsigned = unsigned
			}),
			choose: publishChoices{Minor: true, Later: true, At: "x"}, // a minor correction is not possible
			want: "To fix\n  A.MD: a broken link\nSuggested edits\n  A.MD: suggested edits\n  B.MD: its comments and suggestions could not be read, so there may be some\n" +
				"To be signed\n  SOP.MD: waiting for Ada, Grace\n",
			says: "1 problem to fix. Suggested edits to accept or reject on 2 pages. 1 page still to be signed.||| Publish!",
		},
		"a minor correction": {
			check:  publishCase(func(c *publishCheck) { c.Unsigned, c.MinorCorrection.Possible, c.ChangeLogs = unsigned, true, owed }),
			choose: publishChoices{Minor: true}, says: "||| Publish",
		},
		"a change log": {
			check: publishCase(func(c *publishCheck) { c.ChangeLogs = owed }), want: "Change log\n  Guide: A.MD, B.MD\n",
			says: "|The change log says nothing about this yet. Add an entry to it, or publish without one.|| Publish!",
		},
		"without one": {
			check: publishCase(func(c *publishCheck) { c.ChangeLogs = owed }), choose: publishChoices{Unlogged: true}, want: "Change log\n  Guide: A.MD, B.MD\n",
			says: "|The change log says nothing about this yet. Add an entry to it, or publish without one.|| Publish",
		},
		"what goes with it": {
			check: publishCase(func(c *publishCheck) {
				c.CommentsOpen, c.Translations = 1, []staleTranslation{{Path: "fr/a.md", LangName: "Français", Of: "a.md"}}
			}),
			behind: behindCount{Old: 1, Missing: 2, Model: true}, want: "Translations that stay as they are\n  Français: A.MD\n",
			says: "||1 open comment will be gone with the draft. Some translations stay as they are, though the page they translate changes. Of the pages it changes there are 1 translation out of date and 2 translations missing.| Publish",
		},
		"by who may not publish": {check: publishCase(func(*publishCheck) {}), not: true, choose: publishChoices{Later: true, At: "x"},
			says: "Only a publisher can publish it.||| Publish!"},
		"a set time": {check: publishCase(func(*publishCheck) {}), choose: publishChoices{Later: true, At: "x"}, says: "||| Schedule"},
		"scheduled": {
			check: publishCase(func(c *publishCheck) {
				c.Schedule = &scheduleOut{PublishAt: "2026-12-24T08:00:00Z", ByName: "Pat", State: scheduleWaiting}
			}),
			says: "||Set to be published at 2026-12-24 09:00 by Pat.| Change the time",
		},
		"not published": {
			check: publishCase(func(c *publishCheck) {
				c.Schedule = &scheduleOut{PublishAt: "2026-12-20T08:00:00Z", State: scheduleFailed, Error: "it changed."}
			}),
			says: "|It was to be published at 2026-12-20 09:00, and was not: it changed.|| Publish",
		},
	} {
		c.choose.Zone = "Europe/Paris"
		got := publishRows(c.check, !c.not, c.behind, strings.ToUpper, c.choose, publishNow)
		says := strings.Join([]string{got.Stop, got.Warn, got.Info, " " + got.OK}, "|")
		if !got.Ready {
			says += "!"
		}
		if outline(got.Rows.Rows, "") != c.want || says != c.says {
			t.Errorf("%s:\n%s%s\nwant\n%s%s", name, outline(got.Rows.Rows, ""), says, c.want, c.says)
		}
	}
	// It is past midnight there, so tomorrow is a day later.
	if got := publishRows(publishCheck{}, true, behindCount{}, strings.ToUpper, publishChoices{Window: plugin.Window{Zone: "Europe/Paris"}}, publishNow); got.At != "2026-12-23T09:00:00+01:00" {
		t.Errorf("proposes %s", got.At)
	}
	// The clocks go forward in the night, and it is nine by the new time.
	before := time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC)
	if got := publishRows(publishCheck{}, true, behindCount{}, strings.ToUpper, publishChoices{Window: plugin.Window{Zone: "Europe/Paris"}}, before); got.At != "2026-03-29T09:00:00+02:00" {
		t.Errorf("before the clocks change it proposes %s", got.At)
	}
}

func TestDraftPublish_ShowsTheAnswer(t *testing.T) {
	src, err := os.ReadFile("pages/draft_publish.glimmer.go")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(publishRows(publishCheck{}, true, behindCount{}, strings.ToUpper, publishChoices{}, publishNow))
	known := map[string]any{}
	_ = json.Unmarshal(raw, &known)
	for _, k := range []string{"error", "path", "draft"} {
		known[k] = true
	}
	known["at"] = true
	for _, m := range regexp.MustCompile(`"Column": "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		if _, there := known[m[1]]; !there {
			t.Errorf("the page wants %q, which is not answered", m[1])
		}
	}
}

func TestE2E_PublishRows(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, map[string]string{"home.md": page("Home", "Hello.")})
	g.draft(t, map[string]string{"home.md": page("Home", "Hello again.")})
	g.s.graph, _ = canPerformServer(t)
	for _, role := range []string{"wiki_publisher", "wiki_reader"} {
		var out publishPage
		if err := call(plugin.WithCallerToken(as(cam), role), g.s.draftPublishCheck, map[string]any{"draft": "sop", "rows": true}, &out); err != nil {
			t.Fatal(err)
		}
		if out.Ready != (role == "wiki_publisher") || out.Head == "" || out.OK != "Publish" {
			t.Errorf("%s: %+v", role, out)
		}
	}
}
