package storage

import "testing"

func TestResolveBackblazeConfig(t *testing.T) {
	t.Cleanup(func() { SetBackblazeOverride("", "") })
	schema := map[string]string{"bucket": "garnish", "region": "us-east-005", "prefix": "garnish"}

	t.Run("blank override keeps the schema", func(t *testing.T) {
		SetBackblazeOverride("", "")
		b, r, e, err := resolveBackblazeConfig(schema)
		if err != nil || b != "garnish" || r != "us-east-005" || e != "https://s3.us-east-005.backblazeb2.com" {
			t.Errorf("got %q %q %q %v", b, r, e, err)
		}
	})
	t.Run("override replaces bucket and region", func(t *testing.T) {
		SetBackblazeOverride("newfiles", "us-west-004")
		b, r, e, err := resolveBackblazeConfig(schema)
		if err != nil || b != "newfiles" || r != "us-west-004" || e != "https://s3.us-west-004.backblazeb2.com" {
			t.Errorf("got %q %q %q %v", b, r, e, err)
		}
	})
	t.Run("a schema endpoint does not outlive an overridden region", func(t *testing.T) {
		SetBackblazeOverride("", "us-west-004")
		cfg := map[string]string{"bucket": "garnish", "region": "us-east-005", "endpoint": "https://s3.us-east-005.example"}
		_, _, e, _ := resolveBackblazeConfig(cfg)
		if e != "https://s3.us-west-004.backblazeb2.com" {
			t.Errorf("endpoint = %q", e)
		}
		SetBackblazeOverride("only-bucket", "")
		b, _, e, _ := resolveBackblazeConfig(cfg)
		if b != "only-bucket" || e != "https://s3.us-east-005.example" {
			t.Errorf("bucket-only override: %q %q", b, e)
		}
	})
	t.Run("override fills a schema that names nothing", func(t *testing.T) {
		SetBackblazeOverride("b", "us-west-004")
		if _, _, _, err := resolveBackblazeConfig(map[string]string{}); err != nil {
			t.Errorf("err = %v", err)
		}
		SetBackblazeOverride("", "")
		if _, _, _, err := resolveBackblazeConfig(map[string]string{}); err == nil {
			t.Error("no bucket anywhere must still fail")
		}
	})
	t.Run("the adapter opens with the override", func(t *testing.T) {
		SetBackblazeOverride("newfiles", "us-west-004")
		st, err := OpenWith("backblaze", schema, Credentials{"B2_KEY_ID": "k", "B2_APP_KEY": "a"})
		if err != nil {
			t.Fatal(err)
		}
		if got := st.(*BackblazeStorage).bucket; got != "newfiles" {
			t.Errorf("bucket = %q", got)
		}
	})
}
