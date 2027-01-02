package validate

import (
	"fmt"
	"strings"
	"testing"
)

func TestTranslationFinding(t *testing.T) {
	const page = "---\ntitle: Tides\n---\n\n# High water\n\nAt noon. See [ropes](/ropes/).\n\n* one\n* two\n"
	files := map[string]string{
		"en/tides.md": page, "en/ropes.md": "---\ntitle: Ropes\n---\n\nCoil them.\n",
		"de/tides.md":  "---\ntitle: Gezeiten\nweight: 2\n---\n\n# Hochwasser\n\nAm Mittag. Siehe [Taue](/ropes/).\n\n* eins\n* zwei\n",
		"fr/tides.md":  strings.Replace(page, "* two\n", "", 1),
		"nl/tides.md":  strings.Replace(strings.Replace(page, "See [ropes](/ropes/).", "", 1), "* two\n", "", 1),
		"es/tides.md":  strings.Replace(page, "\n* one\n* two\n", "", 1),
		"de/alone.md":  "---\ntitle: Allein\n---\n\nNur hier.\n",
		"notes/any.md": "---\ntitle: Any\n---\n\nOf no language.\n",
	}
	src := newFake()
	src.set("", files)
	s, err := NewEngine(src, WithLanguages(Languages{Codes: []string{"en", "de", "fr", "nl", "es"}})).Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	v := NewView(s, nil, nil)
	for p, want := range map[string]string{
		"en/tides.md": "", "de/tides.md": "", "de/alone.md": "", "notes/any.md": "",
		"fr/tides.md": "9 This is not built as en/tides.md is: ", "nl/tides.md": "(and 2 more).", "es/tides.md": "blocks where the source has",
	} {
		var got []Finding
		for _, f := range v.Findings(p) {
			if f.Code == CodeTranslationDiffers {
				got = append(got, f)
			}
		}
		if want == "" {
			if len(got) != 0 {
				t.Errorf("%s: %+v", p, got)
			}
			continue
		}
		if len(got) != 1 || got[0].Severity != SeverityWarning {
			t.Errorf("%s: %+v", p, got)
			continue
		}
		if text := fmt.Sprint(got[0].Line, " ", got[0].Message); !strings.Contains(text, want) {
			t.Errorf("%s: %q, want %q in it", p, text, want)
		}
	}
}
