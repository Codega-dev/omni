package main

import (
	"os"
	"regexp"
	"testing"
)

// The store's tests run against a fake GraphQL client that never checks a
// document against omni's schema, so a wrong field name passes them and
// fails only on a real server. These guards pin the three spellings that
// broke every designer Chat turn on 2026-12-05:
//
//   - filter keys are camelCase (sessionId), never the DSL column name
//     (session_id): "In field \"session_id\": Unknown field";
//   - a single-row read is <table>ByID (chatSessionsByID), never a singular
//     root field (chatSession): "Cannot query field \"chatSession\"";
//   - that field's id argument is ID!, never UUID!: "Variable \"$id\" of
//     type \"UUID!\" used in position expecting type \"ID!\"". The same
//     holds for update<Table>(id:).
var storeDocGuards = []struct {
	name string
	re   *regexp.Regexp
}{
	{"snake_case filter key", regexp.MustCompile(`\b[a-z]+(_[a-z]+)+:\s*\{\s*_[a-z]+:`)},
	{"singular root lookup", regexp.MustCompile(`\{\s*chat(Session|Message|TurnRequest)\(`)},
	{"UUID! id variable", regexp.MustCompile(`\$id:\s*UUID!`)},
}

func TestStoreDocsMatchOmniNaming(t *testing.T) {
	src, err := os.ReadFile("store.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range storeDocGuards {
		for _, m := range g.re.FindAll(src, -1) {
			t.Errorf("store.go: %s %q", g.name, m)
		}
	}
}
