// Package pipeline runs every code generator over one parsed schema and
// returns the combined file set. It is the single place that lists the
// generators, so the CLI (cmd/generate) and the generation service
// (internal/genservice) stay in step.
//
// **invariant:** none — see Generate.
package pipeline
