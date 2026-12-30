package main

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/merge"
)

// The page sends back what it was answered: a choice is kept, and all of them are needed.
func TestClashRows(t *testing.T) {
	asked := []askedChoice{
		{Choice: merge.Choice{Path: "a.md", Kind: merge.Setting, Key: "owner", Draft: "Ada", Published: "Grace  \n Hopper"}},
		{Choice: merge.Choice{Path: "b.md", Kind: merge.File, PublishedVersion: "v1"}},
	}
	got := clashRows(clashAsk{Asked: asked}, strings.ToUpper)
	if got.Ready || got.Left != "2 of 2 still to choose" || len(got.Rows.Rows) != 2 {
		t.Fatalf("at first %+v", got)
	}
	for i, want := range []struct {
		about string
		sides [2]string
	}{
		{"The setting “owner” of “A.MD” was changed here and in the published page.", [2]string{"Ada", "Grace Hopper"}},
		{"“B.MD” is deleted in this draft and was changed in the published wiki.", [2]string{"Deleted", "As it is published"}},
	} {
		if r := got.Rows.Rows[i]; r.Label != want.about || r.Record["sides"] != want.sides || r.Record["after"] != (i > 0) {
			t.Errorf("%d: %+v, want %+v", i, r, want)
		}
	}
	for i, take := range []string{"Published", "This draft"} {
		raw, err := json.Marshal(clashAsk{Asked: asked, Choices: got.Choices, Of: got.Rows.Rows[i].Key, Take: take})
		if err != nil {
			t.Fatal(err)
		}
		var ask clashAsk
		if err := json.Unmarshal(raw, &ask); err != nil {
			t.Fatal(err)
		}
		got = clashRows(ask, strings.ToUpper)
	}
	if !got.Ready || got.Left != "" || got.Choices[0].Take != merge.Published || got.Choices[1].Take != merge.Draft {
		t.Errorf("at the end %+v", got)
	}
	if again := clashRows(clashAsk{Asked: asked, Choices: got.Choices, Of: "none", Take: "Published"}, strings.ToUpper); again.Choices[1].Take != merge.Draft {
		t.Errorf("a choice about nothing changed %+v", again.Choices)
	}
}

func TestClash_Told(t *testing.T) {
	long := strings.Repeat("é", maxBrief+1)
	for want, c := range map[string]merge.Choice{
		"The settings of P were changed here and in the published page.|Nothing|" + long[:2*maxBrief] + "…":                                 {Kind: merge.Setting, Published: long},
		"The same places of P were changed here and in the published page. The text is not one that can be suggested beside the other.|x|y": {Kind: merge.Text, Draft: "x", Published: "y"},
		"P was changed in this draft and is deleted in the published wiki.|As this draft has it|Deleted":                                    {Kind: merge.File, DraftVersion: "v"},
		"P was changed here and in the published wiki.|As this draft has it|As it is published":                                             {Kind: merge.File, DraftVersion: "v", PublishedVersion: "w"},
	} {
		about, sides := askedChoice{Choice: c}.told("P")
		if got := about + "|" + sides[0] + "|" + sides[1]; got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

func TestPeopleRows(t *testing.T) {
	people := []personOut{{ID: "1", Name: "Ada", Email: "ada@example.test"}, {ID: "2", Name: "No address"}, {ID: "3", Name: "Grace", Email: "grace@example.test"}}
	got := peopleRows(people, "Grace@example.test")
	if len(got.Rows.Rows) != 2 || !got.Listed || got.Note != "" || got.Rows.Rows[0].Selected || !got.Rows.Rows[1].Selected || got.Rows.Rows[1].Checked != nil || got.Rows.Rows[1].Record["email"] != "grace@example.test" {
		t.Errorf("%+v", got)
	}
	if got := peopleRows(nil, ""); got.Listed || got.Note != "Nobody matches." {
		t.Errorf("nobody: %+v", got)
	}
}
