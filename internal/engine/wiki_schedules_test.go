package engine

import (
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/pluginproto"
)

// TestWikiScheduleDocuments proves the wiki plugin's GraphQL for scheduled
// publishes fits the table its fragment makes: every document validates, a row
// goes in with every field the plugin sends, is found by its draft, changes and
// goes; and without the table the server says what the plugin looks for.
func TestWikiScheduleDocuments(t *testing.T) {
	core, fragment := wikiMergedSchema(t)
	s, err := pluginproto.ConvergeAnnouncedFragment(core, "wiki", fragment)
	if err != nil {
		t.Fatal(err)
	}
	sch, err := BuildGraphQLSchema(s, &stubSource{rows: map[string][]map[string]any{"WikiSchedules": {}}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	text, docs, fields := wikiSource(t, "schedule_store.go", "scheduleRow")
	if len(docs) != 5 || len(fields) < 10 {
		t.Fatalf("found %d documents and %d row fields", len(docs), len(fields))
	}
	for name, doc := range docs {
		for _, e := range wikiValidate(t, sch, doc) {
			t.Errorf("%s: %s", name, e)
		}
	}
	for _, input := range []string{"WikiSchedulesCreateInput", "WikiSchedulesUpdateInput"} {
		has := sch.Type(input).(*graphql.InputObject).Fields()
		for _, f := range fields {
			if _, ok := has[f]; !ok && f != "id" {
				t.Errorf("scheduleRow sends %s, which %s lacks", f, input)
			}
		}
	}

	row := map[string]any{
		"repo": "", "draft": "sop", "head": "c1", "publishAt": "2027-01-04T09:00:00Z", "message": "", "minorCorrection": false, "skipChangeLogs": false,
		"userId": "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0003", "email": "ana@example.com", "state": "waiting", "attempts": 0, "lastError": "",
	}
	wikiDo(t, sch, docs["scheduleCreateDoc"], map[string]any{"input": row})
	if out := wikiDo(t, sch, docs["scheduleOfDoc"], map[string]any{"repo": "", "draft": "sop"}); !strings.Contains(out, `"state":"waiting"`) || !strings.Contains(out, `"publishAt":"2027-01-04T09:00:00Z"`) {
		t.Errorf("of sop: %s", out)
	}
	if out := wikiDo(t, sch, docs["schedulesDoc"], map[string]any{"repo": "", "limit": 10, "offset": 0}); strings.Count(out, `"draft":"sop"`) != 1 {
		t.Errorf("all: %s", out)
	}

	base, err := pluginproto.ConvergeAnnouncedFragment(core, "wiki", "channel wiki.changed \"x\" {\n  access granted\n}\n")
	if err != nil {
		t.Fatal(err)
	}
	if sch, err = BuildGraphQLSchema(base, &stubSource{rows: map[string][]map[string]any{}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for name, doc := range docs {
		errs := strings.Join(wikiValidate(t, sch, doc), "\n")
		found := false
		for _, want := range []string{`Cannot query field "wikiSchedules"`, `Cannot query field "deleteWikiSchedules"`, `Unknown type "WikiSchedules`} {
			found = found || strings.Contains(errs, want) && strings.Contains(text, want)
		}
		if !found {
			t.Errorf("schedule_store.go does not look for what %s answers without the table: %s", name, errs)
		}
	}
}
