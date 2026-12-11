package parser

import (
	"strings"
	"testing"
)

func TestParseByteSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"1b", 1, true},
		{"1kb", 1024, true},
		{"10kb", 10240, true},
		{"1mb", 1024 * 1024, true},
		{"50mb", 50 * 1024 * 1024, true},
		{"1gb", 1024 * 1024 * 1024, true},
		{"1MB", 1024 * 1024, true}, // case-insensitive
		// failures
		{"", 0, false},
		{"mb", 0, false},
		{"0mb", 0, false},
		{"5", 0, false},
		{"5xb", 0, false},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			n, err := parseByteSize(c.in)
			if c.ok && err != nil {
				t.Fatalf("err: %v", err)
			}
			if !c.ok {
				if err == nil {
					t.Fatalf("expected error, got %d", n)
				}
				return
			}
			if n != c.want {
				t.Errorf("got %d, want %d", n, c.want)
			}
		})
	}
}

// TestFile_MinimalParses covers the smallest valid file block. The
// validator's required fields (storage_key hidden, confirmed_at nullable,
// size_bytes int) must all be present.
func TestFile_MinimalParses(t *testing.T) {
	src := `file Attachments {
  id           uuid       pk default(gen_random_uuid())
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	att, ok := s.Tables["Attachments"]
	if !ok {
		t.Fatal("file Attachments missing")
	}
	if att.File == nil {
		t.Fatal("Attachments.File is nil — file block didn't set the marker")
	}
	if len(att.File.Storages) != 1 || att.File.Storages[0].Adapter != "local" {
		t.Errorf("Storages = %v, want [{local {}}]", att.File.Storages)
	}
}

// TestFile_FullSurfaceParses exercises @storage with key=value,
// @maxsize, @mimetypes, @scoped.
func TestFile_FullSurfaceParses(t *testing.T) {
	src := `file Attachments {
  id           uuid       pk default(gen_random_uuid())
  ticket_id    uuid       ->Tickets.id
  group_id     uuid       ->Groups.id
  filename     text
  mime_type    text
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(backblaze, bucket=garnish-files, region=us-west-001)
  @maxsize(50mb)
  @mimetypes(application/pdf, image/*)
  @scoped
}

table Tickets {
  id uuid pk
}

table Groups {
  id uuid pk
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	att := s.Tables["Attachments"]
	if len(att.File.Storages) != 1 || att.File.Storages[0].Adapter != "backblaze" {
		t.Errorf("Storages[0].Adapter = %v", att.File.Storages)
	}
	if att.File.Storages[0].Config["bucket"] != "garnish-files" {
		t.Errorf("bucket = %q", att.File.Storages[0].Config["bucket"])
	}
	if att.File.Storages[0].Config["region"] != "us-west-001" {
		t.Errorf("region = %q", att.File.Storages[0].Config["region"])
	}
	if att.File.MaxSizeBytes != 50*1024*1024 {
		t.Errorf("MaxSizeBytes = %d", att.File.MaxSizeBytes)
	}
	if len(att.File.Mimetypes) != 2 {
		t.Errorf("Mimetypes = %v", att.File.Mimetypes)
	}
	if !att.Directives.Scoped {
		t.Error("Scoped not set")
	}
}

// TestFile_Rejections covers every negative case the validator guards
// against.
func TestFile_Rejections(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			"missing storage_key",
			`file Attachments {
  id           uuid pk
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
}
`,
			"missing a 'storage_key",
		},
		{
			"storage_key not hidden",
			`file Attachments {
  id           uuid pk
  storage_key  text
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
}
`,
			"must carry the 'hidden' modifier",
		},
		{
			"confirmed_at not nullable",
			`file Attachments {
  id           uuid pk
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz
  @storage(local)
}
`,
			"must be nullable",
		},
		{
			"missing size_bytes",
			`file Attachments {
  id           uuid pk
  storage_key  text hidden
  confirmed_at timestamptz ?
  @storage(local)
}
`,
			"missing a 'size_bytes",
		},
		{
			"missing @storage",
			`file Attachments {
  id           uuid pk
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
}
`,
			"missing a @storage",
		},
		{
			"@storage on table",
			`table Things {
  id uuid pk
  @storage(local)
}
`,
			"@storage is only valid on a file",
		},
		{
			"@maxsize on table",
			`table Things {
  id uuid pk
  @maxsize(10mb)
}
`,
			"@maxsize is only valid on a file",
		},
		{
			"@maxsize bad unit",
			`file Attachments {
  id           uuid pk
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
  @maxsize(50xx)
}
`,
			"no recognised unit",
		},
		{
			"@mimetypes missing slash",
			`file Attachments {
  id           uuid pk
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
  @mimetypes(pdf)
}
`,
			"must be type/subtype",
		},
		{
			"@storage empty adapter",
			`file Attachments {
  id           uuid pk
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage()
}
`,
			"requires an adapter name",
		},
	}
	cases = append(cases, struct {
		name string
		src  string
		want string
	}{
		"duplicate @storage adapter",
		`file Attachments {
  id           uuid pk default(gen_random_uuid())
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(s3, bucket=b)
  @storage(s3, bucket=b2)
}
`,
		"declared more than once",
	})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(c.src))
			if err == nil {
				t.Fatalf("Parse: expected error containing %q, got nil", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Parse error = %q, want substring %q", err.Error(), c.want)
			}
		})
	}
}

// TestFile_MultiStorage verifies that two @storage directives on one block
// parse correctly: both adapters recorded in Storages, and a "kind" column
// auto-injected into the table's field list.
func TestFile_MultiStorage(t *testing.T) {
	src := `file Doc {
  id           uuid       pk default(gen_random_uuid())
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(s3, bucket=docs)
  @storage(drive)
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	doc := s.Tables["Doc"]
	if len(doc.File.Storages) != 2 {
		t.Fatalf("len(Storages) = %d, want 2", len(doc.File.Storages))
	}
	if doc.File.Storages[0].Adapter != "s3" {
		t.Errorf("Storages[0].Adapter = %q, want s3", doc.File.Storages[0].Adapter)
	}
	if doc.File.Storages[1].Adapter != "drive" {
		t.Errorf("Storages[1].Adapter = %q, want drive", doc.File.Storages[1].Adapter)
	}
	if _, ok := doc.FieldsByName["kind"]; !ok {
		t.Error("multi-storage block missing auto-injected 'kind' field")
	}
	if !doc.FieldsByName["kind"].Filterable {
		t.Error("auto-injected 'kind' field should be filterable")
	}
}

// TestFile_SupersedesIDInjected verifies every file block gets a nullable,
// filterable supersedes_id self-FK: the version-chain linkage requestUpdate
// writes. A DSL-declared supersedes_id is left alone.
func TestFile_SupersedesIDInjected(t *testing.T) {
	src := `file Doc {
  id           uuid       pk default(gen_random_uuid())
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(s3, bucket=docs)
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	f, ok := s.Tables["Doc"].FieldsByName["supersedes_id"]
	if !ok {
		t.Fatal("file block missing auto-injected 'supersedes_id' field")
	}
	if f.Type.Base != "uuid" || !f.Nullable || !f.Filterable {
		t.Errorf("supersedes_id = %+v, want nullable filterable uuid", f)
	}
	if f.References == nil || f.References.Table != "Doc" || f.References.Field != "id" {
		t.Errorf("supersedes_id References = %+v, want Doc.id", f.References)
	}

	declared := `file Doc2 {
  id            uuid       pk default(gen_random_uuid())
  storage_key   text       hidden
  size_bytes    int
  confirmed_at  timestamptz ?
  supersedes_id uuid       ?   ->Doc2.id
  @storage(s3, bucket=docs)
}
`
	s2, err := Parse("t.dsl", []byte(declared))
	if err != nil {
		t.Fatalf("Parse with declared supersedes_id: %v", err)
	}
	count := 0
	for i := range s2.Tables["Doc2"].Fields {
		if s2.Tables["Doc2"].Fields[i].Name == "supersedes_id" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("declared supersedes_id duplicated by injection: %d copies", count)
	}
}
