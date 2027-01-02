package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

type listed struct {
	Total        int
	Listed, None bool
	Rows         []struct {
		Key, Label, Detail string
		Record             map[string]any
	}
}

func TestSearchReports(t *testing.T) {
	at := time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)
	var err error
	all := []feedbackReport{{ID: "2", Kind: "WRONG", Query: "tides", PageTitle: "Tides", Comment: "It is out of date.", Email: "ann@example.com", CreatedAt: at}, {ID: "1", Kind: "UNANSWERED", Query: "Who has the key?", CreatedAt: at}}
	s := &server{readFeedback: func(context.Context) ([]feedbackReport, error) { return all, err }}
	read := func() (out listed) {
		t.Helper()
		raw, err := s.searchReports(context.Background(), []byte(`{"offset":0,"limit":20,"zone":"Europe/Paris"}`))
		if err != nil || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("%s, %v", raw, err)
		}
		return out
	}
	got := read()
	if got.Total != 2 || !got.Listed || got.None {
		t.Fatalf("%+v", got)
	}
	if r := got.Rows[0]; r.Label != "tides" || r.Detail != "4 May 2026, 12:00 · ann@example.com · about “Tides”" || r.Record["state"] != "Reported" || r.Record["more"] != "It is out of date." {
		t.Errorf("%+v", r)
	}
	if r := got.Rows[1]; r.Detail != "4 May 2026, 12:00 · somebody" || r.Record["state"] != "No answer" {
		t.Errorf("%+v", r)
	}
	if all = nil; !read().None {
		t.Error("none is not said")
	}
	err = errors.New(`plugin: Cannot query field "wikiSearchFeedback" on type "Query"`)
	if _, got := s.searchReports(context.Background(), nil); got == nil || !strings.Contains(got.Error(), "schema") {
		t.Errorf("no table: %v", got)
	}
}

// The reports are read with the caller's token, never with the plugin's key, which could
// read them for everybody.
func TestFeedbackFrom_AsksAsTheCaller(t *testing.T) {
	client, bearers := canPerformServer(t)
	if _, err := feedbackFrom(client)(context.Background()); !errors.Is(err, plugin.ErrNoCaller) || len(*bearers) != 0 {
		t.Errorf("without a caller: %v, asked %d times", err, len(*bearers))
	}
	if _, err := feedbackFrom(client)(plugin.WithCallerToken(context.Background(), "ann")); err != nil || !slices.Equal(*bearers, []string{"ann"}) {
		t.Errorf("asked with %q, %v", *bearers, err)
	}
}

// Only who may send a repository again gets it, so the card is not there for a reader.
func TestRepos_Rows(t *testing.T) {
	rs, _, _ := twoRepos(t)
	ask := func(who string) (got listed) {
		t.Helper()
		raw, err := rs.repos(caller(who), []byte(`{"rows":true}`))
		if err != nil || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("%s: %s, %v", who, raw, err)
		}
		return got
	}
	if got := ask("wiki_publisher@docs wiki_publisher@lab"); got.Total != 2 || !got.Listed || got.Rows[1].Record["after"] != true {
		t.Errorf("a publisher of both: %+v", got)
	}
	got := ask("wiki_reader@docs wiki_publisher@lab")
	if got.Total != 1 || !got.Listed {
		t.Fatalf("a publisher of one: %+v", got)
	}
	if r := got.Rows[0]; r.Key != "repo:sops" || r.Label != "sops" || r.Record["repo"] != "sops" || r.Record["after"] != false {
		t.Errorf("%+v", r)
	}
	if got := ask("wiki_reader@docs wiki_editor@lab"); got.Total != 0 || got.Listed {
		t.Errorf("a reader and editor: %+v", got)
	}
}
