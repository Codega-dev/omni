package sign

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

var entryA = SignedEntry{Email: "a@x.test", Name: "Alice A", Title: "Lead", SignedAt: "2030-01-01T12:00:00Z", Meaning: "approved", Fingerprint: "v1:aa"}
var entryB = SignedEntry{Email: "b@x.test", Name: `Bob "B": #1`, Title: "Dir: x", SignedAt: "2030-01-02T12:00:00Z"}

func TestStrip(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"no front matter", "body\nsigned:\n  x\n", "body\nsigned:\n  x\n"},
		{"no key", "---\ntitle: T\n---\nb", "---\ntitle: T\n---\nb"},
		{"last key", "---\ntitle: T\nsigned:\n  - email: a\n---\nb", "---\ntitle: T\n---\nb"},
		{"first key", "---\nsigned:\n  - email: a\ntitle: T\n---\nb", "---\ntitle: T\n---\nb"},
		{"middle", "---\na: 1\nsigned:\n  - email: a\nb: 2\n---\n", "---\na: 1\nb: 2\n---\n"},
		{"only key", "---\nsigned:\n  - email: a\n---\nb", "---\n---\nb"},
		{"column 0 items", "---\na: 1\nsigned:\n- email: a\n  name: n\nb: 2\n---\n", "---\na: 1\nb: 2\n---\n"},
		{"inline value", "---\nsigned: []\nb: 2\n---\n", "---\nb: 2\n---\n"},
		{"comments after stay", "---\nsigned:\n  - email: a\n    # inner comment\n# about b\nb: 2\n---\n", "---\n# about b\nb: 2\n---\n"},
		{"blank line after stays", "---\nsigned:\n  - email: a\n\nb: 2\n---\n", "---\n\nb: 2\n---\n"},
		{"comment before stays", "---\n# who signed\nsigned:\n  - email: a\n---\n", "---\n# who signed\n---\n"},
		{"crlf", "---\r\ntitle: T\r\nsigned:\r\n  - email: a\r\n---\r\nb", "---\r\ntitle: T\r\n---\r\nb"},
		{"no final newline", "---\nsigned:\n  - email: a\n---", "---\n---"},
		{"quoted key", "---\n\"signed\":\n  - email: a\nb: 1\n---\n", "---\nb: 1\n---\n"},
		{"body signed untouched", "---\na: 1\n---\nsigned:\n  - x\n", "---\na: 1\n---\nsigned:\n  - x\n"},
		{"similar key", "---\nsigned_by: x\nsignedx: y\n---\n", "---\nsigned_by: x\nsignedx: y\n---\n"},
		{"bom", "\xef\xbb\xbf---\nsigned: []\na: 1\n---\n", "\xef\xbb\xbf---\na: 1\n---\n"},
		{"duplicates both go", "---\nsigned: []\na: 1\nsigned:\n  - email: z\n---\n", "---\na: 1\n---\n"},
		{"invalid yaml still strips", "---\nsigned:\n  - [email\na: : :\n---\n", "---\na: : :\n---\n"},
		{"unclosed front matter", "---\nsigned: []\nbody", "---\nsigned: []\nbody"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(Strip([]byte(tc.in)))
			if got != tc.want {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
			if again := string(Strip([]byte(got))); again != got {
				t.Fatalf("not idempotent: %q", again)
			}
		})
	}
}

func TestReadSigned(t *testing.T) {
	legacy := "---\ntitle: T\nsigned:\n  - email: Old@x.test\n    name: Old Name\n    title: Chair\n    signed_at: 2020-02-02T10:00:00Z\n---\n"
	got, err := ReadSigned([]byte(legacy))
	if err != nil || len(got) != 1 {
		t.Fatalf("legacy: %v %v", got, err)
	}
	want := SignedEntry{Email: "Old@x.test", Name: "Old Name", Title: "Chair", SignedAt: "2020-02-02T10:00:00Z"}
	if got[0] != want || !got[0].Legacy() {
		t.Fatalf("legacy entry = %+v", got[0])
	}

	crlf := strings.ReplaceAll("---\nsigned:\n- email: a@x.test\n  fingerprint: v1:ff\n  meaning: approved\n  extra: ignored\n---\n", "\n", "\r\n")
	got, err = ReadSigned([]byte(crlf))
	if err != nil || len(got) != 1 || got[0].Fingerprint != "v1:ff" || got[0].Meaning != "approved" || got[0].Legacy() {
		t.Fatalf("crlf: %+v %v", got, err)
	}

	for name, page := range map[string]string{
		"no block": "text", "no key": "---\na: 1\n---\n", "empty": "---\nsigned: []\n---\n", "null": "---\nsigned:\n---\n",
	} {
		if got, err := ReadSigned([]byte(page)); err != nil || len(got) != 0 {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	if _, err := ReadSigned([]byte("---\nsigned: nope\n---\n")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("scalar value: %v", err)
	}
	if _, err := ReadSigned([]byte("---\nsigned:\n  - just text\n---\n")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("list of text: %v", err)
	}
	if _, err := ReadSigned([]byte("---\nsigned: []\nsigned: []\n---\n")); !errors.Is(err, ErrDuplicateSigned) {
		t.Errorf("duplicate: %v", err)
	}
}

func TestWriteSigned(t *testing.T) {
	entries := []SignedEntry{entryA, entryB}
	block := "signed:\n" +
		"  - email: \"a@x.test\"\n    name: \"Alice A\"\n    title: \"Lead\"\n    signed_at: \"2030-01-01T12:00:00Z\"\n    meaning: \"approved\"\n    fingerprint: \"v1:aa\"\n" +
		"  - email: \"b@x.test\"\n    name: \"Bob \\\"B\\\": #1\"\n    title: \"Dir: x\"\n    signed_at: \"2030-01-02T12:00:00Z\"\n"
	tests := []struct{ name, in, want string }{
		{"added at end", "---\ntitle: T\n---\nbody", "---\ntitle: T\n" + block + "---\nbody"},
		{"replaces in place", "---\na: 1\nsigned:\n  - email: old\nb: 2\n---\nbody", "---\na: 1\n" + block + "b: 2\n---\nbody"},
		{"keeps comments and blanks", "---\n# top\na: 1 # c\n\nsigned:\n  - email: old\n\n# about b\nb: 2\n\n---\nbody", "---\n# top\na: 1 # c\n\n" + block + "\n# about b\nb: 2\n\n---\nbody"},
		{"no final newline", "---\ntitle: T\n---", "---\ntitle: T\n" + block + "---"},
		{"crlf", "---\r\ntitle: T\r\n---\r\nbody\r\n", "---\r\ntitle: T\r\n" + strings.ReplaceAll(block, "\n", "\r\n") + "---\r\nbody\r\n"},
		{"empty block", "---\n---\nbody", "---\n" + block + "---\nbody"},
		{"bom", "\xef\xbb\xbf---\na: 1\n---\n", "\xef\xbb\xbf---\na: 1\n" + block + "---\n"},
		{"body untouched", "---\na: 1\n---\n\n\n# H\n\nsigned:\n  x\n", "---\na: 1\n" + block + "---\n\n\n# H\n\nsigned:\n  x\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := WriteSigned([]byte(tc.in), entries)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
			back, err := ReadSigned(got)
			if err != nil || !reflect.DeepEqual(back, entries) {
				t.Fatalf("read back %+v, %v", back, err)
			}
			again, _ := WriteSigned(got, entries)
			if string(again) != string(got) {
				t.Fatal("not idempotent")
			}
			if string(Strip(got)) != string(Strip([]byte(tc.in))) {
				t.Fatal("Strip differs after write")
			}
			if fp1, fp2 := mustFP(t, "p.md", tc.in, nil), mustFP(t, "p.md", string(got), nil); fp1 != fp2 {
				t.Fatal("fingerprint changed")
			}
		})
	}
}

func TestWriteSignedRefusals(t *testing.T) {
	if _, err := WriteSigned([]byte("body only"), []SignedEntry{entryA}); !errors.Is(err, ErrNoFrontMatter) {
		t.Errorf("no front matter: %v", err)
	}
	if _, err := WriteSigned([]byte("---\na: 1\nbody"), []SignedEntry{entryA}); !errors.Is(err, ErrNoFrontMatter) {
		t.Errorf("unclosed: %v", err)
	}
	for name, page := range map[string]string{
		"invalid yaml": "---\na: [1\n---\n", "list": "---\n- a\n---\n", "flow mapping": "---\n{a: 1}\n---\n", "scalar": "---\nwords\n---\n",
	} {
		if _, err := WriteSigned([]byte(page), []SignedEntry{entryA}); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := WriteSigned([]byte("---\nsigned: []\nsigned: []\n---\n"), []SignedEntry{entryA}); !errors.Is(err, ErrDuplicateSigned) {
		t.Errorf("duplicate: %v", err)
	}
	// Nothing to write, nothing to refuse.
	in := []byte("plain body")
	if out, err := WriteSigned(in, nil); err != nil || string(out) != string(in) {
		t.Errorf("empty write on a plain page: %q %v", out, err)
	}
	// A broken old signed value can be replaced.
	out, err := WriteSigned([]byte("---\nsigned:\n  - [broken\na: 1\n---\n"), []SignedEntry{entryA})
	if err != nil || !strings.Contains(string(out), "a@x.test") {
		t.Errorf("replace broken signed: %q %v", out, err)
	}
}

func TestWriteSignedEmptyRemovesKey(t *testing.T) {
	in := "---\na: 1\nsigned:\n  - email: x\nb: 2\n---\nbody"
	got, err := WriteSigned([]byte(in), nil)
	if err != nil || string(got) != "---\na: 1\nb: 2\n---\nbody" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestQuoteYAMLRoundTrips(t *testing.T) {
	for _, s := range []string{"", "plain", "a: b", "#c", "- x", "'q'", `"dq"`, "back\\slash", "line\nbreak", "tab\t", "cr\r", "nul\x00", "bell\x07",
		"unicode é 日本 \u2028 \u0085 \ufeff", "bad\xffutf8", "yes", "123", "null", "2030-01-01T00:00:00Z", " lead and trail "} {
		e := SignedEntry{Email: s, Name: s, Title: s, SignedAt: s}
		page, err := WriteSigned([]byte("---\n---\n"), []SignedEntry{e})
		if err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		back, err := ReadSigned(page)
		if err != nil || len(back) != 1 {
			t.Fatalf("%q: %v %v", s, back, err)
		}
		want := strings.ToValidUTF8(s, "\uFFFD")
		if back[0].Email != want || back[0].Name != want || back[0].SignedAt != want {
			t.Fatalf("%q came back as %q", s, back[0].Email)
		}
	}
}

func TestDiffSigned(t *testing.T) {
	base := "---\ntitle: T\nsigned:\n  - email: a@x.test\n    name: A\n---\nbody\n"
	tests := []struct {
		name        string
		base, saved string
		want        SignedChange
	}{
		{"untouched, body edited", base, strings.Replace(base, "body", "other", 1), SignedSame},
		{"untouched, other key edited", base, strings.Replace(base, "title: T", "title: U", 1), SignedSame},
		{"both none", "---\na: 1\n---\n", "---\na: 2\n---\n", SignedSame},
		{"neither has front matter", "x", "y", SignedSame},
		{"added", "---\na: 1\n---\n", "---\na: 1\nsigned:\n  - email: a\n---\n", SignedAdded},
		{"added to page with no block", "x", "---\nsigned: []\n---\nx", SignedAdded},
		{"removed", base, "---\ntitle: T\n---\nbody\n", SignedRemoved},
		{"removed by dropping the block", base, "body\n", SignedRemoved},
		{"entry edited", base, strings.Replace(base, "name: A", "name: B", 1), SignedChanged},
		{"entry added", base, base[:len(base)-len("---\nbody\n")] + "  - email: b@x.test\n---\nbody\n", SignedChanged},
		{"reindented", base, strings.Replace(base, "  - email: a@x.test\n    name: A\n", "- email: a@x.test\n  name: A\n", 1), SignedReformatted},
		{"quoted", base, strings.Replace(base, "name: A", `name: "A"`, 1), SignedReformatted},
		{"comment inside", base, strings.Replace(base, "    name: A\n", "    name: A # ok\n", 1), SignedReformatted},
		{"crlf", base, strings.ReplaceAll(base, "\n", "\r\n"), SignedReformatted},
		{"emptied", base, "---\ntitle: T\nsigned: []\n---\nbody\n", SignedChanged},
		{"moved is not a change", "---\nsigned: []\na: 1\n---\n", "---\na: 1\nsigned: []\n---\n", SignedSame},
		{"broken saved value", base, "---\ntitle: T\nsigned:\n  - [broken\n---\nbody\n", SignedChanged},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DiffSigned([]byte(tc.base), []byte(tc.saved))
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if got.Tampered() != (tc.want != SignedSame) {
				t.Fatal("Tampered disagrees")
			}
		})
	}
	names := map[SignedChange]string{SignedSame: "same", SignedAdded: "added", SignedRemoved: "removed", SignedChanged: "changed", SignedReformatted: "reformatted"}
	for c, n := range names {
		if c.String() != n {
			t.Errorf("%d = %q", c, c.String())
		}
	}
}

// TestKeepSigned proves the key is put back as the other page has it, in the
// page's own line endings and touching nothing else, and that a page hiding the
// key from a line reader is refused instead of passed on.
func TestKeepSigned(t *testing.T) {
	const key = "signed:\n  - email: ana@example.com\n    name: Ana # by hand\n"
	from := "---\ntitle: A\n" + key + "---\nOld.\n"
	for name, tc := range map[string]struct{ page, from, want string }{
		"put back":  {"---\nsigned: []\ntitle: B\n---\nNew.\n", from, "---\n" + key + "title: B\n---\nNew.\n"},
		"added":     {"---\r\ntitle: B\r\n---\r\nNew.\r\n", from, "---\r\ntitle: B\r\n" + strings.ReplaceAll(key, "\n", "\r\n") + "---\r\nNew.\r\n"},
		"taken out": {from, "", "---\ntitle: A\n---\nOld.\n"},
		"the same":  {from, from, from},
	} {
		got, err := KeepSigned([]byte(tc.page), []byte(tc.from))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	hidden := "---\ntitle: B\n\"sign\\u0065d\":\n  - email: ana@example.com\n---\nNew.\n"
	if _, err := KeepSigned([]byte(hidden), nil); !errors.Is(err, ErrUnreadable) {
		t.Errorf("a hidden key: %v", err)
	}
	if got := DiffSigned(nil, []byte(hidden)); got != SignedAdded {
		t.Errorf("a hidden key is %s", got)
	}
}
