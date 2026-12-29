package translate

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestSplitMatter_SplitsAndRoundTrips(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantFM  string
	}{
		{
			name:    "typical document",
			content: "---\ntitle: Setup\nweight: 3\n---\n\n# Setup\n\nBody text.\n",
			wantFM:  "---\ntitle: Setup\nweight: 3\n---\n",
		},
		{
			name:    "front matter only",
			content: "---\ntitle: Placeholder\n---\n",
			wantFM:  "---\ntitle: Placeholder\n---\n",
		},
		{name: "no front matter", content: "# Heading\n\nBody.\n"},
		{name: "thematic break in body is not front matter", content: "# Heading\n\n---\n\nMore.\n"},
		{name: "unterminated front matter is not front matter", content: "---\ntitle: Broken\n\nBody with no closing delimiter.\n"},
		{name: "empty document", content: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm, body := SplitMatter(tc.content)
			if fm != tc.wantFM {
				t.Errorf("front matter = %q, want %q", fm, tc.wantFM)
			}
			if fm+body != tc.content {
				t.Errorf("split is not lossless: %q + %q != %q", fm, body, tc.content)
			}
		})
	}
}

func TestSplitMatter_ClosingDelimiterEndsAtFirstMatch(t *testing.T) {
	content := "---\ntitle: A\n---\nBody\n\n---\n\nMore body\n"
	fm, body := SplitMatter(content)
	if fm != "---\ntitle: A\n---\n" {
		t.Errorf("front matter = %q", fm)
	}
	if !strings.HasPrefix(body, "Body") {
		t.Errorf("body should start at the first line after the block, got %q", body)
	}
}

func TestSetScalar_ReplacesOnlyThatValue(t *testing.T) {
	fm := "---\ntitle: Sample Page\nweight: 10\n# a comment\ndescription: 'A short blurb'\nsignatures:\n  - a@example.com\n---\n"
	got, ok := setScalar(fm, "title", "Página de ejemplo")
	if !ok {
		t.Fatal("expected replacement to succeed")
	}
	want := "---\ntitle: Página de ejemplo\nweight: 10\n# a comment\ndescription: 'A short blurb'\nsignatures:\n  - a@example.com\n---\n"
	if got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestSetScalar_QuotesWhenPlainWouldChangeMeaning(t *testing.T) {
	cases := []struct{ name, value string }{
		{"colon space", "Guía: primeros pasos"},
		{"leading dash", "- no es una lista"},
		{"reads as a number", "2024"},
		{"reads as a bool", "true"},
		{"embedded quote", `Modo "avanzado"`},
		{"trailing colon", "Nota:"},
		{"long value that an emitter would fold", strings.Repeat("palabra ", 30) + "final"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := "---\ntitle: Original\n---\n"
			got, ok := setScalar(fm, "title", tc.value)
			if !ok {
				t.Fatalf("expected replacement to succeed for %q", tc.value)
			}
			if strings.Count(got, "\n") != 3 {
				t.Errorf("value must stay on one line, got:\n%s", got)
			}
			back, ok := scalar(got, "title")
			if !ok {
				t.Fatalf("rewritten front matter does not parse:\n%s", got)
			}
			if back != tc.value {
				t.Errorf("round trip = %q, want %q (block:\n%s)", back, tc.value, got)
			}
		})
	}
}

func TestSetScalar_RefusesAmbiguousTargets(t *testing.T) {
	cases := []struct {
		name, fm, key, value string
	}{
		{"key absent", "---\nweight: 1\n---\n", "title", "X"},
		{"key duplicated", "---\ntitle: A\ntitle: B\n---\n", "title", "X"},
		{"block scalar", "---\ndescription: |\n  line one\n  line two\n---\n", "description", "X"},
		{"folded scalar", "---\ndescription: >\n  line one\n---\n", "description", "X"},
		{"empty value continues below", "---\ndescription:\n  nested: 1\n---\n", "description", "X"},
		{"nested key of the same name", "---\nmeta:\n  title: Inner\n---\n", "title", "X"},
		{"value contains a newline", "---\ntitle: A\n---\n", "title", "two\nlines"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := setScalar(tc.fm, tc.key, tc.value)
			if ok {
				t.Errorf("expected refusal, got:\n%s", got)
			}
			if got != tc.fm {
				t.Errorf("block must be unchanged on refusal, got:\n%s", got)
			}
		})
	}
}

func TestYamlScalarLiteral_ParsesBackExactly(t *testing.T) {
	values := []string{
		"Simple", "Café con leche", "Ya: no", "#hash", "  padded  ", "100%", "a\\b", `say "hi"`,
	}
	for _, v := range values {
		lit, ok := yamlScalarLiteral(v)
		if !ok {
			t.Fatalf("no literal for %q", v)
		}
		var out struct {
			K string `yaml:"k"`
		}
		if err := yaml.Unmarshal([]byte("k: "+lit+"\n"), &out); err != nil {
			t.Fatalf("literal %q for %q does not parse: %v", lit, v, err)
		}
		if out.K != v {
			t.Errorf("round trip of %q via %q gave %q", v, lit, out.K)
		}
	}
}

// Signature keys ride into the translation as they are, whatever the reply does
// to them.
func TestReconcile_CarriesSignatureKeys(t *testing.T) {
	source := "---\ntitle: Rules\ndescription: How to moor\nsignatures:\n  - alice@example.com\nsigned:\n  - email: alice@example.com\n    name: Alice A\n    title: Harbourmaster\n    signed_at: 2026-02-05T12:00:00Z\nhide_signatures: false\n---\n\nBody in English.\n"
	translated := "---\ntitle: Reglas\ndescription: Cómo amarrar\nsignatures:\n  - otra@example.com\n---\n\nCuerpo en español.\n"

	got, _ := reconcile(source, translated)

	for _, want := range []string{
		"title: Reglas\n",
		"description: Cómo amarrar\n",
		"signatures:\n  - alice@example.com\n",
		"- email: alice@example.com\n",
		"name: Alice A\n",
		"title: Harbourmaster\n",
		"signed_at: 2026-02-05T12:00:00Z\n",
		"hide_signatures: false\n",
		"Cuerpo en español.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reconciled document missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "otra@example.com") {
		t.Errorf("model's rewritten signatures must not survive:\n%s", got)
	}
}

// A model that translates, reorders, drops or edits keys cannot damage the file,
// because the source block is what gets written.
func TestReconcile_TakesOnlyTitleAndDescription(t *testing.T) {
	source := "---\ntitle: Berth Handling\ndescription: How to moor boats\nweight: 4\nowner: quay@example.com\nbookHidden: false\n---\n\nBody in English.\n"
	translated := "---\ntítulo: Manejo de atraques\ntitle: Manejo de atraques\ndescripción: Cómo amarrar barcos\ndescription: Cómo amarrar barcos\npeso: 9\nweight: 9\n---\n\nCuerpo en español.\n"

	got, warnings := reconcile(source, translated)

	wantFM := "---\ntitle: Manejo de atraques\ndescription: Cómo amarrar barcos\nweight: 4\nowner: quay@example.com\nbookHidden: false\n---\n"
	if !strings.HasPrefix(got, wantFM) {
		t.Errorf("front matter not rebuilt from the source:\ngot:\n%s\nwant prefix:\n%s", got, wantFM)
	}
	if !strings.Contains(got, "Cuerpo en español.") {
		t.Errorf("translated body was lost:\n%s", got)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
}

// A page that is front matter alone can come back with an invented body.
func TestReconcile_FrontMatterOnlyPageStaysEmpty(t *testing.T) {
	source := "---\ntitle: Reporting\ndescription: Section landing page\nweight: 2\n---\n"
	translated := "---\ntitle: Informes\ndescription: Página de inicio de sección\nweight: 2\n---\n\n# Informes\n\nLos informes le permiten consultar las mareas del puerto y exportarlas.\n"

	got, warnings := reconcile(source, translated)

	want := "---\ntitle: Informes\ndescription: Página de inicio de sección\nweight: 2\n---\n"
	if got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "front matter only") {
		t.Errorf("expected a warning naming the discarded body, got %v", warnings)
	}
}

func TestReconcile_WhitespaceOnlyBodyCountsAsEmpty(t *testing.T) {
	source := "---\ntitle: Reporting\n---\n\n\n"
	translated := "---\ntitle: Informes\n---\n\nTexto inventado.\n"
	got, _ := reconcile(source, translated)
	if got != "---\ntitle: Informes\n---\n\n\n" {
		t.Errorf("source body whitespace must be preserved verbatim, got %q", got)
	}
}

func TestReconcile_DropsInventedFrontMatter(t *testing.T) {
	source := "# Heading\n\nBody.\n"
	translated := "---\ntitle: Encabezado\n---\n\n# Encabezado\n\nCuerpo.\n"
	got, warnings := reconcile(source, translated)
	if strings.HasPrefix(got, "---") {
		t.Errorf("invented front matter should be dropped, got:\n%s", got)
	}
	if !strings.Contains(got, "# Encabezado") {
		t.Errorf("body was lost:\n%s", got)
	}
	if len(warnings) == 0 {
		t.Error("expected a warning about the invented block")
	}
}

func TestReconcile_KeepsSourceValueWhenTranslationDropsIt(t *testing.T) {
	source := "---\ntitle: Setup\ndescription: Getting started\n---\n\nBody.\n"
	translated := "---\ntitle: Configuración\n---\n\nCuerpo.\n"
	got, warnings := reconcile(source, translated)
	if !strings.Contains(got, "title: Configuración") {
		t.Errorf("translated title missing:\n%s", got)
	}
	if !strings.Contains(got, "description: Getting started") {
		t.Errorf("source description should be kept:\n%s", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "description") {
		t.Errorf("expected one warning naming description, got %v", warnings)
	}
}

func TestReconcile_KeepsSourceBodyWhenTranslationIsEmpty(t *testing.T) {
	source := "---\ntitle: Setup\n---\n\nA real body.\n"
	translated := "---\ntitle: Configuración\n---\n"
	got, warnings := reconcile(source, translated)
	if !strings.Contains(got, "A real body.") {
		t.Errorf("source body should be kept rather than publishing an empty page:\n%s", got)
	}
	if len(warnings) == 0 {
		t.Error("expected a warning about the empty body")
	}
}

func TestReconcile_NoFrontMatterEitherSide(t *testing.T) {
	source := "# Heading\n\nBody.\n"
	translated := "# Encabezado\n\nCuerpo.\n"
	got, warnings := reconcile(source, translated)
	if got != translated {
		t.Errorf("got %q, want %q", got, translated)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
}

// A blank body stays blank whatever the model returns.
func TestInvariant_TranslationNeverInventsABody(t *testing.T) {
	replies := []string{
		"---\ntitle: Informes\n---\n\nTexto inventado sobre informes.\n",
		"---\ntitle: Informes\n---\nUna sola línea.\n",
		"Informes\n\nSin front matter en absoluto.\n",
		"---\ntitle: Informes\n---\n",
	}
	source := "---\ntitle: Reporting\nweight: 2\n---\n"
	for _, reply := range replies {
		got, _ := reconcile(source, reply)
		_, body := SplitMatter(got)
		if strings.TrimSpace(body) != "" {
			t.Errorf("body invented from reply %q:\n%s", reply, got)
		}
		if !strings.Contains(got, "weight: 2") {
			t.Errorf("non-translatable key lost from reply %q:\n%s", reply, got)
		}
	}
}

// "---\n\ntext\n\n---\n" has the shape of front matter, and reading it as such
// would carry the text into every translation untranslated.
func TestExploratory_DocumentOpeningWithAThematicBreakIsNotFrontMatter(t *testing.T) {
	doc := "---\n\nFirst paragraph.\n\n---\n\nSecond paragraph.\n"
	fm, body := SplitMatter(doc)
	if fm != "" {
		t.Errorf("a paragraph between two rules is not front matter, got %q", fm)
	}
	if body != doc {
		t.Errorf("the whole document is body: %q", body)
	}

	out, _ := reconcile(doc, "---\n\nPrimer párrafo.\n\n---\n\nSegundo párrafo.\n")
	if strings.Contains(out, "First paragraph.") {
		t.Errorf("the leading paragraph was carried through untranslated:\n%s", out)
	}
}

// A block scalar holding "---" closes the block early. This is a known limit: the
// split only has to stay lossless.
func TestExploratory_BlockScalarHoldingADelimiterIsAKnownLimit(t *testing.T) {
	doc := "---\ndescription: |\n  ---\ntitle: X\n---\n\nBody.\n"
	fm, body := SplitMatter(doc)
	if fm+body != doc {
		t.Fatal("the split must stay lossless even where it misreads")
	}
	if strings.Contains(fm, "title: X") {
		t.Log("the delimiter inside the block scalar no longer closes the block early")
	}
}

func TestExploratory_FrontMatterEdgeShapes(t *testing.T) {
	cases := []struct {
		name, doc string
		wantFM    bool
	}{
		{"list between rules", "---\n- one\n- two\n---\n\nBody.\n", false},
		{"scalar between rules", "---\njust some words\n---\n\nBody.\n", false},
		{"mapping", "---\ntitle: X\n---\n\nBody.\n", true},
		{"empty block", "---\n---\n\nBody.\n", true},
		{"broken yaml stays metadata", "---\ntitle: [unclosed\n---\n\nBody.\n", true},
		{"delimiter not on line one", "\n---\ntitle: X\n---\n", false},
		{"indented delimiter", "  ---\ntitle: X\n---\n", false},
		{"never closed", "---\ntitle: X\n\nBody.\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm, body := SplitMatter(tc.doc)
			if (fm != "") != tc.wantFM {
				t.Errorf("front matter = %q, wanted any = %v", fm, tc.wantFM)
			}
			if fm+body != tc.doc {
				t.Error("the split must stay lossless")
			}
		})
	}
}

// A page may end up untranslated, but never empty.
func TestExploratory_ReconcileNeverLosesTheBody(t *testing.T) {
	source := "---\ntitle: Setup\nweight: 2\n---\n\n# Setup\n\nA real body with several words in it.\n"
	replies := []string{
		"", "\n", "---\n", "---\ntitle: X\n---\n", "---\ntitle: X\n---\n\n",
		"no front matter at all", "---\nnot: yaml: at: all\n---\n\nCuerpo.\n",
		strings.Repeat("x", 10000),
	}
	for _, reply := range replies {
		got, _ := reconcile(source, reply)
		_, body := SplitMatter(got)
		if strings.TrimSpace(body) == "" {
			t.Errorf("reply %q produced an empty page:\n%s", preview(reply), got)
		}
		if !strings.Contains(got, "weight: 2") {
			t.Errorf("reply %q lost a non-translatable key:\n%s", preview(reply), got)
		}
	}
}
