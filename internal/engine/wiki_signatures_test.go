package engine

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/pluginproto"
)

// The wiki plugin is a module of its own, so the compiler cannot check that
// the GraphQL it sends fits its table. These tests read its fragment and its
// documents from disk and check them against the schema omni would serve.

const wikiPluginDir = "../../plugins/wiki"

// wikiMergedSchema is the shipped core with the wiki plugin's fragment applied.
func wikiMergedSchema(t *testing.T) (core, fragment string) {
	t.Helper()
	core, err := pluginproto.ReadCoreSchemaDir("../../schema")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(wikiPluginDir, "wiki.dsl"))
	if err != nil {
		t.Fatal(err)
	}
	return core, string(raw)
}

// wikiSignSource is the plugin's sign_store.go: its text, its documents (the
// constants ending in Doc) and the JSON names of signRow's fields.
func wikiSignSource(t *testing.T) (text string, docs map[string]string, rowFields []string) {
	t.Helper()
	text, docs, rowFields = wikiSource(t, "sign_store.go", "signRow")
	if len(docs) < 4 || len(rowFields) < 20 {
		t.Fatalf("found %d documents and %d row fields in sign_store.go", len(docs), len(rowFields))
	}
	return text, docs, rowFields
}

// wikiSource is wikiSignSource for a file of the plugin and the row type in it.
func wikiSource(t *testing.T, file, rowType string) (text string, docs map[string]string, rowFields []string) {
	t.Helper()
	path := filepath.Join(wikiPluginDir, file)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, raw, 0)
	if err != nil {
		t.Fatal(err)
	}
	docs = map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if strings.HasSuffix(name.Name, "Doc") && i < len(n.Values) {
					lit, ok := n.Values[i].(*ast.BasicLit)
					if !ok {
						t.Errorf("%s is not one whole literal, so it cannot be checked", name.Name)
						continue
					}
					docs[name.Name], _ = strconv.Unquote(lit.Value)
				}
			}
		case *ast.TypeSpec:
			st, ok := n.Type.(*ast.StructType)
			if !ok || n.Name.Name != rowType {
				return true
			}
			for _, fd := range st.Fields.List {
				tag, _ := strconv.Unquote(fd.Tag.Value)
				name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
				rowFields = append(rowFields, name)
			}
		}
		return true
	})
	return string(raw), docs, rowFields
}

// TestWikiSignatureDocuments proves the wiki plugin's GraphQL fits the schema
// its fragment makes: every document validates, every field it sends on a row is
// one the create input has, and a batch goes in and comes back.
func TestWikiSignatureDocuments(t *testing.T) {
	core, fragment := wikiMergedSchema(t)
	s, err := pluginproto.ConvergeAnnouncedFragment(core, "wiki", fragment)
	if err != nil {
		t.Fatal(err)
	}
	const ana, ben = "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0003", "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0004"
	src := &stubSource{rows: map[string][]map[string]any{"WikiSignatures": {}, "Users": {
		{"id": ana, "email": "ana@example.com", "name": "Ana"}, {"id": ben, "email": "ben@example.com", "name": "Ben"},
	}}}
	sch, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, docs, rowFields := wikiSignSource(t)
	for name, doc := range docs {
		for _, e := range wikiValidate(t, sch, doc) {
			t.Errorf("%s: %s", name, e)
		}
	}
	input := sch.Type("WikiSignaturesCreateInput").(*graphql.InputObject).Fields()
	for _, f := range rowFields {
		if _, ok := input[f]; !ok && f != "id" {
			t.Errorf("signRow sends %s, which WikiSignaturesCreateInput lacks", f)
		}
	}

	const reqID, batch = "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0001", "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0002"
	row := func(path string) map[string]any {
		return map[string]any{
			"kind": "signed", "repo": "", "draft": "d", "requestId": reqID, "pagePath": path,
			"userId": "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0003", "email": "ana@example.com", "seq": 1, "name": "Ana", "title": "Lead",
			"meaning": "approved", "fingerprint": "v1:x", "pageVersion": "", "draftCommit": "c", "trunkCommit": "",
			"authMethod": "email", "authTime": "2026-12-17T09:00:00Z", "batchId": batch, "batchSize": 2, "reason": "",
			"createdAt": "2026-12-17T09:00:01.123456Z",
		}
	}
	wikiDo(t, sch, docs["signInsertDoc"], map[string]any{"input": []any{row("a.md"), row("b.md")}})
	for doc, filter := range map[string]map[string]any{
		"signRowsDoc":       {"requestId": map[string]any{"_eq": reqID}},
		"signNewestRowsDoc": {"kind": map[string]any{"_eq": "signed"}, "batchId": map[string]any{"_in": []any{batch}}},
	} {
		out := wikiDo(t, sch, docs[doc], map[string]any{"filter": filter, "limit": 10, "offset": 0})
		if strings.Count(out, `"fingerprint":"v1:x"`) != 2 {
			t.Errorf("%s answered %s", doc, out)
		}
	}
	// Who is in an answer: by id, by address, by both, and nobody for nothing.
	for _, c := range []struct {
		ids, emails []any
		want        string
	}{
		{[]any{ana}, []any{}, "Ana"}, {[]any{}, []any{"ben@example.com"}, "Ben"},
		{[]any{ana}, []any{"ben@example.com"}, "Ana Ben"}, {[]any{}, []any{}, ""},
	} {
		out := wikiDo(t, sch, docs["signPeopleDoc"], map[string]any{"ids": c.ids, "emails": c.emails})
		var got []string
		for _, n := range []string{"Ana", "Ben"} {
			if strings.Contains(out, `"name":"`+n+`"`) {
				got = append(got, n)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("people %v %v: %s", c.ids, c.emails, out)
		}
	}
}

// TestWikiSignaturesMissingTable proves the answer a server without the
// fragment gives is the one the plugin takes for "signatures are unavailable".
func TestWikiSignaturesMissingTable(t *testing.T) {
	core, _ := wikiMergedSchema(t)
	sch, err := BuildGraphQLSchema(parseSchema(t, core), &stubSource{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	text, docs, _ := wikiSignSource(t)
	for doc, want := range map[string]string{
		"signRowsDoc": `Cannot query field "wikiSignatures"`, "signNewestRowsDoc": `Cannot query field "wikiSignatures"`,
		"signInsertDoc": `Cannot query field "createWikiSignaturesBulk"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("sign_store.go does not look for %s", want)
		}
		errs := strings.Join(wikiValidate(t, sch, docs[doc]), "\n")
		if !strings.Contains(errs, want) || !strings.Contains(errs, `Unknown type "WikiSignatures`) {
			t.Errorf("%s without the table: %s", doc, errs)
		}
	}
	if want := (&UniqueViolation{Table: "WikiSignatures"}).Error(); !strings.Contains(text, want) {
		t.Errorf("sign_store.go does not look for %q", want)
	}
}

// wikiValidate runs doc with no variables and returns its validation errors; a
// missing required variable is not one.
func wikiValidate(t *testing.T, sch graphql.Schema, doc string) []string {
	t.Helper()
	var out []string
	for _, e := range graphql.Do(graphql.Params{Schema: sch, RequestString: doc, Context: context.Background()}).Errors {
		if !strings.Contains(e.Message, "was not provided") {
			out = append(out, e.Message)
		}
	}
	return out
}

// wikiDo runs doc and returns its data as JSON.
func wikiDo(t *testing.T, sch graphql.Schema, doc string, vars map[string]any) string {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: doc, VariableValues: vars, Context: context.Background()})
	if len(res.Errors) > 0 {
		t.Fatalf("%v", res.Errors)
	}
	raw, err := json.Marshal(res.Data)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
