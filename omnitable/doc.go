// Package omnitable parses the `omni-table` fenced code block: a small
// line-oriented format that names an omni table, its columns, and its filter.
//
// The package does no I/O and is stdlib-only. Parsing a document yields a
// Block describing what to fetch; each caller renders its own rows.
//
// An omni-table block looks like:
//
//	```omni-table
//	query: requirements
//	component: glimmer/inputs/combobox
//	```
//
// **invariant:** Materialize replaces exactly the fenced block spans reported by Find and leaves every other byte of the document untouched.
// **invariant:** Parse(Find(doc)[i].Body) never panics on arbitrary input; malformed blocks surface as errors, not as silently-dropped content.
package omnitable
EOF
echo done