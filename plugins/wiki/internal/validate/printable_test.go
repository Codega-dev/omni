package validate

import (
	"strings"
	"testing"
)

// box is the character these tests write when a page holds something no
// bundled font can draw: it prints as an empty box.
const box = "\u2714"

// harbourPage is one page of the invented harbour ferry wiki and the findings
// the view reports for it. The page's source starts with two lines of front
// matter and a blank one, so a body written on its first line prints at line 4
// of the file.
func harbourPage(t *testing.T, body string) []Finding {
	t.Helper()
	s := snap(t, map[string]string{"harbour-ferry.md": page("Harbour Ferry", body)})
	return plain(s).Findings("harbour-ferry.md")
}

// oneUnprintable is the one unprintable_character warning of fs: the rule
// warns once per character per page, and never with an error's severity.
func oneUnprintable(t *testing.T, fs []Finding) Finding {
	t.Helper()
	var got []Finding
	for _, f := range fs {
		if f.Code == CodeUnprintableCharacter {
			got = append(got, f)
		}
		if f.Severity == SeverityError {
			t.Errorf("a finding is an error: %+v", f)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%d unprintable_character findings, want 1: %+v", len(got), fs)
	}
	return got[0]
}

// noneUnprintable proves a page draws every character it holds: no warning of
// the rule, and no error either.
func noneUnprintable(t *testing.T, fs []Finding) {
	t.Helper()
	for _, f := range fs {
		if f.Code == CodeUnprintableCharacter {
			t.Errorf("warning for a character a font draws: %+v", f)
		}
		if f.Severity == SeverityError {
			t.Errorf("a finding is an error: %+v", f)
		}
	}
}

// TestUnprintableCharacter proves a character no bundled font can draw is
// warned about once per page, at its first place, and that code is left out:
// a box in prose, in a heading or in a table cell warns, a box in code does
// not, Greek letters and arrows do not warn, and the warning is never an
// error.
func TestUnprintableCharacter(t *testing.T) {
	// A box in the text of a page.
	f := oneUnprintable(t, harbourPage(t, "The "+box+" ferry sails from the north pier.\n"))
	if f.Severity != SeverityWarning {
		t.Errorf("severity %q, want %q", f.Severity, SeverityWarning)
	}
	if f.Line != 4 || f.Column != 5 {
		t.Errorf("line %d column %d, want 4 and 5", f.Line, f.Column)
	}
	if f.Anchor.Kind != AnchorText || f.Anchor.Key != "U+2714" {
		t.Errorf("anchor %+v, want the character it names", f.Anchor)
	}
	if !strings.Contains(f.Message, "U+2714") || !strings.Contains(f.Message, "empty box") {
		t.Errorf("message %q does not name the character and what it prints as", f.Message)
	}
	if len(f.Fixes) != 0 {
		t.Errorf("the rule offers no replacement: %+v", f.Fixes)
	}

	// A box in a heading.
	f = oneUnprintable(t, harbourPage(t, "## The "+box+" pier\n"))
	if f.Line != 4 || f.Column != 8 {
		t.Errorf("line %d column %d, want 4 and 8", f.Line, f.Column)
	}

	// A box in a table cell.
	f = oneUnprintable(t, harbourPage(t, "| Route | Boat |\n|---|---|\n| "+box+" Harbour | Kestrel |\n"))
	if f.Line != 6 || f.Column != 3 {
		t.Errorf("line %d column %d, want 6 and 3", f.Line, f.Column)
	}

	// A box in code: an inline code span, a fenced block and an indented one.
	noneUnprintable(t, harbourPage(t, "Write `"+box+"` in the log.\n\n```\nfenced "+box+"\n```\n\n    indented "+box+"\n"))

	// A box twice on a page: one warning, at its first place.
	f = oneUnprintable(t, harbourPage(t, "First "+box+" stop.\n\nSecond "+box+" stop.\n"))
	if f.Line != 4 || f.Column != 7 {
		t.Errorf("line %d column %d, want 4 and 7", f.Line, f.Column)
	}

	// Greek letters and arrows: every bundled font draws them.
	noneUnprintable(t, harbourPage(t, "The Δ route, the ε of the tide table and the → arrow all draw.\n"))

	// The warning is never an error, so it never counts as one and never marks
	// a change as causing one: publishing the page stays unblocked.
	before := snap(t, map[string]string{"harbour-ferry.md": page("Harbour Ferry", "The quay is quiet.\n")})
	after := snap(t, map[string]string{"harbour-ferry.md": page("Harbour Ferry", "The "+box+" ferry sails.\n")})
	res := Validate(plain(before), plain(after), []string{"harbour-ferry.md"})
	if res.Counts.Errors != 0 || res.Counts.NewErrors != 0 || res.Counts.Warnings != 1 {
		t.Errorf("counts %+v, want no error and one warning", res.Counts)
	}
	for _, fr := range res.Files {
		for _, fd := range fr.Findings {
			if fd.New {
				t.Errorf("a warning was marked new: %+v", fd)
			}
		}
	}
}
