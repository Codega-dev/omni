package sign

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

func TestParseRequirement(t *testing.T) {
	tests := []struct {
		name   string
		page   string
		status Status
		want   []string
	}{
		{"no front matter", "# Title\n\nbody\n", None, nil},
		{"empty page", "", None, nil},
		{"empty block", "---\n---\nbody", None, nil},
		{"no signers key", "---\ntitle: T\n---\nbody", None, nil},
		{"list", "---\nsignatures:\n  - Bob@Example.com\n  - alice@example.com\n---\n", Required, []string{"alice@example.com", "bob@example.com"}},
		{"list at column 0", "---\nsignatures:\n- b@example.com\n- a@example.com\n---\n", Required, []string{"a@example.com", "b@example.com"}},
		{"flow list", "---\nsignatures: [b@example.com, a@example.com]\n---\n", Required, []string{"a@example.com", "b@example.com"}},
		{"alias", "---\napprovers:\n  - a@example.com\n---\n", Required, []string{"a@example.com"}},
		{"signatures wins over alias", "---\napprovers: [b@example.com]\nsignatures: [a@example.com]\n---\n", Required, []string{"a@example.com"}},
		{"empty signatures hides alias", "---\nsignatures:\napprovers: [b@example.com]\n---\n", None, nil},
		{"single string", "---\nsignatures: a@example.com\n---\n", Required, []string{"a@example.com"}},
		{"separated string", "---\nsignatures: \"a@example.com, B@example.com;c@example.com\td@example.com\"\n---\n", Required, []string{"a@example.com", "b@example.com", "c@example.com", "d@example.com"}},
		{"block scalar", "---\nsignatures: |\n  a@example.com\n  b@example.com\n---\n", Required, []string{"a@example.com", "b@example.com"}},
		{"duplicates and blanks", "---\nsignatures: [A@example.com, a@example.com, '  ', '', ~]\n---\n", Required, []string{"a@example.com"}},
		{"only blanks", "---\nsignatures: ['', ' ']\n---\n", None, nil},
		{"null", "---\nsignatures: null\n---\n", None, nil},
		{"empty list", "---\nsignatures: []\n---\n", None, nil},
		{"crlf", "---\r\nsignatures:\r\n  - a@example.com\r\n---\r\nbody", Required, []string{"a@example.com"}},
		{"bom", "\xef\xbb\xbf---\nsignatures: [a@example.com]\n---\n", Required, []string{"a@example.com"}},
		{"closing without newline", "---\nsignatures: [a@example.com]\n---", Required, []string{"a@example.com"}},
		{"alias value", "---\nbase: &s [a@example.com]\nsignatures: *s\n---\n", Required, []string{"a@example.com"}},

		{"invalid yaml", "---\nsignatures: [a@example.com\n---\n", Unknown, nil},
		{"tab indent", "---\nsignatures:\n\t- a@example.com\n---\n", Unknown, nil},
		{"not a mapping", "---\n- a\n- b\n---\n", Unknown, nil},
		{"prose block", "---\njust words\n---\n", Unknown, nil},
		{"signers twice", "---\nsignatures: [a@example.com]\nsignatures: [b@example.com]\n---\n", Unknown, nil},
		{"alias twice", "---\napprovers: [a@example.com]\napprovers: [b@example.com]\n---\n", Unknown, nil},
		{"number entry", "---\nsignatures: [1, a@example.com]\n---\n", Unknown, nil},
		{"mapping value", "---\nsignatures:\n  a: b\n---\n", Unknown, nil},
		{"number value", "---\nsignatures: 7\n---\n", Unknown, nil},
		{"nested list", "---\nsignatures: [[a@example.com]]\n---\n", Unknown, nil},
		{"unclosed naming signers", "---\ntitle: T\nsignatures: [a@example.com]\n\nbody\n", Unknown, nil},
		{"unclosed alias", "---\napprovers:\n- a@example.com\n", Unknown, nil},
		{"unclosed not naming signers", "---\n\nA page that starts with a rule.\n", None, nil},
		{"mention in body is not a key", "---\ntitle: T\n---\nsignatures: [a@example.com]\n", None, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseRequirement([]byte(tc.page))
			if got.Status != tc.status {
				t.Fatalf("status = %v (%s), want %v", got.Status, got.Why, tc.status)
			}
			if !reflect.DeepEqual(got.Signers, tc.want) {
				t.Fatalf("signers = %q, want %q", got.Signers, tc.want)
			}
			if (got.Status == Unknown) != (got.Why != "") {
				t.Fatalf("reason %q does not match status %v", got.Why, got.Status)
			}
			if got.Blocks() != (tc.status != None) {
				t.Fatalf("Blocks() = %v for %v", got.Blocks(), tc.status)
			}
		})
	}
}

func TestRequirementZeroValueBlocks(t *testing.T) {
	var r Requirement
	if r.Status != Unknown || !r.Blocks() {
		t.Fatalf("zero Requirement must be Unknown and blocking, got %v", r.Status)
	}
	st := Derive(r, "v1:x", nil)
	if st.Satisfied {
		t.Fatal("an unknown requirement must not be satisfied")
	}
}

func TestStatusString(t *testing.T) {
	for s, want := range map[Status]string{Unknown: "unknown", None: "none", Required: "required"} {
		if s.String() != want {
			t.Errorf("%d = %q, want %q", s, s.String(), want)
		}
	}
}

func eolVariants(page string) map[string]string {
	crlf := strings.ReplaceAll(page, "\n", "\r\n")
	return map[string]string{"lf": page, "crlf": crlf, "bom": "\xef\xbb\xbf" + page, "bom crlf": "\xef\xbb\xbf" + crlf}
}

func TestParseRequirementDelimiterNearMisses(t *testing.T) {
	const keys = "signatures: [a@x.test]\n"
	unknown := map[string]string{
		"trailing space on opening": "--- \ntitle: T\n" + keys + "---\nbody\n",
		"trailing tab on closing":   "---\ntitle: T\n" + keys + "---\t\nbody\n",
		"trailing space on closing": "---\n" + keys + "--- \nbody\n",
		"extra dash on opening":     "----\n" + keys + "---\nbody\n",
		"extra dash on closing":     "---\n" + keys + "----\nbody\n",
		"blank line before opening": "\n---\n" + keys + "---\nbody\n",
		"blank lines and spaces":    " \n\n---\ntitle: T\n" + keys + "---\n",
		"indented opening":          "  ---\n" + keys + "---\n",
		"approvers alias":           "---\napprovers:\n  - a@x.test\n--- \nbody\n",
		"quoted key":                "--- \n\"signatures\": [a@x.test]\n---\n",
		"single quoted key":         "---\n'approvers': [a@x.test]\n----\n",
		"no closing":                "---\n" + keys + "body\n",
		"near-miss closing, empty":  "---\nsignatures:\n--- \nbody\n",
	}
	none := map[string]string{
		"prose, no opening":             "# Title\n\nsignatures: [a@x.test]\n",
		"mention after thematic break":  "Intro text.\n\n---\n\nsignatures: [a@x.test]\n",
		"mention after near-miss pair":  "--- \nintro\n----\nsignatures: [a@x.test]\n",
		"opening is not dashes":         "-- x\nsignatures: [a@x.test]\n---\n",
		"text before the rule":          "intro\n---\nsignatures: [a@x.test]\n---\n",
		"indented key in a rule block":  "--- \ntitle: T\n  signatures: [a@x.test]\n---\n",
		"two dashes":                    "--\nsignatures: [a@x.test]\n--\n",
		"valid block, empty signatures": "---\nsignatures:\n---\nbody\n",
		"valid block, mention in body":  "---\ntitle: T\n---\nsignatures: [a@x.test]\n--- \n",
		"only blank lines":              "\n\n  \n",
	}
	for name, page := range unknown {
		for v, p := range eolVariants(page) {
			if got := ParseRequirement([]byte(p)); got.Status != Unknown || got.Why == "" {
				t.Errorf("%s/%s: status %v (%q), want Unknown with a reason", name, v, got.Status, got.Why)
			}
		}
	}
	for name, page := range none {
		for v, p := range eolVariants(page) {
			if got := ParseRequirement([]byte(p)); got.Status != None {
				t.Errorf("%s/%s: status %v (%q), want None", name, v, got.Status, got.Why)
			}
		}
	}
}

// TestDamagedDelimitersNeverNone damages only the delimiter lines of a valid
// page that requires signers; the answer may be Required or Unknown, never None.
func TestDamagedDelimitersNeverNone(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	suffixes := []string{"", " ", "\t", "  \t", "-", "--", " -"}
	prefixes := []string{"", " ", "\n", "\n\n", "  \n", "\t"}
	checked := 0
	for i := 0; i < 3000; i++ {
		g := genBlock(rng)
		g.before = "signatures: [a@x.test]\n" + g.before
		if rng.Intn(2) == 0 {
			g.before = strings.Replace(g.before, "signatures:", "\"approvers\":", 1)
		}
		g.before = withEOL(g.before, g.eol)
		g.oldSigned = ""
		if ParseRequirement([]byte(g.page(""))).Status != Required {
			continue // the generator's other lines can hide the key
		}
		checked++
		damage := func(line string) string {
			body := strings.TrimRight(line, "\r\n")
			return body + suffixes[rng.Intn(len(suffixes))] + line[len(body):]
		}
		g.open = damage(g.open)
		if g.closing != "---" {
			g.closing = damage(g.closing)
		}
		g.bom += prefixes[rng.Intn(len(prefixes))]
		if got := ParseRequirement([]byte(g.page(""))); got.Status == None {
			t.Fatalf("damaged delimiters read as None: %q", g.page(""))
		}
	}
	if checked < 1000 {
		t.Fatalf("only %d pages checked", checked)
	}
}
