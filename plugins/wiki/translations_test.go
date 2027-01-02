package main

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/validate"
)

// TestTranslationsOf_States: which file is a page's translation, by name, and how it
// stands by the times of its commits when nothing else is known of it.
func TestTranslationsOf_States(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	t1 := t0.Add(time.Minute)
	files := map[string]time.Time{
		"en_US/fresh.md": t0, "es/fresh.md": t1, "de/fresh.md": t1,
		"en_US/same.md": t0, "es/same.md": t0, // in one commit
		"en_US/stale.md": t1, "es/stale.md": t0,
		"en_US/named-en_US.md": t0, "es/named-es.md": t1, "de/named.md": t1, // the ending may be left out
		"en_US/other.md": t0, "es/other-it.md": t1, // another language's ending
		"en_US/port/_index.md": t0, "es/port/_index.md": t1,
		"en_US/port/quay/deep.md": t0, "de/port/quay/deep-de.md": t1,
		"en_US/glossary_en_US.md": t0, "es/glossary_es.md": t0,
		"es/only.md": t0, "about.md": t1,
	}
	tr := &translationsOf{
		l: validate.Languages{Codes: []string{"en_US", "es", "de"}}, versions: map[string]string{}, times: files, memory: &translationMemory{},
	}
	for f := range files {
		tr.versions[f] = "v " + f
	}
	var got []string
	for _, source := range tr.sources() {
		row := source
		for _, code := range tr.l.Codes[1:] {
			file, _ := tr.at(source, code)
			row += fmt.Sprintf(" | %s %s", file, tr.state(source, file))
		}
		got = append(got, row)
	}
	want := []string{
		"en_US/fresh.md | es/fresh.md current | de/fresh.md current",
		"en_US/named-en_US.md | es/named-es.md current | de/named.md current",
		"en_US/other.md | es/other.md missing | de/other.md missing",
		"en_US/port/_index.md | es/port/_index.md current | de/port/_index.md missing",
		"en_US/port/quay/deep.md | es/port/quay/deep.md missing | de/port/quay/deep-de.md current",
		"en_US/same.md | es/same.md current | de/same.md missing",
		"en_US/stale.md | es/stale.md stale | de/stale.md missing",
	}
	if !slices.Equal(got, want) {
		for i := range max(len(got), len(want)) {
			if i >= len(got) || i >= len(want) || got[i] != want[i] {
				t.Errorf("row %d:\n%q, want\n%q", i, got[min(i, len(got)-1)], want[min(i, len(want)-1)])
			}
		}
	}
}

// TestTranslationsOf_Remembered: what a translation is known to say the same as decides
// over the times, for exactly these versions of both files.
func TestTranslationsOf_Remembered(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	memory := &translationMemory{}
	memory.put(translationRow{Path: "es/a.md", Version: "es1", SourcePath: "en/a.md", SourceVersion: "en1", How: howConfirmed})
	state := func(source, translation string, sourceAt, translationAt time.Time) string {
		tr := &translationsOf{l: validate.Languages{Codes: []string{"en", "es"}}, memory: memory,
			versions: map[string]string{"en/a.md": source, "es/a.md": translation},
			times:    map[string]time.Time{"en/a.md": sourceAt, "es/a.md": translationAt}}
		return tr.state("en/a.md", "es/a.md")
	}
	older, newer := t0, t0.Add(time.Hour)
	for _, c := range []struct {
		source, translation     string
		sourceAt, translationAt time.Time
		want                    string
	}{
		{"en1", "es1", newer, older, translationCurrent}, // read by somebody after the page changed
		{"en2", "es1", older, newer, translationStale},   // the page changed after that
		{"en1", "es2", newer, older, translationStale},   // another translation: the times again
		{"en1", "es2", older, newer, translationCurrent},
	} {
		if got := state(c.source, c.translation, c.sourceAt, c.translationAt); got != c.want {
			t.Errorf("%s and %s: %s, want %s", c.source, c.translation, got, c.want)
		}
	}
}
