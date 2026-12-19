package sign

import (
	"errors"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestWhoMustSign is the rule, case by case: who must all sign, and the group
// of which any one will do.
func TestWhoMustSign(t *testing.T) {
	list := func(key string) string { return "---\ntitle: T\n" + key + "\n---\nbody\n" }
	const none, unreadable = "---\ntitle: T\n---\nbody\n", "---\ntitle: T\nsignatures: [a@x.test\n---\nbody\n"
	ab := list("signatures: [a@x.test, b@x.test]")
	cases := map[string]struct {
		published, draft string // "" is no page
		status           Status
		signers, anyOf   string
	}{
		"new page":             {"", ab, Required, "a@x.test b@x.test", ""},
		"new, nobody named":    {"", none, None, "", ""},
		"same signers":         {ab, ab + "more\n", Required, "a@x.test b@x.test", ""},
		"signer added":         {ab, list("signatures: [a@x.test, b@x.test, c@x.test]"), Required, "a@x.test b@x.test c@x.test", ""},
		"first signers":        {none, ab, Required, "a@x.test b@x.test", ""},
		"one of two removed":   {ab, list("signatures: [b@x.test]"), Required, "b@x.test", ""},
		"one of two replaced":  {ab, list("signatures: [b@x.test, c@x.test]"), Required, "b@x.test c@x.test", ""},
		"all replaced":         {ab, list("signatures: [c@x.test, d@x.test]"), Required, "c@x.test d@x.test", "a@x.test b@x.test"},
		"the only one, gone":   {list("signatures: a@x.test"), none, Required, "", "a@x.test"},
		"list gone":            {ab, none, Required, "", "a@x.test b@x.test"},
		"list emptied":         {ab, list("signatures: []"), Required, "", "a@x.test b@x.test"},
		"empty list on top":    {list("approvers: [a@x.test]"), list("signatures:\napprovers: [a@x.test]"), Required, "", "a@x.test"},
		"front matter gone":    {ab, "body\n", Required, "", "a@x.test b@x.test"},
		"page emptied":         {ab, " ", Required, "", "a@x.test b@x.test"},
		"delimiter broken":     {ab, strings.Replace(ab, "---\n", "-- -\n", 1), Unknown, "", ""},
		"deleted":              {ab, "", Required, "", "a@x.test b@x.test"},
		"deleted, nobody":      {none, "", None, "", ""},
		"deleted on both":      {"", "", None, "", ""},
		"order, case, spaces":  {ab, list("signatures: [' B@x.test ', A@X.test, b@x.test]"), Required, "a@x.test b@x.test", ""},
		"spelled as text":      {ab, list("signatures: B@x.test; a@x.test"), Required, "a@x.test b@x.test", ""},
		"under the alias":      {ab, list("approvers: [b@x.test, a@x.test]"), Required, "a@x.test b@x.test", ""},
		"alias, all replaced":  {list("approvers: [A@x.test]"), list("signatures: [c@x.test]"), Required, "c@x.test", "a@x.test"},
		"draft unreadable":     {ab, unreadable, Unknown, "", ""},
		"repaired":             {unreadable, list("signatures: [c@x.test]"), Required, "c@x.test", ""},
		"unreadable, dropped":  {unreadable, none, Unknown, "", ""},
		"unreadable, deleted":  {unreadable, "", Unknown, "", ""},
		"unreadable on both":   {unreadable, unreadable + "more\n", Unknown, "", ""},
		"never named anybody":  {"---\ntitle: [T\n---\nsignatures are nice\n", none, None, "", ""},
		"no such key, deleted": {"---\ntitle: [T\n---\nbody\n", "", None, "", ""},
		"no end, deleted":      {"---\ntitle: T\napprovers: [a@x.test]\n", "", Unknown, "", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pg := func(s string) Page { return Page{Bytes: []byte(s), Exists: s != ""} }
			got := WhoMustSign(pg(tc.published), pg(tc.draft))
			if got.Status != tc.status || strings.Join(got.Signers, " ") != tc.signers || strings.Join(got.AnyOf, " ") != tc.anyOf ||
				(got.Why != "") != (tc.status == Unknown) {
				t.Errorf("got %v %q any of %q (%s)", got.Status, got.Signers, got.AnyOf, got.Why)
			}
		})
	}
}

// TestWhoMustSignProperties checks the rule as it is stated against lists built
// at random and spelled at random: every signer the draft names is asked, and
// anyone lost means that a satisfied state holds a signature by one of the
// published signers. Spelling never matters.
func TestWhoMustSignProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	people := []string{"a@x.test", "b@x.test", "c@x.test", "d@x.test"}
	pick := func() []string {
		var out []string
		for _, p := range people {
			if rng.Intn(5) < 2 {
				out = append(out, p)
			}
		}
		return out
	}
	spell := func(who []string) Page {
		who = slices.Clone(who)
		rng.Shuffle(len(who), func(i, j int) { who[i], who[j] = who[j], who[i] })
		for i := range who {
			if rng.Intn(2) == 0 {
				who[i] = " " + strings.ToUpper(who[i])
			}
			who[i] = "'" + who[i] + "'"
		}
		key := []string{"signatures", "approvers"}[rng.Intn(2)]
		return Page{Bytes: []byte("---\n" + key + ": [" + strings.Join(who, ", ") + "]\n---\n"), Exists: true}
	}
	for range 2000 {
		p, d := pick(), pick()
		req := WhoMustSign(spell(p), spell(d))
		if again := WhoMustSign(spell(p), spell(d)); !reflect.DeepEqual(req, again) {
			t.Fatalf("P %v, D %v: the spelling changed %+v to %+v", p, d, req, again)
		}
		var events []Event
		signedBy := map[string]bool{}
		for i, who := range people {
			if rng.Intn(2) == 0 {
				events = append(events, sig(string(rune('a'+i)), who, i, "v1:now"))
				signedBy[who] = true
			}
		}
		all := !slices.ContainsFunc(d, func(s string) bool { return !signedBy[s] })
		lost := slices.ContainsFunc(p, func(s string) bool { return !slices.Contains(d, s) })
		one := slices.ContainsFunc(p, func(s string) bool { return signedBy[s] })
		if got, want := Derive(req, "v1:now", events).Satisfied, all && (!lost || one); got != want {
			t.Fatalf("P %v, D %v, signed by %v: satisfied %v, want %v (%+v)", p, d, signedBy, got, want, req)
		}
	}
}

// TestDeriveAnyOf proves the group of which one is enough: who is missing, who
// counts, and that it neither replaces nor is replaced by the ordinary list.
func TestDeriveAnyOf(t *testing.T) {
	const fp = "v1:now"
	group := Requirement{Status: Required, AnyOf: []string{"a@x.test", "b@x.test"}}
	both := Requirement{Status: Required, Signers: []string{"c@x.test"}, AnyOf: []string{"a@x.test", "b@x.test"}}
	a, b, c := sig("1", "A@x.test", 1, fp), sig("2", "b@x.test", 2, fp), sig("3", "c@x.test", 3, fp)
	for name, tc := range map[string]struct {
		req                        Requirement
		events                     []Event
		counting, missing, missAny string
	}{
		"nobody":              {group, nil, "", "", "a@x.test b@x.test"},
		"one":                 {group, []Event{b}, "b@x.test", "", ""},
		"two":                 {group, []Event{a, b}, "a@x.test b@x.test", "", ""},
		"an outsider":         {group, []Event{c}, "", "", "a@x.test b@x.test"},
		"withdrawn":           {group, []Event{a, wd("4", "a@x.test", 4, "1")}, "", "", "a@x.test b@x.test"},
		"one left":            {group, []Event{a, b, wd("4", "a@x.test", 4, "1")}, "b@x.test", "", ""},
		"of another page":     {group, []Event{sig("1", "a@x.test", 1, "v1:old")}, "", "", "a@x.test b@x.test"},
		"only the new signer": {both, []Event{c}, "c@x.test", "", "a@x.test b@x.test"},
		"only the old one":    {both, []Event{a}, "a@x.test", "c@x.test", ""},
		"one of each":         {both, []Event{b, c}, "b@x.test c@x.test", "", ""},
	} {
		st := Derive(tc.req, fp, tc.events)
		if strings.Join(emailsOf(st.Counting), " ") != tc.counting || strings.Join(st.Missing, " ") != tc.missing || strings.Join(st.MissingAnyOf, " ") != tc.missAny ||
			st.Satisfied != (tc.missing == "" && tc.missAny == "") {
			t.Errorf("%s: %+v", name, st)
		}
	}
}

// TestDeriveAnyOfProperties shuffles generated histories under requirements
// with a group and requires one answer, and that one more signature that counts
// never takes satisfaction away, nor anybody else's signature.
func TestDeriveAnyOfProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(13))
	people := []string{"a@x.test", "b@x.test", "c@x.test", "d@x.test"}
	turned := 0
	for i := range 3000 {
		r := Requirement{Status: Required}
		for _, p := range people {
			switch rng.Intn(3) {
			case 0:
				r.Signers = append(r.Signers, p)
			case 1:
				r.AnyOf = append(r.AnyOf, p)
			}
		}
		var evs []Event
		for n := rng.Intn(9); n > 0; n-- {
			e := sig(string(rune('a'+rng.Intn(5))), people[rng.Intn(4)], rng.Intn(3), []string{"v1:now", "v1:old"}[rng.Intn(2)])
			e.Seq = rng.Intn(4)
			if rng.Intn(4) == 0 {
				e.Kind = KindWithdrawn
			}
			evs = append(evs, e)
		}
		st := Derive(r, "v1:now", evs)
		rng.Shuffle(len(evs), func(a, b int) { evs[a], evs[b] = evs[b], evs[a] })
		if got := Derive(r, "v1:now", evs); !reflect.DeepEqual(got, st) {
			t.Fatalf("run %d: the order changed the answer\n%+v\n%+v", i, st, got)
		}
		who := people[rng.Intn(4)]
		more := sig("z", who, 9, "v1:now")
		more.Seq = 9
		next := Derive(r, "v1:now", append(slices.Clone(evs), more))
		if st.Satisfied && !next.Satisfied || len(next.Missing) > len(st.Missing) || len(next.MissingAnyOf) > len(st.MissingAnyOf) {
			t.Fatalf("run %d: a signature by %s took something away\nbefore %+v\nafter  %+v", i, who, st, next)
		}
		for _, e := range emailsOf(st.Counting) {
			if !slices.Contains(emailsOf(next.Counting), e) {
				t.Fatalf("run %d: a signature by %s ended %s's", i, who, e)
			}
		}
		if !st.Satisfied && next.Satisfied {
			turned++
		}
	}
	if turned < 50 {
		t.Fatalf("only %d signatures completed a page", turned)
	}
}

// TestDeletionFingerprint proves what a signature on a deletion covers, and that
// it never equals one on the page.
func TestDeletionFingerprint(t *testing.T) {
	files := map[string]string{"docs/a.png": "blob-a", "docs/b.png": "blob-b"}
	const page = "---\ntitle: T\nsigned:\n  - email: a@x.test\n---\n![x](a.png) ![y](gone.png)\n"
	at := func(path, page string, files map[string]string) string {
		return DeletionFingerprint(path, []byte(page), tree(files))
	}
	fp := at("docs/p.md", page, files)
	if !strings.HasPrefix(fp, "deletion-v1:") || len(fp) != len(DeletionPrefix)+64 || !IsDeletion(fp) || fp != at("docs/p.md", page, files) {
		t.Fatalf("fingerprint %q", fp)
	}
	for name, other := range map[string]string{
		"another path":          at("docs/q.md", page, files),
		"another text":          at("docs/p.md", page+"!", files),
		"another signed block":  at("docs/p.md", strings.Replace(page, "a@x", "b@x", 1), files),
		"another image":         at("docs/p.md", page, map[string]string{"docs/a.png": "blob-a2"}),
		"a lost image":          at("docs/p.md", page, nil),
		"an image that is back": at("docs/p.md", page, map[string]string{"docs/a.png": "blob-a", "docs/gone.png": "blob"}),
		"a line ending":         at("docs/p.md", strings.ReplaceAll(page, "\n", "\r\n"), files),
	} {
		if other == fp {
			t.Errorf("%s has the same fingerprint", name)
		}
	}
	if at("docs/p.md", page, map[string]string{"docs/a.png": "blob-a", "docs/b.png": "new"}) != fp {
		t.Error("an image the page does not show changed the fingerprint")
	}

	whole := strings.Replace(page, " ![y](gone.png)", "", 1)
	signed, removed := mustFP(t, "docs/p.md", whole, files), at("docs/p.md", whole, files)
	if IsDeletion(signed) || strings.TrimPrefix(signed, FingerprintPrefix) == strings.TrimPrefix(removed, DeletionPrefix) {
		t.Errorf("page %s, deletion %s", signed, removed)
	}
	group := Requirement{Status: Required, AnyOf: []string{"a@x.test"}}
	if Derive(group, removed, []Event{sig("1", "a@x.test", 1, signed)}).Satisfied || Derive(group, signed, []Event{sig("1", "a@x.test", 1, removed)}).Satisfied {
		t.Error("a signature on the one counts for the other")
	}
}

// TestParseRequirementIgnoresSigned proves the signers cannot be hidden in, or
// depend on, the one key no signature covers.
func TestParseRequirementIgnoresSigned(t *testing.T) {
	for name, page := range map[string]string{
		"a key only YAML sees": "---\napprovers: [a@x.test]\nsigned:\n  - email: a@x.test\n? signatures\n: [z@x.test]\n---\n",
		"the only list":        "---\ntitle: T\nsigned:\n  - email: a@x.test\n? signatures\n: [z@x.test]\n---\n",
		"an anchor":            "---\nsigned: &s [z@x.test]\nsignatures: *s\n---\n",
	} {
		if got := ParseRequirement([]byte(page)); got.Status != Unknown || got.Why == "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := ParseRequirement([]byte("---\nsigned:\n  - email: z@x.test\nsignatures: [a@x.test]\n---\n")); got.Status != Required || got.Signers[0] != "a@x.test" {
		t.Errorf("an ordinary page: %+v", got)
	}
}

// TestWriteSignedKeepsTheSigners proves a block that only reads well until the
// key is added is refused: published, its signers would be unreadable, and a
// second draft could then shed them.
func TestWriteSignedKeepsTheSigners(t *testing.T) {
	for name, page := range map[string]string{
		"two documents": "---\nsignatures: [a@x.test]\n--- 0\n---\nbody\n",
		"after the end": "---\nsignatures: [a@x.test]\n...\n- x\n---\nbody\n",
	} {
		if got := ParseRequirement([]byte(page)); got.Status != Required {
			t.Fatalf("%s: %+v", name, got)
		}
		if out, err := WriteSigned([]byte(page), []SignedEntry{{Email: "a@x.test"}}); err == nil && !ParseRequirement(out).same(ParseRequirement([]byte(page))) {
			t.Errorf("%s: written as %q", name, out)
		}
	}
	if _, err := WriteSigned([]byte("---\nsignatures: [a@x.test]\n--- 0\n---\n"), []SignedEntry{{}}); !errors.Is(err, ErrUnreadable) {
		t.Errorf("err = %v", err)
	}
}

// TestMinorCorrectionKeepsSigners proves a correction can neither delete a page
// nor change who signs it, nor carry a `signed:` block of the draft's own.
func TestMinorCorrectionKeepsSigners(t *testing.T) {
	const two, one = "signatures: [a@x.test, b@x.test]", "signatures: [a@x.test]"
	trunk := Page{pg("old\n", "title: T", two, signedBlock), true}
	base := Page{pg("old\n", "title: T", two), true}
	for name, tc := range map[string]struct {
		draft Page
		want  RefusalCode
	}{
		"deleted":         {Page{}, RefusedDeleted},
		"removed":         {Page{pg("new\n", "title: T", one, signedBlock), true}, RefusedSignersChanged},
		"replaced":        {Page{pg("new\n", "title: T", "signatures: [a@x.test, z@x.test]"), true}, RefusedSignersChanged},
		"all gone":        {Page{pg("new\n", "title: T"), true}, RefusedSignersChanged},
		"no front matter": {Page{[]byte("new\n"), true}, RefusedSignersChanged},
		"two blocks":      {Page{pg("new\n", "title: Mine", two, signedBlock, signedBlock), true}, RefusedSignedUnreadable},
		"hidden block":    {Page{pg("new\n", "title: Mine", two, `"sign\u0065d": [{email: z@x.test}]`), true}, RefusedSignedUnreadable},
	} {
		if got := codes(MinorCorrection(trunk, tc.draft, base)); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: %v, want %s", name, got, tc.want)
		}
	}
}
