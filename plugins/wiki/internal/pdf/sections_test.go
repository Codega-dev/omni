package pdf

import (
	"strings"
	"testing"
)

const quayPage = `# The quay

Read [the lights](#lights), [the ropes](#ropes) and [the end](#lights-1).

## Lights

Green.

### Lamps *at* night

Red.

` + "```\n# not a heading\n```" + `

#### Bulbs

Setext
------

> ## Quoted

# Ropes

Coil them.

## Lights

Again.
`

func TestSections(t *testing.T) {
	var got []string
	for _, s := range Sections("the quay", quayPage) {
		got = append(got, strings.Repeat("#", s.Level)+s.ID)
	}
	want := "##lights ###lamps-at-night ##setext #ropes ##lights-1"
	if strings.Join(got, " ") != want {
		t.Errorf("got %s, want %s", strings.Join(got, " "), want)
	}
	if first := Sections("Something else", quayPage)[0]; first.ID != "the-quay" || first.Title != "The quay" {
		t.Errorf("an opening heading of its own is a section: %+v", first)
	}
}

func TestCut(t *testing.T) {
	got := Cut(quayPage, []string{"#lights", "#lamps-at-night", "#nowhere"})
	want := "# The quay\n\nRead the lights, [the ropes](#ropes) and [the end](#lights-1).\n\nSetext\n------\n"
	if !strings.HasPrefix(got, want) || strings.Contains(got, "Bulbs") || !strings.HasSuffix(got, "Again.\n") {
		t.Errorf("got %q", got)
	}
	if got := Cut(quayPage, []string{"#ropes"}); !strings.HasSuffix(got, "> ## Quoted\n\n") || !strings.Contains(got, "the ropes and the end") {
		t.Errorf("a section takes the ones in it along: %q", got)
	}
	if got := Cut(quayPage, []string{"#nowhere"}); got != quayPage {
		t.Errorf("an unknown section changed the page: %q", got)
	}
}
