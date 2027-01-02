package engine

import (
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/storage"
)

func TestEngine_StorageOrigins_FollowReload(t *testing.T) {
	before := parseSchema(t, `
table Alphas {
  id   uuid pk
  name text
}
`)
	eng, err := New(Config{IR: before})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(eng.StorageOrigins()) != 0 {
		t.Fatalf("StorageOrigins() = %v, want empty", eng.StorageOrigins())
	}

	prev := storage.Credentials{}
	// Restore whatever was installed before; SetCredentials(nil) clears.
	// The test's own credentials must not leak into other tests.
	t.Cleanup(func() { storage.SetCredentials(prev) })
	storage.SetCredentials(storage.Credentials{
		"AWS_ACCESS_KEY_ID":     "id",
		"AWS_SECRET_ACCESS_KEY": "secret",
	})

	after := parseSchema(t, `
file Attachments {
  id           uuid pk
  filename     text
  mime_type    text
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(s3, bucket=b, region=us-east-1)
}
`)
	if err := eng.Reload(after); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	found := false
	for _, o := range eng.StorageOrigins() {
		if o == "https://b.s3.us-east-1.amazonaws.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("StorageOrigins() = %v, missing https://b.s3.us-east-1.amazonaws.com", eng.StorageOrigins())
	}
	if eng.FileStorage("Attachments", "s3") == nil {
		t.Fatal("FileStorage(Attachments, s3) is nil after Reload")
	}
}

func TestEngine_StorageOrigins_FailedReloadKeepsPrevious(t *testing.T) {
	storage.SetCredentials(storage.Credentials{
		"AWS_ACCESS_KEY_ID":     "id",
		"AWS_SECRET_ACCESS_KEY": "secret",
	})
	t.Cleanup(func() { storage.SetCredentials(nil) })

	initial := parseSchema(t, `
file Attachments {
  id           uuid pk
  filename     text
  mime_type    text
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(s3, bucket=b, region=us-east-1)
}
`)
	eng, err := New(Config{IR: initial})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	before := eng.StorageOrigins()
	if len(before) == 0 {
		t.Fatalf("initial StorageOrigins() = %v", before)
	}
	if err := eng.Reload(ir.Schema{}); err == nil {
		t.Fatal("Reload accepted an IR that should fail to build")
	}
	if got := eng.StorageOrigins(); len(got) != len(before) {
		t.Fatalf("after failed Reload StorageOrigins() = %v, want %v", got, before)
	}
	if eng.FileStorage("Attachments", "s3") == nil {
		t.Fatal("FileStorage lost after failed Reload")
	}
}

func TestEngine_StorageOrigins_LocalOnly(t *testing.T) {
	sch := parseSchema(t, `
file Attachments {
  id           uuid pk
  filename     text
  mime_type    text
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(local)
}
`)
	eng, err := New(Config{IR: sch})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := eng.StorageOrigins(); len(got) != 0 {
		t.Fatalf("StorageOrigins() = %v, want empty for local only", got)
	}
}
