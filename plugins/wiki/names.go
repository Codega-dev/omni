package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/review"
)

// Names of the people in an answer.
//
// The wiki roles hold no grant on Users, so a client cannot look up who wrote a
// comment it may read. The handlers answer the names with it, looked up with the
// plugin's own key.
//
// **invariant:** a handler names only people its answer already holds, by user id
// or email, and tells their display name and nothing else of their account.
// wiki.people (people.go) alone does more, and no reader holds it.
// **invariant:** names are a courtesy. A lookup that fails is logged, and the
// answer goes out without them.

// shownName is the name others are shown for a, "" for an account without one. A
// name that is an email address is none (as at sign-in): it would tell the address.
func (a account) shownName() string {
	name := a.printedName()
	if strings.Contains(name, "@") && !strings.Contains(name, " ") {
		return ""
	}
	return name
}

// peopleNamed looks up the people who holds, each a user id or an email address,
// in one query. The answer, which nameIn reads, lacks those who have no account.
//
// **On nobody, or a failed lookup:** nil.
func (s *server) peopleNamed(ctx context.Context, who []string) map[string]string {
	var ids, emails []string
	for _, w := range who {
		switch w = strings.TrimSpace(w); {
		case uuidShape.MatchString(w):
			ids = append(ids, strings.ToLower(w))
		case strings.Contains(w, "@"):
			// Addresses are compared exactly by the server and typed by people.
			emails = append(emails, w, strings.ToLower(w))
		}
	}
	if s.signs.people == nil || len(ids)+len(emails) == 0 {
		return nil
	}
	slices.Sort(ids)
	slices.Sort(emails)
	found, err := s.signs.people.People(ctx, slices.Compact(ids), slices.Compact(emails))
	if err != nil {
		log.Printf("wiki: the names of %d people: %v", len(who), err)
		return nil
	}
	names := map[string]string{}
	for _, a := range found {
		names[strings.ToLower(a.ID)] = a.shownName()
		names[strings.ToLower(a.Email)] = a.shownName()
	}
	// Two accounts may differ in the case of their address only: as it is spelled
	// counts first.
	for _, a := range found {
		names[a.Email] = a.shownName()
	}
	return names
}

// nameIn is the name in names of who, a user id or an email address, and whether
// they have an account. An empty who is nobody, also when names holds an account
// without an address.
func nameIn(names map[string]string, who string) (string, bool) {
	who = strings.TrimSpace(who)
	if who == "" {
		return "", false
	}
	if n, ok := names[who]; ok {
		return n, true
	}
	n, ok := names[strings.ToLower(who)]
	return n, ok
}

// nameOr is the name in names of who, else who as it is.
func nameOr(names map[string]string, who string) string {
	if n, _ := nameIn(names, who); n != "" {
		return n
	}
	return who
}

// namePeople fills in the People of the review states, in one lookup for all.
func (s *server) namePeople(ctx context.Context, states map[string]reviewState) {
	in := map[string][]string{}
	var all []string
	for p, st := range states {
		in[p] = reviewPeople(st.Review)
		all = append(all, in[p]...)
	}
	names := s.peopleNamed(ctx, all)
	if names == nil {
		return
	}
	for p, st := range states {
		if len(in[p]) == 0 {
			continue
		}
		st.People = map[string]string{}
		for _, id := range in[p] {
			if n, ok := nameIn(names, id); ok {
				st.People[id] = n
			}
		}
		states[p] = st
	}
}

// named is st with its People filled in.
func (s *server) named(ctx context.Context, st reviewState) reviewState {
	states := map[string]reviewState{"": st}
	s.namePeople(ctx, states)
	return states[""]
}

// reviewPeople is the user ids in a review: who wrote its comments and replies,
// and whose its suggestions are. None for one that cannot be read.
func reviewPeople(raw json.RawMessage) []string {
	r, err := review.Parse(raw)
	if err != nil {
		return nil
	}
	var ids []string
	add := func(id string) {
		if uuidShape.MatchString(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, t := range r.Comments {
		add(t.Author)
		for _, a := range t.Replies {
			add(a.Author)
		}
	}
	for _, g := range r.Suggestions {
		add(g.By)
	}
	return ids
}

// nameRows fills in the names of who made the drafts and whose they are, in one
// lookup.
func (s *server) nameRows(ctx context.Context, rows []draftRow) {
	var who []string
	for _, r := range rows {
		who = append(who, r.Creator, r.Assignee)
	}
	names := s.peopleNamed(ctx, who)
	for i := range rows {
		rows[i].name(names)
	}
}

func (r *draftRow) name(names map[string]string) {
	r.CreatorName, r.AssigneeName = nameOr(names, r.Creator), nameOr(names, r.Assignee)
}

// People looks accounts up by id and by email address (as spelled there), in one
// query. One nobody has is left out.
func (g gqlSigns) People(ctx context.Context, ids, emails []string) ([]account, error) {
	var out struct {
		Users []struct {
			ID    string  `json:"id"`
			Email string  `json:"email"`
			Name  *string `json:"name"`
		} `json:"users"`
	}
	// An empty list matches nobody; null would leave its half of the filter out.
	vars := map[string]any{"ids": append([]string{}, ids...), "emails": append([]string{}, emails...)}
	if err := g.client.Mutation(ctx, signPeopleDoc, vars, &out); err != nil {
		return nil, err
	}
	if len(out.Users) > len(ids)+len(emails) {
		return nil, errors.New("the server answered more people than were asked about")
	}
	people := make([]account, 0, len(out.Users))
	for _, u := range out.Users {
		a := account{ID: u.ID, Email: u.Email}
		if u.Name != nil {
			a.Name = *u.Name
		}
		people = append(people, a)
	}
	return people, nil
}
