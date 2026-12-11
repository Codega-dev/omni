package main

import (
	"context"
	"reflect"
	"testing"

	"example.com/omni-plugin-search/internal/db"
)

type fakeMeta struct {
	version    string
	principals []string
	calls      int
}

func (f *fakeMeta) UpdateDocSourceVersion(_ context.Context, _, _, v string) error {
	f.version = v
	return nil
}

func (f *fakeMeta) UpdateDocPrincipals(_ context.Context, _, _ string, p []string) error {
	f.principals = p
	f.calls++
	return nil
}

// A row moved to another group with identical text must not stay visible to
// the old group: the unchanged-content path has to rewrite the principals.
func TestRefreshUnchangedUpdatesPrincipals(t *testing.T) {
	store := &fakeMeta{}
	existing := db.DocRecord{DocPrincipals: []string{"group:a"}, SourceVersion: "v1"}
	req := indexRequest{RepoID: "r", DocID: "d", DocPrincipals: []string{"group:b"}, SourceVersion: "v2"}
	err := refreshUnchangedDoc(context.Background(), store, existing, req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(store.principals, []string{"group:b"}) {
		t.Fatalf("principals = %v, want group:b", store.principals)
	}
	if store.version != "v2" {
		t.Fatalf("version = %q", store.version)
	}
}

func TestRefreshUnchangedLeavesSamePrincipals(t *testing.T) {
	store := &fakeMeta{}
	existing := db.DocRecord{DocPrincipals: []string{"group:a", "group:b"}}
	req := indexRequest{DocPrincipals: []string{"group:b", "group:a"}}
	err := refreshUnchangedDoc(context.Background(), store, existing, req)
	if err != nil || store.calls != 0 {
		t.Fatalf("err=%v calls=%d, want no writes", err, store.calls)
	}
}
