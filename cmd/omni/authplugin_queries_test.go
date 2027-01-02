package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"

	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
	"example.com/omni/internal/schemaops"
)

// The auth plugin is a separate module that speaks GraphQL to this server,
// and its tests run against a fake that accepts any query. Its queries
// once named fields that never existed (createUser, oauthIdentities,
// user_id), so linking failed against every real server. This test
// validates every GraphQL document in the plugin's source against the
// schema the server actually builds from schema/*.dsl.
func TestAuthPluginQueriesMatchSchema(t *testing.T) {
	schema := coreSchema(t)
	path := filepath.Join("..", "..", "plugins", "auth", "resolve.go")
	if n := validateSourceQueries(t, &schema, path, shorthandRE); n < 6 {
		t.Fatalf("found %d GraphQL documents in resolve.go; the extractor no longer matches the source", n)
	}
}

// The plugin SDK's bound-state runner is tested against a fake that
// accepts any query too, and its edge lookup typed uuid filter variables
// as ID!, which the server rejects: every bound-state move failed, and the
// tickets parked after their work was done. This test validates every
// GraphQL document in the SDK's source the same way.
func TestPluginSDKQueriesMatchSchema(t *testing.T) {
	schema := coreSchema(t)
	paths, err := filepath.Glob(filepath.Join("..", "..", "plugin", "*.go"))
	if err != nil {
		t.Fatalf("glob plugin sources: %v", err)
	}
	n := 0
	for _, p := range paths {
		if !strings.HasSuffix(p, "_test.go") {
			n += validateSourceQueries(t, &schema, p, operationRE)
		}
	}
	if n < 8 {
		t.Fatalf("found %d GraphQL documents in plugin/; the extractor no longer matches the source", n)
	}
}

// The chat client library is tested against a fake that accepts any query
// too, and it listed conversations through tickets, which has no openScope:
// every chat failed to list or restore its conversations. This test
// validates every GraphQL document in the library the same way.
func TestOmnichatQueriesMatchSchema(t *testing.T) {
	schema := coreSchema(t)
	paths, err := filepath.Glob(filepath.Join("..", "..", "omnichat", "*.go"))
	if err != nil {
		t.Fatalf("glob omnichat sources: %v", err)
	}
	n := 0
	for _, p := range paths {
		if !strings.HasSuffix(p, "_test.go") {
			n += validateSourceQueries(t, &schema, p, operationRE)
		}
	}
	if n < 10 {
		t.Fatalf("found %d GraphQL documents in omnichat/; the extractor no longer matches the source", n)
	}
}

// The auth plugin's SCIM handler and reconciler speak GraphQL too —
// against the core schema *plus* the plugin's own announced fragment
// (its AuthExternalGroups / AuthExternalGroupMembers tables only exist
// once the fragment is approved). This test validates those documents
// against the converged schema, so a renamed column fails here instead
// of against a live server.
func TestAuthPluginSCIMQueriesMatchSchema(t *testing.T) {
	schema := coreSchema(t)
	n := 0
	for _, name := range []string{"scim.go", "scimreconcile.go"} {
		n += validateSourceQueries(t, &schema,
			filepath.Join("..", "..", "plugins", "auth", name), shorthandRE)
	}
	if n < 30 {
		t.Fatalf("found %d GraphQL documents in the SCIM sources; the extractor no longer matches the source", n)
	}
}

// coreSchema builds the GraphQL schema the server serves from
// schema/*.dsl *plus* the auth plugin's announced fragment — the same
// merge the server converges on approval.
func coreSchema(t *testing.T) graphql.Schema {
	t.Helper()
	files, err := schemaops.ReadSchemaDirFiles(filepath.Join("..", "..", "schema"))
	if err != nil {
		t.Fatalf("read schema dir: %v", err)
	}
	frags := make([]schemaops.Fragment, 0, len(files)+1)
	for _, f := range files {
		frags = append(frags, schemaops.Fragment{Name: f.Name, DSL: f.DSL})
	}
	authDSL, err := os.ReadFile(filepath.Join("..", "..", "plugins", "auth", "auth.dsl"))
	if err != nil {
		t.Fatalf("read auth fragment: %v", err)
	}
	frags = append(frags, schemaops.Fragment{Name: "auth", DSL: string(authDSL)})
	merged := schemaops.MergeSchemaFragments(frags[:len(frags)-1])
	ir, err := pluginproto.ConvergeAnnouncedFragment(string(merged), "auth", string(authDSL))
	if err != nil {
		t.Fatalf("converge auth fragment: %v", err)
	}
	schema, err := engine.BuildGraphQLSchemaWithExtras(ir, engine.NewPgxSource(nil), nil, nil, nil, graphql.Fields{
		// The server's own query fields that a plugin asks for.
		"canPerform": canPerformQuery(nil, writeScope{}, nil, nil),
	})
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	return schema
}

// Raw-string GraphQL documents: named by their operation keyword, or (the
// auth plugin's shorthand queries) a bare selection set. The SDK holds
// other brace-delimited raw strings, so it is matched by keyword only.
var (
	operationRE = regexp.MustCompile("(?s)`((?:query|mutation)\\b[^`]*)`")
	shorthandRE = regexp.MustCompile("(?s)`((?:query|mutation)\\b[^`]*|\\{[^`]*\\})`")
)

// validateSourceQueries validates every GraphQL document docRE finds in the
// Go source at path against schema and returns how many it found.
func validateSourceQueries(t *testing.T, schema *graphql.Schema, path string, docRE *regexp.Regexp) int {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	docs := docRE.FindAllStringSubmatch(string(src), -1)
	for _, m := range docs {
		doc := strings.TrimSpace(m[1])
		ast, err := parser.Parse(parser.ParseParams{Source: source.NewSource(&source.Source{Body: []byte(doc)})})
		if err != nil {
			t.Errorf("%s: parse %q: %v", filepath.Base(path), doc, err)
			continue
		}
		if res := graphql.ValidateDocument(schema, ast, nil); !res.IsValid {
			for _, e := range res.Errors {
				t.Errorf("%s: invalid against the server schema: %s\n%s", filepath.Base(path), e.Message, doc)
			}
		}
	}
	return len(docs)
}
