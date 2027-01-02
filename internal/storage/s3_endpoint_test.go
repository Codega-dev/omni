package storage

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestVirtualHostResolver(t *testing.T) {
	ctx := context.Background()
	aws := Credentials{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "secret"}

	open := func(t *testing.T, name string, cfg map[string]string, creds Credentials) Storage {
		t.Helper()
		t.Cleanup(func() { SetCredentials(nil) })
		SetCredentials(creds)
		st, err := Open(name, cfg)
		if err != nil {
			t.Fatalf("Open %s %v: %v", name, cfg, err)
		}
		return st
	}
	presigned := func(t *testing.T, st Storage) *url.URL {
		t.Helper()
		up, err := st.PresignedUpload(ctx, "key", UploadOptions{TTL: time.Hour})
		if err != nil {
			t.Fatalf("PresignedUpload: %v", err)
		}
		u, err := url.Parse(up.URL)
		if err != nil {
			t.Fatalf("parse %q: %v", up.URL, err)
		}
		return u
	}

	t.Run("short label bucket on AWS", func(t *testing.T) {
		st := open(t, "s3", map[string]string{"bucket": "b", "region": "us-east-1"}, aws)
		if u := presigned(t, st); u.Host != "b.s3.us-east-1.amazonaws.com" {
			t.Fatalf("host = %q, want b.s3.us-east-1.amazonaws.com (url %s)", u.Host, u)
		}
		if got := BrowserOrigins(ctx, st); !contains(got, "https://b.s3.us-east-1.amazonaws.com") {
			t.Fatalf("BrowserOrigins = %v", got)
		}
	})

	t.Run("dotted bucket keeps SDK addressing", func(t *testing.T) {
		st := open(t, "s3", map[string]string{"bucket": "assets.example.com", "region": "us-east-1"}, aws)
		u := presigned(t, st)
		if strings.HasPrefix(u.Host, "assets.example.com.") {
			t.Fatalf("host %q virtual-hosts a dotted bucket", u.Host)
		}
		if !strings.HasPrefix(u.Path, "/assets.example.com/") {
			t.Fatalf("path %q does not keep bucket in path", u.Path)
		}
		if got := BrowserOrigins(ctx, st); !reflect.DeepEqual(got, []string{"https://s3.us-east-1.amazonaws.com"}) {
			t.Fatalf("BrowserOrigins = %v", got)
		}
	})

	t.Run("IP endpoint keeps path style", func(t *testing.T) {
		st := open(t, "s3", map[string]string{"bucket": "b", "region": "us-east-1", "endpoint": "http://10.0.0.5:9000"}, aws)
		u := presigned(t, st)
		if u.Host != "10.0.0.5:9000" {
			t.Fatalf("host = %q, want 10.0.0.5:9000 (url %s)", u.Host, u)
		}
		if !strings.HasPrefix(u.Path, "/b/") {
			t.Fatalf("path %q does not keep bucket in path", u.Path)
		}
		if got := BrowserOrigins(ctx, st); !reflect.DeepEqual(got, []string{"http://10.0.0.5:9000"}) {
			t.Fatalf("BrowserOrigins = %v", got)
		}
	})

	t.Run("path_style endpoint", func(t *testing.T) {
		st := open(t, "s3", map[string]string{"bucket": "b", "region": "us-east-1", "endpoint": "https://minio.example:9000", "path_style": "true"}, aws)
		if got := BrowserOrigins(ctx, st); !reflect.DeepEqual(got, []string{"https://minio.example:9000"}) {
			t.Fatalf("BrowserOrigins = %v", got)
		}
	})

	t.Run("custom hostname endpoint", func(t *testing.T) {
		st := open(t, "s3", map[string]string{"bucket": "b", "region": "auto", "endpoint": "https://r2.example"}, aws)
		if got := BrowserOrigins(ctx, st); !contains(got, "https://b.r2.example") {
			t.Fatalf("BrowserOrigins = %v", got)
		}
	})

	t.Run("backblaze", func(t *testing.T) {
		t.Cleanup(func() { SetBackblazeOverride("", "") })
		SetBackblazeOverride("", "")
		st := open(t, "backblaze", map[string]string{"bucket": "garnish", "region": "us-east-005"}, Credentials{"B2_KEY_ID": "k", "B2_APP_KEY": "a"})
		if got := BrowserOrigins(ctx, st); !contains(got, "https://garnish.s3.us-east-005.backblazeb2.com") {
			t.Fatalf("BrowserOrigins = %v", got)
		}
	})

	t.Run("uppercase underscore bucket not virtual-hosted", func(t *testing.T) {
		st := open(t, "s3", map[string]string{"bucket": "My_Bucket", "region": "us-east-1"}, aws)
		u := presigned(t, st)
		if strings.HasPrefix(u.Host, "My_Bucket.") {
			t.Fatalf("host %q virtual-hosts a non-DNS-label bucket", u.Host)
		}
	})
}
