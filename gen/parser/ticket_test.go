package parser

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
)

// anchorDSL is the minimal Tickets anchor every ticket block requires.
const anchorDSL = `table Tickets {
  id     uuid  pk default(gen_random_uuid())
  kind   text  filter
  title  text  filter sort
}
`

// TestTicket_MinimalParses covers the smallest valid ticket block: the
// parser injects the anchor column, so an empty body is legal.
func TestTicket_MinimalParses(t *testing.T) {
	src := anchorDSL + `ticket Components {
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	c, ok := s.Tables["Components"]
	if !ok {
		t.Fatal("ticket Components missing")
	}
	if c.Ticket == nil {
		t.Fatal("Components.Ticket is nil — ticket block didn't set the marker")
	}
	if len(c.Fields) != 1 {
		t.Fatalf("Fields = %d, want just the injected anchor column", len(c.Fields))
	}
	f := c.Fields[0]
	if f.Name != "id" || !f.PrimaryKey || f.Type.Base != "uuid" {
		t.Errorf("injected column = %+v, want id uuid pk", f)
	}
	if f.References == nil || f.References.Table != ir.TicketAnchorTable || f.References.Field != "id" {
		t.Errorf("injected column references %+v, want %s.id", f.References, ir.TicketAnchorTable)
	}
	if c.FieldsByName["id"] == nil {
		t.Error("FieldsByName missing the injected id")
	}
}

// TestTicket_TypedFieldsParse: declared fields sit after the injected
// anchor column and parse with their ordinary modifiers.
func TestTicket_TypedFieldsParse(t *testing.T) {
	src := anchorDSL + `ticket Requirements {
  origin    enum(authored, extracted, inherited)  filter
  test_ref  text ?  filter
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r := s.Tables["Requirements"]
	if len(r.Fields) != 3 {
		t.Fatalf("Fields = %d, want injected id + 2 declared", len(r.Fields))
	}
	if r.Fields[0].Name != "id" {
		t.Errorf("first field = %q, want the injected id", r.Fields[0].Name)
	}
	if got := r.FieldsByName["origin"]; got == nil || got.Type.Base != "enum" || !got.Filterable {
		t.Errorf("origin = %+v, want filterable enum", got)
	}
}

// TestTicket_SQLName: the physical extension relation takes the _data
// suffix; the bare lower-cased name is reserved for the read view.
func TestTicket_SQLName(t *testing.T) {
	src := anchorDSL + `ticket Requirements {
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := s.Tables["Requirements"].SQLName(); got != "requirements_data" {
		t.Errorf("SQLName = %q, want requirements_data", got)
	}
	if got := s.Tables["Tickets"].SQLName(); got != "tickets" {
		t.Errorf("anchor SQLName = %q, want tickets", got)
	}
}

// Error cases: each source must fail with a message containing want.
func TestTicket_Errors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "missing anchor table",
			src: `ticket Bugs {
  severity text ?
}
`,
			want: `requires a "Tickets" anchor table`,
		},
		{
			name: "user-declared id",
			src: anchorDSL + `ticket Bugs {
  id uuid pk
}
`,
			want: `duplicate field "id"`,
		},
		{
			name: "anchor column shadowed",
			src: anchorDSL + `ticket Bugs {
  title text ?
}
`,
			want: `shadows a Tickets anchor column`,
		},
		{
			name: "fk into a ticket non-id column",
			src: anchorDSL + `ticket Bugs {
  severity text ?
}
table Repros {
  id     uuid  pk default(gen_random_uuid())
  bug_id uuid  ->Bugs.severity
}
`,
			want: `reference Bugs.id`,
		},
		{
			name: "scoped rejected",
			src: anchorDSL + `ticket Bugs {
  @scoped
}
`,
			want: "must not be @scoped",
		},
		{
			name: "audit rejected",
			src: anchorDSL + `ticket Bugs {
  @audit
}
`,
			want: "must not be @audit",
		},
		{
			name: "missing name",
			src:  "ticket {\n}\n",
			want: "ticket header is missing a name",
		},
		{
			name: "unclosed block",
			src:  anchorDSL + "ticket Bugs {\n",
			want: `never closed`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(c.src))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not contain %q", err, c.want)
			}
		})
	}
}

// TestTicket_FKToKindID: a foreign key MAY target a ticket kind's id — a
// typed cross-kind relation. The FK is recorded referencing the kind (the
// engine resolves the relation to the kind's flattened view; the migration
// points the physical constraint at the kind's extension table).
func TestTicket_FKToKindID(t *testing.T) {
	src := anchorDSL + `ticket Requirements {
  origin text ?
}
ticket Bugs {
  requirement_id uuid ? ->Requirements.id
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("FK to a ticket kind's id should be allowed: %v", err)
	}
	ref := s.Tables["Bugs"].FieldsByName["requirement_id"].References
	if ref == nil || ref.Table != "Requirements" || ref.Field != "id" {
		t.Fatalf("requirement_id References = %+v, want ->Requirements.id", ref)
	}
}

// TestTicket_TimestampsExpand: @timestamps is allowed on ticket blocks and
// expands like any table (per-kind timestamps are occasionally useful; the
// anchor's own timestamps track the logical ticket).
func TestTicket_TimestampsExpand(t *testing.T) {
	src := anchorDSL + `ticket Bugs {
  severity text ?
  @timestamps
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	b := s.Tables["Bugs"]
	if b.FieldsByName["created_at"] == nil || b.FieldsByName["updated_at"] == nil {
		t.Error("@timestamps did not expand on the ticket block")
	}
}

// TestValidateTicketKinds_FoldsIdenticalRestatement: a ticket kind that
// restates an anchor column with the same base type and nullability has
// that column folded out of its own fields.
func TestValidateTicketKinds_FoldsIdenticalRestatement(t *testing.T) {
	src := `table Tickets {
  id     uuid  pk default(gen_random_uuid())
  kind   text  filter
  title  text  filter sort
  description text ?
}
` + `ticket Bugs {
  description text ?
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	b, ok := s.Tables["Bugs"]
	if !ok {
		t.Fatal("ticket Bugs missing")
	}
	if b.FieldsByName["description"] != nil {
		t.Errorf("description should be folded out of Bugs, but is present")
	}
	for _, f := range b.Fields {
		if f.Name == "description" {
			t.Errorf("description field remains in Bugs.Fields")
		}
	}
}

// TestValidateTicketKinds_RejectsDifferentShadow: a restatement whose base
// type or nullability differs from the anchor column is rejected with the
// existing shadow error.
func TestValidateTicketKinds_RejectsDifferentShadow(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "different base type",
			src: `table Tickets {
  id     uuid  pk default(gen_random_uuid())
  kind   text  filter
  title  text  filter sort
  description text ?
}
` + `ticket Bugs {
  description int ?
}
`,
		},
		{
			name: "different nullability",
			src: anchorDSL + `ticket Bugs {
  title text ?
}
`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(c.src))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), "shadows a Tickets anchor column") {
				t.Errorf("err = %v, want contains %q", err, "shadows a Tickets anchor column")
			}
		})
	}
}
