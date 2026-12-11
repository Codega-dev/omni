// Package docs embeds the reference pages the MCP endpoint serves, so the
// binary carries the DSL reference an AI client needs before it writes a
// schema.
package docs

import "embed"

// Pages holds the reference pages served as omni://docs/<page> and by
// the schema_guide tool.
//
//go:embed kb/schema-dsl.md kb/queries-and-filtering.md kb/mutations.md kb/user-tables.md kb/saved-views.md kb/ticket-recipes.md
var Pages embed.FS
