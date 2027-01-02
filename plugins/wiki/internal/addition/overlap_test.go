package addition

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func page(path, body string) Page { return Page{Path: path, Title: path, Body: body} }

func TestExisting(t *testing.T) {
	for name, tc := range map[string]struct {
		text, page string
		want       Relation // "" for no hit
	}{
		"reworded":                {"Urgent requests get an answer from the front desk within four business hours.", "# Desk\n\nThe front desk answers urgent requests within four business hours.\n", Similar},
		"the very sentence":       {"The front desk answers urgent requests within four business hours.", "The front desk answers urgent requests within four business hours.\n", Similar},
		"another subject":         {"The front desk answers urgent requests within four business hours.", "The reading room is open on Sundays in winter.\n", ""},
		"too short to tell":       {"Ask the desk.", "Ask the desk for help.\n", ""},
		"another figure":          {"Urgent requests get a first answer within 4 hours.", "Urgent requests get a first answer within 8 hours.", Conflict},
		"a figure with a unit":    {"The catalogue upload requires 25 Mbps of bandwidth.", "The catalogue upload requires 10 Mbps of bandwidth.", Conflict},
		"a negation more":         {"Members can export loan records as CSV files.", "Members cannot export loan records as CSV files.", Conflict},
		"a negation less":         {"Late renewal is not supported on this card today.", "Late renewal is supported on this card today.", Conflict},
		"below the bar of repeat": {"Backups are retained for 90 days in the north branch.", "Backups are retained for 30 days in the south branch.", Conflict},
	} {
		t.Run(name, func(t *testing.T) {
			hits := Existing(tc.text, []Page{page("a.md", tc.page)})
			if tc.want == "" {
				if len(hits) > 0 {
					t.Fatalf("hits = %+v, want none", hits)
				}
				return
			}
			if len(hits) != 1 || hits[0].Relation != tc.want || !strings.Contains(tc.page, hits[0].Existing) {
				t.Fatalf("hits = %+v, want one %s that quotes the page", hits, tc.want)
			}
		})
	}
}

func TestRelationIsNoConflict(t *testing.T) {
	for name, tc := range map[string]struct{ a, b string }{
		"a figure in words":     {"Urgent requests get an answer within 4 hours.", "Urgent requests get an answer within four hours."},
		"a plus sign":           {"The scanner needs 10 Mbps upload.", "The scanner needs 10+ Mbps upload."},
		"a thousands separator": {"The plan includes 1500 loans.", "The plan includes 1,500 loans."},
		"a unit joined on":      {"The workstation needs 16 GB of RAM.", "The workstation needs 16GB of RAM."},
		"one figure more":       {"The museum charges $12 per visit.", "Under the 2024 agreement the museum charges $12 per visit."},
		"both negated":          {"Exports are not supported here.", "Exports aren't supported here, and never were."},
		"list numbers":          {"1. Click the Save button to keep your changes.", "3. Click the Save button to keep your edits."},
		"numbered headings":     {"## 14. Reading room opening hours overview.", "## 15. Reading room opening hours overview."},
		"bold step numbers":     {"**2. Scan** the card with the default profile.", "**3. Scan** the card with the default profile."},
		"digits in addresses":   {"See the [floor plan for groups](https://example.com/d/17oZ9) for details.", "See the [floor plan for groups](https://example.com/d/1o38z) for details."},
		"digits in image names": {"Scroll down to the booking section ![guide](images/guide_1.png) first.", "Scroll down to the booking section ![guide](images/guide_2.png) first."},
		"other lines of a spec": {"The kiosk requires 4 GB of RAM.", "The kiosk requires 10 Mbps of bandwidth."},
		"a no in another place": {"Uploads need 10 Mbps upstream at each site.", "Uploads need 10 Mbps upstream at each site, no VPN required."},
	} {
		if got := relation(wordsOf(tc.a), wordsOf(tc.b)); got != Similar {
			t.Errorf("%s: %s, want similar", name, got)
		}
	}
}

func TestShare(t *testing.T) {
	short, long := wordsOf("The museum charges $12 per visit"), wordsOf("Under the agreement the museum charges $12 per visit for every member.")
	if share(short, long) != 1 || share(long, short) >= 1 || share(words{}, long) != 0 {
		t.Errorf("share = %v, %v, %v; want 1, less than 1, 0", share(short, long), share(long, short), share(words{}, long))
	}
	for text, want := range map[string]string{"10+ days": "10", "Written in C++ mostly": "c++", "It is not so": "not", "10 days at least": "10"} {
		if !wordsOf(text)[want] {
			t.Errorf("the words of %q lack %q", text, want)
		}
	}
	if wordsOf("1. Set the limit to 25 days.")["1"] {
		t.Error("a list number counts as a word")
	}
}

const kiosk = "### Kiosk\n- Operating system: any.\n- RAM: 4GB\n- Bandwidth: Recommended: 10+ Mbps upload and download speeds.\n\n### Something Else\n- Unrelated content here.\n"

func TestNearby(t *testing.T) {
	const text = "The Kiosk requires a minimum of 10 Mbps upload bandwidth."
	got := func(body, anchor string) string {
		s, _ := nearby(body, strings.Index(body, anchor), anchor, text)
		return s
	}
	if s := got(kiosk, "- RAM: 4GB"); !strings.Contains(s, "Mbps") {
		t.Errorf("the next line was not found: %q", s)
	}
	if s := got(kiosk, "- Unrelated content here."); s != "" {
		t.Errorf("found %q in another section", s)
	}
	if s := got("## Limits\n"+text+"\n", text); s != "" {
		t.Errorf("the anchor itself was found")
	}
}

func TestAddHitKeepsTheGraver(t *testing.T) {
	hit := func(path string, r Relation) Hit { return Hit{Path: path, Relation: r} }
	for _, tc := range []struct{ a, b, want Relation }{{Similar, Same, Same}, {Same, Conflict, Conflict}, {Conflict, Same, Conflict}} {
		if got := addHit([]Hit{hit("a", tc.a)}, hit("a", tc.b)); len(got) != 1 || got[0].Relation != tc.want {
			t.Errorf("%s then %s: %+v", tc.a, tc.b, got)
		}
	}
	if got := addHit([]Hit{hit("a", Similar)}, hit("b", Similar)); len(got) != 2 {
		t.Errorf("two pages: %+v", got)
	}
}

func TestSentences(t *testing.T) {
	got := Sentences("# A heading. Whole\n\nOne, e.g. this. Two! And v. 2 of it.\n- an item. Whole\n1. a step. Whole\n| a. B |\n")
	want := []string{"# A heading. Whole", "One, e.g. this.", "Two!", "And v. 2 of it.", "- an item. Whole", "1. a step. Whole", "| a. B |"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestTerms(t *testing.T) {
	got := Terms("Loan tickets move the review earlier; Zoe is auto-assigned and invites the PM/devs to a CSE training")
	for _, want := range []string{"Zoe", "CSE", "PM", "Loan"} {
		if !slices.Contains(got, want) {
			t.Errorf("%v lacks %q", got, want)
		}
	}
	got = Terms("The AP/CP link. The AP/CP link again. Then Alpha Beta Gamma Delta Epsilon Zeta Eta Theta Iota")
	if len(got) != maxTerms || slices.Contains(got, "The") || got[0] != "Epsilon" {
		t.Errorf("%v: want %d, the longest first", got, maxTerms)
	}
	pages := []Page{page("a.md", "tricky words"), page("b.md", "Ask Rick."), page("c.md", "Rick and the PM")}
	if got := WithTerms(pages, []string{"rick", "pm"}, 5); len(got) != 2 || got[0].Path != "c.md" || got[1].Path != "b.md" {
		t.Errorf("WithTerms = %+v, want c.md, then b.md", got)
	}
	if !Word("*rick*").MatchString("tricky") {
		t.Error("a * does not find part of a word")
	}
}
