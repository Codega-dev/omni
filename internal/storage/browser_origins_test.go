package storage

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func originOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u.Scheme + "://" + u.Host
}

func TestBrowserOrigins(t *testing.T) {
	ctx := context.Background()
	aws := Credentials{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "secret"}
	b2 := Credentials{"B2_KEY_ID": "k", "B2_APP_KEY": "a"}

	t.Run("s3 default", func(t *testing.T) {
		st, err := OpenWith("s3", map[string]string{"bucket": "b", "region": "us-east-1"}, aws)
		if err != nil {
			t.Fatal(err)
		}
		got := BrowserOrigins(ctx, st)
		up, err := st.PresignedUpload(ctx, "_browser-origins-probe", UploadOptions{TTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		dn, err := st.PresignedDownload(ctx, "_browser-origins-probe", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{originOf(t, up.URL): true, originOf(t, dn.URL): true}
		if len(got) != len(want) {
			t.Fatalf("got %v, want origins %v", got, want)
		}
		for _, o := range got {
			if !want[o] {
				t.Fatalf("unexpected origin %q in %v", o, got)
			}
			if strings.Contains(o, "*") {
				t.Fatalf("origin %q contains *", o)
			}
		}
		if !contains(got, "https://b.s3.us-east-1.amazonaws.com") {
			t.Fatalf("missing https://b.s3.us-east-1.amazonaws.com in %v", got)
		}
	})

	t.Run("s3 minio path_style", func(t *testing.T) {
		st, err := OpenWith("s3", map[string]string{"bucket": "b", "region": "us-east-1", "endpoint": "https://minio.example:9000", "path_style": "true"}, aws)
		if err != nil {
			t.Fatal(err)
		}
		if got := BrowserOrigins(ctx, st); !reflect.DeepEqual(got, []string{"https://minio.example:9000"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("s3 r2 virtual hosted", func(t *testing.T) {
		st, err := OpenWith("s3", map[string]string{"bucket": "b", "region": "auto", "endpoint": "https://r2.example"}, aws)
		if err != nil {
			t.Fatal(err)
		}
		if got := BrowserOrigins(ctx, st); !contains(got, "https://b.r2.example") {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("backblaze", func(t *testing.T) {
		t.Cleanup(func() { SetBackblazeOverride("", "") })
		SetBackblazeOverride("", "")
		st, err := OpenWith("backblaze", map[string]string{"bucket": "garnish", "region": "us-east-005"}, b2)
		if err != nil {
			t.Fatal(err)
		}
		if got := BrowserOrigins(ctx, st); !contains(got, "https://garnish.s3.us-east-005.backblazeb2.com") {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("cloudinary", func(t *testing.T) {
		st, err := OpenWith("cloudinary", map[string]string{"cloud_name": "mycloud"}, Credentials{"CLOUDINARY_API_KEY": "k", "CLOUDINARY_API_SECRET": "s"})
		if err != nil {
			t.Fatal(err)
		}
		got := BrowserOrigins(ctx, st)
		if !contains(got, "https://api.cloudinary.com") || !contains(got, "https://res.cloudinary.com") {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("local", func(t *testing.T) {
		st, err := OpenWith("local", map[string]string{"root": t.TempDir()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := BrowserOrigins(ctx, st); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("drive reference", func(t *testing.T) {
		st, err := Open("drive", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		if got := BrowserOrigins(ctx, st); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	})
}
