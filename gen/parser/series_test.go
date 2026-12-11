package parser

import (
	"strings"
	"testing"
)

// TestParseInterval covers the shorthand → Postgres-interval mapping
// across every supported suffix plus the "forever" sentinel.
func TestParseInterval(t *testing.T) {
	cases := []struct {
		in       string
		wantPg   string
		wantOK   bool
		wantShort string
	}{
		{"7d", "7 days", true, "7d"},
		{"1d", "1 day", true, "1d"},
		{"1h", "1 hour", true, "1h"},
		{"5m", "5 minutes", true, "5m"},
		{"30s", "30 seconds", true, "30s"},
		{"2w", "2 weeks", true, "2w"},
		{"1mo", "1 month", true, "1mo"},
		{"3mo", "3 months", true, "3mo"},
		{"1y", "1 year", true, "1y"},
		{"10y", "10 years", true, "10y"},
		{"forever", "", true, "forever"},
		// failures
		{"", "", false, ""},
		{"7", "", false, ""},
		{"d", "", false, ""},
		{"0d", "", false, ""},
		{"7x", "", false, ""},
		{"1.5h", "", false, ""},
		{"-1h", "", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			iv, err := parseInterval(tc.in)
			if tc.wantOK && err != nil {
				t.Fatalf("parseInterval(%q) error: %v", tc.in, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("parseInterval(%q) expected error, got %+v", tc.in, iv)
			}
			if !tc.wantOK {
				return
			}
			if iv.PostgresInterval != tc.wantPg {
				t.Errorf("PostgresInterval = %q, want %q", iv.PostgresInterval, tc.wantPg)
			}
			if iv.Shorthand != tc.wantShort {
				t.Errorf("Shorthand = %q, want %q", iv.Shorthand, tc.wantShort)
			}
		})
	}
}

// TestSeries_MinimalParses confirms the smallest valid series block —
// a time anchor, a value column — round-trips through the parser.
func TestSeries_MinimalParses(t *testing.T) {
	src := `series Pings {
  recorded_at timestamptz time pk
  value       decimal
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	pings, ok := s.Tables["Pings"]
	if !ok {
		t.Fatal("series Pings missing from schema")
	}
	if pings.Series == nil {
		t.Fatal("Pings.Series is nil — series block didn't set the marker")
	}
	if pings.Series.TimeAnchor != "recorded_at" {
		t.Errorf("TimeAnchor = %q, want \"recorded_at\"", pings.Series.TimeAnchor)
	}
	if got := pings.FieldsByName["recorded_at"]; got == nil || !got.IsTimeAnchor {
		t.Errorf("recorded_at field missing IsTimeAnchor flag")
	}
}

// TestSeries_FullSurfaceParses exercises tag + retain + multi-tier
// aggregate directives.
func TestSeries_FullSurfaceParses(t *testing.T) {
	src := `series Sales {
  recorded_at timestamptz time pk
  group_id    uuid        ->Groups.id
  tag         ltree       hierarchical
  name        text        filter
  value       decimal
  @scoped
  @retain(7d)
  @aggregate(bucket=1h, retain=90d)
  @aggregate(bucket=1d, retain=5y, from=hourly)
  @aggregate(bucket=1mo, retain=forever, from=daily)
}

table Groups {
  id  uuid pk
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	sales := s.Tables["Sales"]
	if sales.Series == nil {
		t.Fatal("Sales.Series is nil")
	}
	if sales.Series.Retain.Shorthand != "7d" || sales.Series.Retain.PostgresInterval != "7 days" {
		t.Errorf("Retain = %+v", sales.Series.Retain)
	}
	if len(sales.Series.Aggregates) != 3 {
		t.Fatalf("Aggregates: got %d, want 3", len(sales.Series.Aggregates))
	}
	if sales.Series.Aggregates[0].Bucket.Shorthand != "1h" ||
		sales.Series.Aggregates[0].Retain.Shorthand != "90d" {
		t.Errorf("Aggregates[0] = %+v", sales.Series.Aggregates[0])
	}
	if sales.Series.Aggregates[1].From != "hourly" {
		t.Errorf("Aggregates[1].From = %q, want hourly", sales.Series.Aggregates[1].From)
	}
	if sales.Series.Aggregates[2].Retain.Shorthand != "forever" {
		t.Errorf("Aggregates[2].Retain = %+v", sales.Series.Aggregates[2].Retain)
	}
	tag := sales.FieldsByName["tag"]
	if tag == nil || !tag.IsHierarchical || tag.Type.Base != "ltree" {
		t.Errorf("tag field hierarchical/type wrong: %+v", tag)
	}
}

// TestSeries_Rejections covers every negative case the parser/validator
// guards against.
func TestSeries_Rejections(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string // substring the error must contain
	}{
		{
			"missing time anchor",
			`series Pings {
  id    uuid pk
  value decimal
}
`,
			"missing a 'time' anchor",
		},
		{
			"two time anchors",
			`series Pings {
  a timestamptz time pk
  b timestamptz time
  v decimal
}
`,
			"more than one field marked 'time'",
		},
		{
			"time on non-timestamptz",
			`series Pings {
  recorded_at int time pk
  v           decimal
}
`,
			"requires a timestamptz column",
		},
		{
			"hierarchical on non-ltree",
			`series Pings {
  recorded_at timestamptz time pk
  tag         text        hierarchical
  v           decimal
}
`,
			"'hierarchical' is only valid on ltree",
		},
		{
			"time modifier on table",
			`table Things {
  id          uuid        pk
  recorded_at timestamptz time
}
`,
			"only valid on series",
		},
		{
			"pk on non-time field in series",
			`series Pings {
  recorded_at timestamptz time
  id          uuid        pk
  v           decimal
}
`,
			"primary key must be its time anchor",
		},
		{
			"@retain on table",
			`table Things {
  id uuid pk
  @retain(7d)
}
`,
			"@retain is only valid on a series",
		},
		{
			"@aggregate(from) unknown tier",
			`series Pings {
  recorded_at timestamptz time pk
  v           decimal
  @aggregate(bucket=1d, from=fortnightly)
}
`,
			"no such earlier tier",
		},
		{
			"@aggregate missing bucket",
			`series Pings {
  recorded_at timestamptz time pk
  v           decimal
  @aggregate(retain=90d)
}
`,
			"@aggregate requires a bucket",
		},
		{
			"@retain bad interval",
			`series Pings {
  recorded_at timestamptz time pk
  v           decimal
  @retain(banana)
}
`,
			"no recognised suffix",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(tc.src))
			if err == nil {
				t.Fatalf("Parse: expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}
