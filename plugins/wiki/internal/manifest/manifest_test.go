package manifest

import (
	"fmt"
	"reflect"
	"testing"

	"example.com/omni-plugin-wiki/internal/pdf"
)

func TestParseManifest(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		lang         string
		files        []string
		wantEntries  []pdf.Entry
		wantParse    []string
		wantResolved []string
	}{
		{
			name: "levels intro and page levels under nested sections",
			src: `# Harbour
## Timetable
$ intro.md
timetable.md
### Night sailings
routes/night.md
`,
			lang:  "en",
			files: []string{"intro.md", "timetable.md", "routes/night.md"},
			wantEntries: []pdf.Entry{
				{Level: 1, Section: "Harbour"},
				{Level: 2, Section: "Timetable", Intro: "intro.md"},
				{Level: 3, Place: "timetable.md"},
				{Level: 3, Section: "Night sailings"},
				{Level: 4, Place: "routes/night.md"},
			},
		},
		{
			name:      "section_without_name",
			src:       "#\n##   \n",
			wantParse: []string{"1:section_without_name:", "2:section_without_name:"},
		},
		{
			name:        "orphan_section",
			src:         "## Quays\nquay.md\n# Harbour\n### Deep\n### Deeper\nquay.md\n",
			files:       []string{"quay.md"},
			wantEntries: []pdf.Entry{{Level: 1, Section: "Quays"}, {Level: 2, Place: "quay.md"}, {Level: 1, Section: "Harbour"}, {Level: 2, Section: "Deep"}, {Level: 2, Section: "Deeper"}, {Level: 3, Place: "quay.md"}},
			wantParse:   []string{"1:orphan_section:"},
		},
		{
			name:        "intro_without_section",
			src:         "$intro.md\ntimetable.md\n",
			files:       []string{"intro.md", "timetable.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "timetable.md"}},
			wantParse:   []string{"1:intro_without_section:"},
		},
		{
			name:  "the first intro counts, and one after a section without a name has none",
			src:   "# Harbour\n$ harbour.md\n$deep.md\n##\n$ deep.md\n",
			files: []string{"harbour.md", "deep.md"},
			wantEntries: []pdf.Entry{
				{Level: 1, Section: "Harbour", Intro: "harbour.md"},
			},
			wantParse: []string{"3:second_intro:", "4:section_without_name:", "5:intro_without_section:"},
		},
		{
			name:  "comments and the spaces around a line do not count",
			src:   "// spring\n # Timetable \t \n\n\t// not yet: summer.md\n   timetable.md \t\n",
			files: []string{"timetable.md"},
			wantEntries: []pdf.Entry{
				{Level: 1, Section: "Timetable"},
				{Level: 2, Place: "timetable.md"},
			},
		},
		{
			name:        "exact file first",
			src:         "docking.md\n",
			lang:        "de",
			files:       []string{"docking.md", "docking-de.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "docking.md"}},
		},
		{
			name:        "lang suffix",
			src:         "docking.md\n",
			lang:        "de",
			files:       []string{"docking-de.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "docking-de.md"}},
		},
		{
			name:        "case only returns real name",
			src:         "docking.md\n",
			files:       []string{"Docking.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "Docking.md"}},
		},
		{
			name:        "case only with lang suffix returns real name",
			src:         "docking.md\n",
			lang:        "de",
			files:       []string{"Docking-de.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "Docking-de.md"}},
		},
		{
			name:        "case only tie takes first sorted file",
			src:         "docking.md\n",
			files:       []string{"dockING.md", "Docking.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "Docking.md"}},
		},
		{
			name:  "a leading slash is the language folder",
			src:   "# Harbour\n$/intro.md\n/routes/night.md\n/docking.md\n/Tides.md\n/gone.md\n",
			lang:  "de",
			files: []string{"intro.md", "routes/night.md", "docking-de.md", "tides.md"},
			wantEntries: []pdf.Entry{
				{Level: 1, Section: "Harbour", Intro: "intro.md"},
				{Level: 2, Place: "routes/night.md"},
				{Level: 2, Place: "docking-de.md"},
				{Level: 2, Place: "tides.md"},
			},
			wantResolved: []string{"6:not_found:/gone.md"},
		},
		{
			name:        "a region's ending with a hyphen",
			src:         "docking.md\n",
			lang:        "pt_BR",
			files:       []string{"docking-pt-BR.md"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "docking-pt-BR.md"}},
		},
		{
			name:        "decks, one in the language",
			src:         "tour.ss\nTalks/dock.SS\n",
			lang:        "de",
			files:       []string{"tour.ss", "talks/dock-de.ss"},
			wantEntries: []pdf.Entry{{Level: 1, Place: "tour.ss"}, {Level: 1, Place: "talks/dock-de.ss"}},
		},
		{
			name:         "not_markdown and not_found skip with line",
			src:          "timetable.txt\nmissing.md\n",
			wantResolved: []string{"1:not_markdown:timetable.txt", "2:not_found:missing.md"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, parseProblems := Parse([]byte(tt.src))
			entries, resolveProblems := m.Resolve(tt.lang, tt.files)

			if got := problemKeys(parseProblems); !reflect.DeepEqual(got, tt.wantParse) {
				t.Errorf("parse problems: got %v, want %v", got, tt.wantParse)
			}
			for _, p := range parseProblems {
				if p.Message == "" {
					t.Errorf("parse problem %+v has no message", p)
				}
			}
			if got := problemKeys(resolveProblems); !reflect.DeepEqual(got, tt.wantResolved) {
				t.Errorf("resolve problems: got %v, want %v", got, tt.wantResolved)
			}
			for _, p := range resolveProblems {
				if p.Message == "" {
					t.Errorf("resolve problem %+v has no message", p)
				}
			}
			if !reflect.DeepEqual(entries, tt.wantEntries) {
				t.Errorf("entries: got %+v, want %+v", entries, tt.wantEntries)
			}
		})
	}
}

func problemKeys(problems []Problem) []string {
	var keys []string
	for _, p := range problems {
		keys = append(keys, fmt.Sprintf("%d:%s:%s", p.Line, p.Kind, p.Path))
	}
	return keys
}

func TestInline(t *testing.T) {
	files := map[string]string{
		"books/crew.manifest":          "# Harbour\nshared/safety.manifest\nquay.md\n## Night\nnight.md\n# Boats\ndory.md\n",
		"books/shared/safety.manifest": "# Safety\nfire.md\n../crew.manifest\ngone.manifest\nlast.manifest\n",
		"books/shared/last.manifest":   "vest.md\n",
	}
	read := func(f string) ([]byte, bool) { s, ok := files[f]; return []byte(s), ok }
	m, _ := Parse([]byte(files["books/crew.manifest"]))
	got, _ := m.Inline("books/crew.manifest", read).Resolve("", []string{"quay.md", "night.md", "dory.md", "fire.md", "vest.md"})
	want := []pdf.Entry{
		{Level: 1, Section: "Harbour"}, {Level: 2, Place: "quay.md"}, {Level: 2, Section: "Night"}, {Level: 3, Place: "night.md"},
		{Level: 1, Section: "Safety"}, {Level: 2, Place: "fire.md"}, {Level: 1, Place: "vest.md"},
		{Level: 1, Section: "Boats"}, {Level: 2, Place: "dory.md"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}
