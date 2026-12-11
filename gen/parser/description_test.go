package parser

import (
	"strings"
	"testing"
)

// TestBlockDescription covers the quoted string after a block's name on
// every block kind. It is the resource-level counterpart to a field's
// trailing description: the one line telling a reader — human or model —
// what the table is for, carried by the DSL itself.
func TestBlockDescription(t *testing.T) {
	src := anchorDSL + `table Groups "Tenancy boundary; every scoped row belongs to one" {
  id uuid pk
}

ticket Components "A shippable unit of the product" {
}

series Pings "Uptime probe results, one row per check" {
  recorded_at timestamptz time pk
  value       decimal
}

file Attachments "Binary blobs referenced by tickets" {
  id           uuid  pk
  storage_key  text  hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
}

table Undocumented {
  id uuid pk
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := map[string]string{
		"Groups":       "Tenancy boundary; every scoped row belongs to one",
		"Components":   "A shippable unit of the product",
		"Pings":        "Uptime probe results, one row per check",
		"Attachments":  "Binary blobs referenced by tickets",
		"Undocumented": "",
	}
	for name, desc := range want {
		tbl, ok := s.Tables[name]
		if !ok {
			t.Fatalf("table %q missing from schema", name)
		}
		if tbl.Description != desc {
			t.Errorf("%s.Description = %q, want %q", name, tbl.Description, desc)
		}
	}
}

// TestBlockDescription_Errors: a header carrying anything but one quoted
// string after the name still reports the same errors it always did.
func TestBlockDescription_Errors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"two names", "table Users Accounts {\n  id uuid pk\n}\n", "must be a single identifier"},
		{"name after description", "table Users \"who\" Accounts {\n  id uuid pk\n}\n", "must be a single identifier"},
		{"two descriptions", "table Users \"who\" \"again\" {\n  id uuid pk\n}\n", "more than one description string"},
		{"unterminated quote", "table Users \"who {\n  id uuid pk\n}\n", "unterminated description string"},
		{"description without a name", "table \"who\" {\n  id uuid pk\n}\n", "invalid table name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(tc.src))
			if err == nil {
				t.Fatalf("Parse: expected an error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %q, want a substring %q", err.Error(), tc.want)
			}
		})
	}
}

// TestSplitBlocks_DescribedHeader: a described header is still a header.
// SplitBlocks routes blocks between fragments by exact source, so missing
// the header would silently drop the block from its destination file.
func TestSplitBlocks_DescribedHeader(t *testing.T) {
	src := "table Users \"People who sign in\" {\n  id uuid pk\n}\n"
	blocks := SplitBlocks([]byte(src))
	if len(blocks) != 1 {
		t.Fatalf("SplitBlocks returned %d blocks, want 1", len(blocks))
	}
	if blocks[0].Name != "Users" || blocks[0].Kind != "table" {
		t.Errorf("block = %s %s, want table Users", blocks[0].Kind, blocks[0].Name)
	}
	if !strings.Contains(blocks[0].Text, `"People who sign in"`) {
		t.Errorf("block text dropped the description: %q", blocks[0].Text)
	}
}
