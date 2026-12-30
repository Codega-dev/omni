package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// A rebuild sends every page, changed or not, and takes out what the index holds of
// pages that are gone, also of those that went while the plugin was not running.
func TestReindex(t *testing.T) {
	sb := &fakeSearchBackend{attempts: make(chan string, 16)}
	ts := httptest.NewServer(http.HandlerFunc(sb.handler))
	defer ts.Close()
	s := &server{src: newFakeSource(map[string]string{"a.md": "1", "b.md": "1"}), searchClient: newSearchClient(omniClient(t, ts.URL, "key"), "wiki")}
	if _, err := s.reindex(context.Background(), nil); err == nil {
		t.Error("a wiki that has not loaded would be taken for one with no pages")
	}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	first := []string{waitAttempt(t, sb.attempts), waitAttempt(t, sb.attempts)}
	slices.Sort(first)

	sb.holds = []string{first[0][len("index:"):], "gone-long-ago"}
	if raw, err := s.reindex(context.Background(), nil); err != nil || string(raw) != `{"message":"Its 2 pages go to the index again.","ok":true,"pages":2}` {
		t.Fatalf("reindex = %s, %v", raw, err)
	}
	again := []string{waitAttempt(t, sb.attempts), waitAttempt(t, sb.attempts), waitAttempt(t, sb.attempts)}
	slices.Sort(again)
	if want := append([]string{"delete:gone-long-ago"}, first...); !slices.Equal(again, want) {
		t.Errorf("sent %v, want %v", again, want)
	}

	if _, err := (&server{loaded: true}).reindex(context.Background(), nil); err == nil {
		t.Error("a wiki without a search index was rebuilt")
	}
}
