package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"example.com/omni-plugin-search/internal/source"
	"example.com/omni/plugin"
)

func TestTableGrantsAddsExactlyTwoPerTableSource(t *testing.T) {
	base := []plugin.Grant{{Action: "read", Resource: "tickets"}}
	specs := []source.Spec{
		{ID: "a", Driver: source.DriverTable, Location: map[string]string{"table": "acme_Notes"}},
		{ID: "a2", Driver: source.DriverTable, Location: map[string]string{"table": "acme_Notes"}},
		{ID: "f", Driver: source.DriverFolder, Location: map[string]string{"path": "."}},
	}
	got := tableGrants(base, specs)
	want := []plugin.Grant{
		{Action: "read", Resource: "tickets"},
		{Action: "read", Resource: "acme_notes"},
		{Action: "subscribe", Resource: "acme_notes"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("grants = %v, want %v", got, want)
	}
	if len(base) != 1 {
		t.Fatal("base manifest mutated")
	}
}

func TestDSLFetcherSendsKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/schema/dsl" || r.Header.Get("Authorization") != "Bearer k1" {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		w.Write([]byte("table X {}"))
	}))
	defer srv.Close()
	omni, err := plugin.NewClient(plugin.Credentials{Endpoint: srv.URL + "/query", APIKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	fetch, err := newDSLFetcher(omni)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fetch(context.Background())
	if err != nil || got != "table X {}" {
		t.Fatalf("got %q, %v", got, err)
	}
}
