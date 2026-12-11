package migration

import (
	"sort"

	"example.com/omni/gen/ir"
)

// RequiredExtensions returns the Postgres extensions the schema needs
// installed before atlas can apply its generated HCL. atlas's HCL
// references the column types (e.g. `sql("ltree")`) but does not
// declare the extension itself — the migrator is responsible for
// ensuring it exists in both the live DB and the atlas planning DB.
//
// The list is sorted for deterministic output (tests, logs).
//
// Current rules:
//   - any `ltree` column → require the `ltree` extension
//   - any `series` block → require the `timescaledb` extension
//   - any `vector(N)` column → require the `vector` extension (pgvector)
//
// Add new rules here as the DSL grows: if `pg_trgm` becomes required
// for a future search column, or `uuid-ossp` if we ever move off
// pgcrypto's gen_random_uuid().
func RequiredExtensions(s ir.Schema) []string {
	need := map[string]bool{}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Series != nil {
			need["timescaledb"] = true
		}
		for i := range t.Fields {
			switch t.Fields[i].Type.Base {
			case "ltree":
				need["ltree"] = true
			case "vector":
				need["vector"] = true
			}
		}
	}
	out := make([]string, 0, len(need))
	for ext := range need {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}
