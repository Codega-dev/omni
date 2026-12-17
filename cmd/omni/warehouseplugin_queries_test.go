package main

import (
	"path/filepath"
	"testing"

	"example.com/omni/internal/engine"
)

// TestWarehousePluginQueriesMatchSchema validates every GraphQL document
// in the warehouse plugin's store against the schema the server builds
// from schema/*.dsl plus the warehouse fragment. The plugin's own tests
// run against a fake that accepts any query, so a renamed column would
// only fail against a live server.
func TestWarehousePluginQueriesMatchSchema(t *testing.T) {
	schema, err := engine.BuildGraphQLSchema(warehouseSchemaIR(t), engine.NewPgxSource(nil), nil, nil)
	if err != nil {
		t.Fatalf("build GraphQL schema: %v", err)
	}
	path := filepath.Join("..", "..", "plugins", "warehouse", "store.go")
	if n := validateSourceQueries(t, &schema, path, operationRE); n < 7 {
		t.Fatalf("found %d GraphQL documents in store.go; the extractor no longer matches the source", n)
	}
}
