package migration

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// GenerateSeriesDDL returns the post-atlas SQL that turns each `series`
// block's plain Postgres table into a TimescaleDB hypertable, installs
// the raw-tier retention policy, and documents (commented-out) the
// continuous-aggregate tiers declared by `@aggregate` directives.
//
// The output is idempotent: `create_hypertable(..., if_not_exists =>
// true)` and `add_retention_policy(..., if_not_exists => true)` are
// safe to re-run. The migration runner runs this SQL after Atlas's
// own DDL completes — Atlas creates the table, then this turns it
// into a hypertable.
//
// Empty schema or a schema with no series returns "" — callers that
// blindly Exec("") get nothing, which is fine.
//
// **invariant:** every statement ends with a semicolon followed by a
// newline so callers can split the script on `;\n` if they need to
// execute statement-by-statement.
func GenerateSeriesDDL(s ir.Schema) string {
	var b strings.Builder
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Series == nil {
			continue
		}
		writeSeriesDDL(&b, t)
	}
	return b.String()
}

func writeSeriesDDL(b *strings.Builder, t ir.TableDef) {
	table := strings.ToLower(t.Name)
	anchor := t.Series.TimeAnchor

	fmt.Fprintf(b, "-- series: %s\n", t.Name)
	fmt.Fprintf(b,
		"SELECT create_hypertable('%s', '%s', if_not_exists => true);\n",
		table, anchor)

	if t.Series.Retain.PostgresInterval != "" {
		fmt.Fprintf(b,
			"SELECT add_retention_policy('%s', INTERVAL '%s', if_not_exists => true);\n",
			table, t.Series.Retain.PostgresInterval)
	} else if t.Series.Retain.Shorthand == "forever" {
		fmt.Fprintf(b, "-- retention: forever (no policy emitted)\n")
	}

	// Continuous-aggregate tiers are documented but not emitted in v1.
	// Phase 8 turns these into CREATE MATERIALIZED VIEW + policies.
	for _, tier := range t.Series.Aggregates {
		fmt.Fprintf(b, "-- DEFERRED tier: bucket=%s retain=%s from=%s\n",
			tier.Bucket.Shorthand, retainText(tier.Retain), tier.From)
	}

	b.WriteString("\n")
}

// retainText renders a retention interval for the DEFERRED tier
// comment line. Empty falls back to "(unset)" so a missing retain on
// a future tier is visible at audit time.
func retainText(iv ir.Interval) string {
	if iv.Shorthand == "" {
		return "(unset)"
	}
	return iv.Shorthand
}
