package engine

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/pluginproto"
)

// TestWikiTranslationDocuments proves the GraphQL of the wiki plugin's
// translation_store.go fits the table its fragment makes, and that the answers of a
// server without the table are the ones the plugin takes for that.
func TestWikiTranslationDocuments(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(wikiPluginDir, "translation_store.go"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	docs := map[string]string{}
	for _, m := range regexp.MustCompile("(translation\\w+Doc) = `([^`]+)`").FindAllStringSubmatch(text, -1) {
		docs[m[1]] = m[2]
	}
	if len(docs) != 2 {
		t.Fatalf("found the documents %v", docs)
	}

	core, fragment := wikiMergedSchema(t)
	s, err := pluginproto.ConvergeAnnouncedFragment(core, "wiki", fragment)
	if err != nil {
		t.Fatal(err)
	}
	sch, err := BuildGraphQLSchema(s, &stubSource{rows: map[string][]map[string]any{"WikiTranslations": {}}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, doc := range docs {
		for _, e := range wikiValidate(t, sch, doc) {
			t.Errorf("%s: %s", name, e)
		}
	}
	input := sch.Type("WikiTranslationsCreateInput").(*graphql.InputObject).Fields()
	row := map[string]any{}
	for _, m := range regexp.MustCompile("(?m)^\\t[A-Z]\\w+ +string `json:\"(\\w+)[,\"]").FindAllStringSubmatch(text, -1) {
		if _, ok := input[m[1]]; !ok {
			t.Errorf("translationRow sends %s, which WikiTranslationsCreateInput lacks", m[1])
		}
		row[m[1]] = "de/tides.md"
	}
	if len(row) != 7 {
		t.Fatalf("found the fields %v", row)
	}
	row["how"], row["userId"] = "translated", "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0003"
	wikiDo(t, sch, docs["translationInsertDoc"], map[string]any{"input": row})
	out := wikiDo(t, sch, docs["translationRowsDoc"], map[string]any{"filter": map[string]any{"repo": map[string]any{"_eq": "de/tides.md"}}, "limit": 10, "offset": 0})
	if !strings.Contains(out, `"sourceVersion":"de/tides.md"`) || !strings.Contains(out, `"how":"translated"`) {
		t.Errorf("read back %s", out)
	}

	bare, err := BuildGraphQLSchema(parseSchema(t, core), &stubSource{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for doc, want := range map[string]string{
		"translationRowsDoc": `Cannot query field "wikiTranslations"`, "translationInsertDoc": `Cannot query field "createWikiTranslations"`,
	} {
		if errs := strings.Join(wikiValidate(t, bare, docs[doc]), "\n"); !strings.Contains(errs, want) || !strings.Contains(text, want) {
			t.Errorf("%s without the table: %s", doc, errs)
		}
	}
	if want := (&UniqueViolation{Table: "WikiTranslations"}).Error(); !strings.Contains(text, want) {
		t.Errorf("translation_store.go does not look for %q", want)
	}
}
